// Package identity implements certificate enrollment for sagaxd and the
// sagax CLI: one-time tokens, Kubernetes TokenReview authentication, CSR
// validation, and short-lived client certificate issuance.
package identity

import (
	"crypto/x509"
	"fmt"
	"strings"
	"time"
)

// Enrollment authentication methods. They are recorded on issued
// certificates and in the broker log for auditing.
const (
	MethodToken      = "token"
	MethodKubernetes = "kubernetes"
	MethodRenewal    = "mtls-renewal"
)

// Enrollment roles distinguish interactive CLI/automation clients from
// cluster/host agents.
const (
	RoleClient = "client"
	RoleAgent  = "agent"
)

// EnrolledOrg and EnrolledOU mark certificates issued by this package. The
// renewal path requires them so that unrelated client certificates (for
// example a static agent certificate signed by the same CA) cannot mint new
// identities.
const (
	EnrolledOrg = "sagax"
	EnrolledOU  = "enrolled"
	// AgentOU marks agent certificates. Agents report cluster and SSH host
	// state, so they must be distinguishable from enrolled user certificates.
	AgentOU = "agent"
)

// NormalizeRole validates an enrollment role. An empty value defaults to
// RoleClient for backward compatibility with existing token files.
func NormalizeRole(role string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "", RoleClient:
		return RoleClient, nil
	case RoleAgent:
		return RoleAgent, nil
	default:
		return "", fmt.Errorf("invalid enrollment role %q (want %q or %q)", role, RoleClient, RoleAgent)
	}
}

// Identity is the resolved caller of an enrollment request.
type Identity struct {
	// Subject is the stable identifier written into the certificate CN.
	// For agent tokens, Subject may also be a glob pattern (for example
	// "pve/*") that constrains the CSR common name.
	Subject string
	// Name is a human-friendly label used in logs.
	Name string
	// Role controls the issued certificate's OU markers (client or agent).
	Role string
	// Groups carries optional authorization hints. They are not encoded in
	// the certificate; the broker resolves them from its own state.
	Groups []string
	// Method records how the identity was authenticated.
	Method string
	// ExpiresAt is when the credential stops being valid.
	ExpiresAt time.Time
}

// IsAgentCert reports whether a certificate was issued to a sagax agent.
func IsAgentCert(cert *x509.Certificate) bool {
	return hasOU(cert, AgentOU)
}

func hasOU(cert *x509.Certificate, want string) bool {
	if cert == nil {
		return false
	}
	for _, ou := range cert.Subject.OrganizationalUnit {
		if ou == want {
			return true
		}
	}
	return false
}
