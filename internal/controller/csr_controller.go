/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package controller contains the code of the CSR-approver controller.
package controller

import (
	"context"
	"crypto/x509"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"go4.org/netipx"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/recorder"
)

const (
	// EventReporterName is the reporting controller of the events emitted for CSR decisions.
	EventReporterName = "kubelet-csr-approver"

	logDenyingCSR string = "Denying kubelet-serving CSR. Reason:"

	approvedMessage = "CSR complied with kubelet-csr-approver validation process"
	deniedPrefix    = "CSR not complying with kubelet-csr-approver validation process. Reason: "
)

// HostResolver is used to resolve a Host with the LookupHost function
type HostResolver interface {
	LookupHost(context.Context, string) ([]string, error)
}

// Config holds all variables needed to configure the controller
type Config struct {
	LogLevel               int8
	MetricsAddr            string
	ProbeAddr              string
	LeaderElection         bool
	RegexStr               string
	ProviderRegexp         func(string) bool
	IPPrefixesStr          string
	ProviderIPSet          *netipx.IPSet
	MaxExpirationSeconds   int32
	K8sConfig              *rest.Config
	DNSResolver            HostResolver
	BypassDNSResolution    bool
	IgnoreNonSystemNodeCsr bool
	SkipDenyCSR            bool
	AllowedDNSNames        int
	BypassHostnameCheck    bool
}

// CertificateSigningRequestReconciler reconciles a CertificateSigningRequest object
type CertificateSigningRequestReconciler struct {
	ClientSet *clientset.Clientset
	client.Client
	Scheme        *runtime.Scheme
	EventRecorder recorder.EventRecorder
	Config
}

//+kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=get;watch;list
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests/approval,verbs=update
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=signers,resourceNames="kubernetes.io/kubelet-serving",verbs=approve
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile will perform a series of checks before deciding whether the CSR should be approved or denied
func (r *CertificateSigningRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, returnErr error) {
	l := log.FromContext(ctx)

	var csr certificatesv1.CertificateSigningRequest
	if err := r.Client.Get(ctx, req.NamespacedName, &csr); err != nil {
		if apierrors.IsNotFound(err) {
			// we'll ignore not-found errors, since we can get them on deleted requests.
			return res, returnErr
		}

		l.Error(err, "Unable to get CSR with name: %s", req.Name)

		return res, returnErr
	}

	// baseline CSR checks - triage to ignore CSR we should process
	if csr.Spec.SignerName != certificatesv1.KubeletServingSignerName {
		l.V(4).Info("Ignoring non-kubelet-serving CSR.")
		return res, returnErr
	}

	if approved, denied := GetCertApprovalCondition(&csr.Status); approved || denied {
		l.V(3).Info("The CSR is already approved|denied. Ignoring", "approved", approved, "denied", denied)
		return res, returnErr
	}

	if len(csr.Status.Certificate) > 0 {
		l.V(3).Info("The CSR is already signed. No need to do anything else.")
		return res, returnErr
	}

	x509cr, err := ParseCSR(csr.Spec.Request)
	if err != nil {
		l.Error(err, fmt.Sprintf("unable to parse csr %q", csr.Name))
		return res, returnErr
	}

	if r.IgnoreNonSystemNodeCsr && !strings.HasPrefix(csr.Spec.Username, "system:node:") {
		l.V(0).Info("Ignoring a CSR with username different than system:node:")
		return res, returnErr
	}

	approved, reason, err := r.validate(ctx, &csr, x509cr)
	if err != nil {
		return res, err // returning a non-nil error to make this request be processed again in the reconcile function
	}

	ev := r.applyDecision(&csr, approved, reason, l)

	_, err = r.ClientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, req.Name, &csr, metav1.UpdateOptions{})

	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		// The CSR has been updated or deleted since we read it.
		// Requeue the CSR to try to reconciliate again.
		return ctrl.Result{Requeue: true}, nil
	}

	if err != nil {
		return ctrl.Result{}, fmt.Errorf("update CSR approval: %w", err)
	}

	r.recordDecision(&csr, ev)

	return res, nil
}

