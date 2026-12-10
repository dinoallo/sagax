// Package identity implements certificate enrollment for sagaxd and the
// sagax CLI: one-time tokens, Kubernetes TokenReview authentication, CSR
// validation, and short-lived client certificate issuance.
package identity

import (
	"crypto/x509"
	"time"
)

// Enrollment authentication methods. They are recorded on issued
// certificates and in the broker log for auditing.
const (
	MethodToken      = "token"
	MethodKubernetes = "kubernetes"
	MethodRenewal    = "mtls-renewal"
)

// EnrolledOrg and EnrolledOU mark certificates issued by this package. The
// renewal path requires them so that unrelated client certificates (for
// example an agent certificate signed by the same CA) cannot mint new
// identities.
const (
	EnrolledOrg = "sagax"
	EnrolledOU  = "enrolled"
	// AgentOU marks agent certificates. Agents report cluster and SSH host
	// state, so they must be distinguishable from enrolled user certificates.
	AgentOU = "agent"
)

// Identity is the resolved caller of an enrollment request.
type Identity struct {
	// Subject is the stable identifier written into the certificate CN.
	Subject string
	// Name is a human-friendly label used in logs.
	Name string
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
