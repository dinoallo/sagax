package identity

import (
	"crypto"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// DefaultCertTTL is the lifetime of a client certificate issued by sagaxd.
const DefaultCertTTL = 24 * time.Hour

// Issuer signs client certificates with the broker CA.
type Issuer struct {
	caCert *x509.Certificate
	caKey  crypto.Signer
	ttl    time.Duration
}

// NewIssuer loads the CA certificate and private key. Both PEM and PKCS#8
// private keys are accepted.
func NewIssuer(caCertPEM, caKeyPEM []byte, ttl time.Duration) (*Issuer, error) {
	if len(caCertPEM) == 0 || len(caKeyPEM) == 0 {
		return nil, errors.New("CA certificate and CA key are required")
	}
	block, _ := pem.Decode(caCertPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("CA PEM must contain a CERTIFICATE block")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate: %w", err)
	}
	if !caCert.IsCA {
		return nil, errors.New("CA certificate is not a CA")
	}
	caKey, err := ParsePrivateKey(caKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("load CA key: %w", err)
	}
	if !publicKeysEqual(caCert.PublicKey, caKey.Public()) {
		return nil, errors.New("CA key does not match the CA certificate")
	}
	if ttl <= 0 {
		ttl = DefaultCertTTL
	}
	return &Issuer{caCert: caCert, caKey: caKey, ttl: ttl}, nil
}

// TTL returns the configured certificate lifetime.
func (i *Issuer) TTL() time.Duration { return i.ttl }

// CACertPEM returns the CA certificate in PEM form. Clients store it as the
// trust anchor for broker connections.
func (i *Issuer) CACertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.caCert.Raw})
}

// CACert returns the parsed CA certificate.
func (i *Issuer) CACert() *x509.Certificate { return i.caCert }

// Issue signs a client certificate for the CSR public key. The CSR's
// requested extensions are intentionally ignored; the issuer always emits a
// non-CA, client-auth-only leaf.
func (i *Issuer) Issue(csr *x509.CertificateRequest, subject string, now time.Time) (certPEM []byte, expiresAt time.Time, err error) {
	return i.IssueWithRole(csr, subject, RoleClient, now)
}

// IssueWithRole signs a client or agent certificate for the CSR public key.
// RoleClient emits OU=enrolled; RoleAgent emits OU=enrolled and OU=agent so
// the agent can report heartbeats/SSH targets and renew itself over mTLS.
func (i *Issuer) IssueWithRole(csr *x509.CertificateRequest, subject, role string, now time.Time) (certPEM []byte, expiresAt time.Time, err error) {
	normalizedRole, err := NormalizeRole(role)
	if err != nil {
		return nil, time.Time{}, err
	}
	subject = sanitizeCommonName(subject)
	if subject == "" {
		subject = sanitizeCommonName(csr.Subject.CommonName)
	}
	if subject == "" {
		return nil, time.Time{}, errors.New("a certificate subject is required")
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("generate serial number: %w", err)
	}
	notBefore := now.Add(-5 * time.Minute)
	notAfter := now.Add(i.ttl)
	ski, err := subjectKeyID(csr.PublicKey)
	if err != nil {
		return nil, time.Time{}, err
	}
	ous := []string{EnrolledOU}
	if normalizedRole == RoleAgent {
		ous = append(ous, AgentOU)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:         subject,
			Organization:       []string{EnrolledOrg},
			OrganizationalUnit: ous,
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		AuthorityKeyId:        i.caCert.SubjectKeyId,
		SubjectKeyId:          ski,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, i.caCert, csr.PublicKey, i.caKey)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("create client certificate: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	// Include the CA so the peer can build the chain even when it does not
	// have the CA on disk.
	if caPEM := i.CACertPEM(); len(caPEM) > 0 {
		certPEM = append(certPEM, caPEM...)
	}
	return certPEM, notAfter, nil
}

func publicKeysEqual(a, b crypto.PublicKey) bool {
	aDER, errA := x509.MarshalPKIXPublicKey(a)
	bDER, errB := x509.MarshalPKIXPublicKey(b)
	return errA == nil && errB == nil && string(aDER) == string(bDER)
}

func subjectKeyID(pub crypto.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("encode public key: %w", err)
	}
	sum := sha1.Sum(der) // #nosec G401 -- subject key identifier, not a signature
	return sum[:], nil
}

// IsEnrolledCert reports whether a certificate was issued by this package.
func IsEnrolledCert(cert *x509.Certificate) bool {
	if cert == nil || cert.IsCA {
		return false
	}
	hasOU := false
	for _, ou := range cert.Subject.OrganizationalUnit {
		if ou == EnrolledOU {
			hasOU = true
			break
		}
	}
	if !hasOU {
		return false
	}
	for _, ou := range cert.ExtKeyUsage {
		if ou == x509.ExtKeyUsageClientAuth {
			return true
		}
	}
	return false
}
