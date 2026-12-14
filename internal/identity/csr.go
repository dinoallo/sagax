package identity

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// GenerateKey creates a P-256 private key for a new client identity.
func GenerateKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// EncodePrivateKey returns the SEC1 PEM encoding of an ECDSA private key.
func EncodePrivateKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// ParsePrivateKey reads an ECDSA or PKCS#8 private key from PEM.
func ParsePrivateKey(pemBytes []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found in private key")
	}
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	if any, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		switch key := any.(type) {
		case *ecdsa.PrivateKey:
			return key, nil
		case ed25519.PrivateKey:
			return key, nil
		case crypto.Signer:
			return key, nil
		}
		return nil, errors.New("unsupported private key type in PKCS#8 block")
	}
	return nil, errors.New("unsupported private key PEM block")
}

// NewCSR builds a certificate signing request for key with commonName.
func NewCSR(key crypto.Signer, commonName string) ([]byte, error) {
	subject := sanitizeCommonName(commonName)
	if subject == "" {
		return nil, errors.New("a certificate common name is required")
	}
	template := &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: subject},
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		return nil, fmt.Errorf("create certificate request: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// ParseCSR decodes and validates a PEM certificate request. Only the subject
// and public key are used; requested extensions are ignored so a caller
// cannot ask for CA constraints or unrelated key usages.
func ParseCSR(pemBytes []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("csr_pem must contain a CERTIFICATE REQUEST PEM block")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate request: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("certificate request signature: %w", err)
	}
	switch pub := csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		switch pub.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
		default:
			return nil, errors.New("csr public key must use P-256, P-384, or P-521")
		}
	case ed25519.PublicKey:
	default:
		return nil, errors.New("csr public key must be ECDSA or Ed25519")
	}
	if cn := csr.Subject.CommonName; cn != "" && sanitizeCommonName(cn) == "" {
		return nil, errors.New("csr common name contains only unsupported characters")
	}
	return csr, nil
}

// PublicKeyMatches reports whether the CSR was signed by the private key
// corresponding to cert's public key. It is used by expired-certificate
// renewal to prove that the caller still owns the identity.
func PublicKeyMatches(cert *x509.Certificate, csr *x509.CertificateRequest) bool {
	if cert == nil || csr == nil {
		return false
	}
	return publicKeysEqual(cert.PublicKey, csr.PublicKey)
}

// sanitizeCommonName keeps a short printable label and drops control
// characters and PEM/JSON-breaking characters.
func sanitizeCommonName(in string) string {
	in = strings.TrimSpace(in)
	var b strings.Builder
	for _, r := range in {
		if unicode.IsControl(r) || r == '"' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len([]rune(out)) > 64 {
		runes := []rune(out)
		out = strings.TrimSpace(string(runes[:64]))
	}
	return out
}
