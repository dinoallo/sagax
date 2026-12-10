// Package testutil provides certificate helpers for tests.
package testutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/dinoallo/sagax/internal/sshca"
)

// Bundle contains test certificate and key paths.
type Bundle struct {
	CAFile           string
	BrokerCertFile   string
	BrokerKeyFile    string
	ClientCertFile   string
	ClientKeyFile    string
	EnrolledCertFile string
	EnrolledKeyFile  string
	AgentCertFile    string
	AgentKeyFile     string
}

// Generate writes a self-signed CA, a broker server certificate valid for
// localhost, and a client certificate into dir.
func Generate(dir string) (*Bundle, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Sagax Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		SubjectKeyId:          []byte{1},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	bundle := &Bundle{
		CAFile:           filepath.Join(dir, "ca.crt"),
		BrokerCertFile:   filepath.Join(dir, "broker.crt"),
		BrokerKeyFile:    filepath.Join(dir, "broker.key"),
		ClientCertFile:   filepath.Join(dir, "client.crt"),
		ClientKeyFile:    filepath.Join(dir, "client.key"),
		EnrolledCertFile: filepath.Join(dir, "enrolled.crt"),
		EnrolledKeyFile:  filepath.Join(dir, "enrolled.key"),
		AgentCertFile:    filepath.Join(dir, "agent.crt"),
		AgentKeyFile:     filepath.Join(dir, "agent.key"),
	}
	if err := writePEM(bundle.CAFile, "CERTIFICATE", caDER, 0o644); err != nil {
		return nil, err
	}
	caKeyDER, err := x509.MarshalECPrivateKey(caKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(filepath.Join(dir, "ca.key"), "EC PRIVATE KEY", caKeyDER, 0o600); err != nil {
		return nil, err
	}

	brokerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	brokerTemplate := &x509.Certificate{
		SerialNumber:   big.NewInt(2),
		Subject:        pkix.Name{CommonName: "sagax-test-broker"},
		NotBefore:      time.Now().Add(-time.Hour),
		NotAfter:       time.Now().Add(24 * time.Hour),
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:       []string{"localhost", "broker.sagax.local"},
		IPAddresses:    []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		AuthorityKeyId: caCert.SubjectKeyId,
	}
	brokerDER, err := x509.CreateCertificate(rand.Reader, brokerTemplate, caCert, &brokerKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.BrokerCertFile, "CERTIFICATE", brokerDER, 0o644); err != nil {
		return nil, err
	}
	brokerKeyDER, err := x509.MarshalECPrivateKey(brokerKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.BrokerKeyFile, "EC PRIVATE KEY", brokerKeyDER, 0o600); err != nil {
		return nil, err
	}

	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	clientTemplate := &x509.Certificate{
		SerialNumber:   big.NewInt(3),
		Subject:        pkix.Name{CommonName: "sagax-test-client"},
		NotBefore:      time.Now().Add(-time.Hour),
		NotAfter:       time.Now().Add(24 * time.Hour),
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		AuthorityKeyId: caCert.SubjectKeyId,
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.ClientCertFile, "CERTIFICATE", clientDER, 0o644); err != nil {
		return nil, err
	}
	clientKeyDER, err := x509.MarshalECPrivateKey(clientKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.ClientKeyFile, "EC PRIVATE KEY", clientKeyDER, 0o600); err != nil {
		return nil, err
	}

	// An enrolled user certificate, as issued by sagaxd login.
	enrolledKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	enrolledTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(4),
		Subject: pkix.Name{
			CommonName:         "alice",
			Organization:       []string{"sagax"},
			OrganizationalUnit: []string{"enrolled"},
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		AuthorityKeyId:        caCert.SubjectKeyId,
	}
	enrolledDER, err := x509.CreateCertificate(rand.Reader, enrolledTemplate, caCert, &enrolledKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.EnrolledCertFile, "CERTIFICATE", enrolledDER, 0o644); err != nil {
		return nil, err
	}
	enrolledKeyDER, err := x509.MarshalECPrivateKey(enrolledKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.EnrolledKeyFile, "EC PRIVATE KEY", enrolledKeyDER, 0o600); err != nil {
		return nil, err
	}

	// An agent certificate, as generated by deploy/certs/gen-certs.sh.
	agentKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	agentTemplate := &x509.Certificate{
		SerialNumber:   big.NewInt(5),
		Subject:        pkix.Name{CommonName: "sagax-agent", OrganizationalUnit: []string{"agent"}},
		NotBefore:      time.Now().Add(-time.Hour),
		NotAfter:       time.Now().Add(24 * time.Hour),
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		AuthorityKeyId: caCert.SubjectKeyId,
	}
	agentDER, err := x509.CreateCertificate(rand.Reader, agentTemplate, caCert, &agentKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.AgentCertFile, "CERTIFICATE", agentDER, 0o644); err != nil {
		return nil, err
	}
	agentKeyDER, err := x509.MarshalECPrivateKey(agentKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(bundle.AgentKeyFile, "EC PRIVATE KEY", agentKeyDER, 0o600); err != nil {
		return nil, err
	}
	return bundle, nil
}

// GenerateSSHCA writes an ed25519 OpenSSH user CA key into dir and returns
// its path.
func GenerateSSHCA(dir string) (string, error) {
	privatePEM, _, err := sshca.GenerateKey()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "ssh_user_ca")
	if err := os.WriteFile(path, privatePEM, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func writePEM(path, blockType string, der []byte, mode os.FileMode) error {
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if data == nil {
		return fmt.Errorf("encode PEM %s", path)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}