// validate runs the kubelet-serving checks in order and stops at the first failure.
// A non-nil error means a check could not complete and the CSR must be requeued.
func (r *CertificateSigningRequestReconciler) validate(ctx context.Context, csr *certificatesv1.CertificateSigningRequest, x509cr *x509.CertificateRequest) (bool, string, error) {
	l := log.FromContext(ctx)

	if !strings.HasPrefix(csr.Spec.Username, "system:node:") {
		reason := "CSR Spec.Username is not prefixed with system:node:"
		l.V(0).Info(logDenyingCSR + reason)

		return false, reason, nil
	}

	if len(x509cr.DNSNames)+len(x509cr.IPAddresses) == 0 {
		reason := "The x509 Cert Request SAN contains neither an IP address nor a DNS name"
		l.V(0).Info(logDenyingCSR + reason)

		return false, reason, nil
	}

	if x509cr.Subject.CommonName != csr.Spec.Username {
		reason := "CSR username does not match the parsed x509 certificate request commonname"
		l.V(0).Info(logDenyingCSR+reason,
			"commonName", x509cr.Subject.CommonName, "specUsername", csr.Spec.Username)

		return false, reason, nil
	}

	valid, reason, err := r.DNSCheck(ctx, csr, x509cr)
	if err != nil {
		return false, reason, err
	}

	if !valid {
		l.V(0).Info("Denying kubelet-serving CSR. DNS checks failed. Reason:" + reason)
		return false, reason, nil
	}

	valid, reason, err = r.WhitelistedIPCheck(csr, x509cr)
	if err != nil {
		return false, reason, err
	}

	if !valid {
		l.V(0).Info("Denying kubelet-serving CSR. IP whitelist check failed. Reason:" + reason)
		return false, reason, nil
	}

	if csr.Spec.ExpirationSeconds != nil && *csr.Spec.ExpirationSeconds > r.MaxExpirationSeconds {
		reason := "CSR spec.expirationSeconds is longer than the maximum allowed expiration second"
		l.V(0).Info("Denying kubelet-serving CSR. Reason:" + reason)

		return false, reason, nil
	}

	if valid, reason := ProviderChecks(csr, x509cr); !valid {
		l.V(0).Info("CSR request did not pass the provider-specific tests. Reason: " + reason)
		return false, reason, nil
	}

	l.V(0).Info("CSR approved")

	return true, "", nil
}

// decisionEvent is the event emitted for the outcome of the validation chain.
type decisionEvent struct {
	eventType string
	reason    string
	action    string
	message   string
}

// applyDecision sets the approval condition on the CSR and returns the event to emit once the update is saved.
// With the deny step skipped, the CSR is left untouched.
func (r *CertificateSigningRequestReconciler) applyDecision(csr *certificatesv1.CertificateSigningRequest, approved bool, reason string, l logr.Logger) decisionEvent {
	deniedMessage := deniedPrefix + reason

	switch {
	case approved:
		csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
			Type:               certificatesv1.CertificateApproved,
			Status:             corev1.ConditionTrue,
			Reason:             "kubelet-serving cert validated",
			Message:            approvedMessage,
			LastUpdateTime:     metav1.Now(),
			LastTransitionTime: metav1.Time{},
		})

		return decisionEvent{eventType: corev1.EventTypeNormal, reason: "Approved", action: "Approve", message: approvedMessage}
	case r.SkipDenyCSR:
		l.V(0).Info("Skipping the 'deny' step, the CSR will be left untouched.")

		return decisionEvent{eventType: corev1.EventTypeWarning, reason: "DenySkipped", action: "Deny", message: deniedMessage}
	default:
		csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
			Type:               certificatesv1.CertificateDenied,
			Status:             corev1.ConditionTrue,
			Reason:             "kubelet-serving cert denied",
			Message:            deniedMessage,
			LastUpdateTime:     metav1.Now(),
			LastTransitionTime: metav1.Time{},
		})

		return decisionEvent{eventType: corev1.EventTypeWarning, reason: "Denied", action: "Deny", message: deniedMessage}
	}
}

// recordDecision is fire-and-forget: the recorder broadcasts asynchronously and never fails the reconcile.
func (r *CertificateSigningRequestReconciler) recordDecision(csr *certificatesv1.CertificateSigningRequest, ev decisionEvent) {
	// the event cache key includes the regarding reference: without a stable resourceVersion
	// repeated events for the same CSR would not aggregate into one series
	regarding := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: csr.Name, UID: csr.UID},
	}

	r.EventRecorder.Eventf(regarding, nil, ev.eventType, ev.reason, ev.action, "%s", ev.message)
}

// SetupWithManager sets up the controller with the Manager.
func (r *CertificateSigningRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&certificatesv1.CertificateSigningRequest{}).
		Complete(r)
}
