package controller

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"net"
	"net/netip"
	"regexp"
	"testing"

	mockdns "github.com/foxcpp/go-mockdns"
	"github.com/stretchr/testify/require"
	"go4.org/netipx"
	certificatesv1 "k8s.io/api/certificates/v1"
)

func TestValidate(t *testing.T) {
	var ipSet netipx.IPSetBuilder
	ipSet.AddPrefix(netip.MustParsePrefix("192.168.0.0/16"))
	providerIPSet, err := ipSet.IPSet()
	require.NoError(t, err)

	r := &CertificateSigningRequestReconciler{Config: Config{
		RegexStr:             `^[\w-]*\.test\.ch$`,
		ProviderRegexp:       regexp.MustCompile(`^[\w-]*\.test\.ch$`).MatchString,
		ProviderIPSet:        providerIPSet,
		MaxExpirationSeconds: 3600,
		AllowedDNSNames:      1,
		DNSResolver: &mockdns.Resolver{Zones: map[string]mockdns.Zone{
			"node.test.ch.": {A: []string{"192.168.1.1"}},
		}},
	}}

	tooLong := int32(7200)
	maxExpiration := int32(3600)

	tests := []struct {
		name              string
		username          string
		commonName        string
		dnsNames          []string
		ips               []net.IP
		expirationSeconds *int32
		wantApproved      bool
		wantReason        string
	}{
		{
			name:         "valid CSR is approved",
			username:     "system:node:node",
			commonName:   "system:node:node",
			dnsNames:     []string{"node.test.ch"},
			ips:          []net.IP{{192, 168, 1, 1}},
			wantApproved: true,
		},
		{
			name:       "first failing check wins",
			username:   "node",
			commonName: "other",
			wantReason: "CSR Spec.Username is not prefixed with system:node:",
		},
		{
			name:       "no SAN",
			username:   "system:node:node",
			commonName: "system:node:node",
			wantReason: "The x509 Cert Request SAN contains neither an IP address nor a DNS name",
		},
		{
			name:       "common name differs from username",
			username:   "system:node:node",
			commonName: "other",
			dnsNames:   []string{"node.test.ch"},
			wantReason: "CSR username does not match the parsed x509 certificate request commonname",
		},
		{
			name:       "DNS name not allowed by provider regex",
			username:   "system:node:node",
			commonName: "system:node:node",
			dnsNames:   []string{"node.evil.io"},
			wantReason: `The SAN DNS name "node.evil.io" in the x509 CR is not allowed by the Cloud provider regex`,
		},
		{
			name:       "IP not whitelisted",
			username:   "system:node:node",
			commonName: "system:node:node",
			ips:        []net.IP{{9, 9, 9, 9}},
			wantReason: "One of the SAN IP addresses, 9.9.9.9, is not part of the allowed IP Prefixes/Subnets",
		},
		{
			name:              "expiration too long",
			username:          "system:node:node",
			commonName:        "system:node:node",
			dnsNames:          []string{"node.test.ch"},
			expirationSeconds: &tooLong,
			wantReason:        "CSR spec.expirationSeconds is longer than the maximum allowed expiration second",
		},
		{
			name:              "expiration equal to maximum is approved",
			username:          "system:node:node",
			commonName:        "system:node:node",
			dnsNames:          []string{"node.test.ch"},
			expirationSeconds: &maxExpiration,
			wantApproved:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			csr := &certificatesv1.CertificateSigningRequest{Spec: certificatesv1.CertificateSigningRequestSpec{
				Username:          tt.username,
				ExpirationSeconds: tt.expirationSeconds,
			}}
			x509cr := &x509.CertificateRequest{
				Subject:     pkix.Name{CommonName: tt.commonName},
				DNSNames:    tt.dnsNames,
				IPAddresses: tt.ips,
			}

			approved, reason, err := r.validate(t.Context(), csr, x509cr)
			require.NoError(t, err)
			require.Equal(t, tt.wantApproved, approved)

			if tt.wantReason == "" {
				require.Empty(t, reason)
				return
			}

			require.Contains(t, reason, tt.wantReason)
		})
	}
}
