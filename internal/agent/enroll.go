package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/identity"
)

const (
	agentCertName      = "agent.crt"
	agentKeyName       = "agent.key"
	agentCAName        = "ca.crt"
	renewRetryInterval = time.Minute
)

// identityManager handles agent certificate enrollment, persistence, and
// automatic renewal under IdentityDir.
type identityManager struct {
	brokerURL        string
	serverName       string
	timeout          time.Duration
	identityDir      string
	caFile           string
	caPin            string
	enrollToken      string
	enrollTokenFile  string
	enrollAuthMethod string
	enrollSubject    string
	sshUserCAOut     string
	logger           *log.Logger

	lastRenewAttempt time.Time
}

func newIdentityManager(cfg Config, defaultSubject string, logger *log.Logger) *identityManager {
	subject := strings.TrimSpace(cfg.EnrollSubject)
	if subject == "" {
		subject = strings.TrimSpace(defaultSubject)
	}
	return &identityManager{
		brokerURL:        cfg.BrokerURL,
		serverName:       cfg.ServerName,
		timeout:          cfg.Timeout,
		identityDir:      cfg.IdentityDir,
		caFile:           cfg.CAFile,
		caPin:            strings.TrimSpace(cfg.CAPin),
		enrollToken:      cfg.EnrollToken,
		enrollTokenFile:  cfg.EnrollTokenFile,
		enrollAuthMethod: strings.ToLower(strings.TrimSpace(cfg.EnrollAuthMethod)),
		enrollSubject:    subject,
		sshUserCAOut:     strings.TrimSpace(cfg.SSHUserCAOut),
		logger:           logger,
	}
}

func (m *identityManager) paths() (caPath, certPath, keyPath string) {
	caPath = filepath.Join(m.identityDir, agentCAName)
	certPath = filepath.Join(m.identityDir, agentCertName)
	keyPath = filepath.Join(m.identityDir, agentKeyName)
	return caPath, certPath, keyPath
}

// ensure makes sure a valid agent certificate exists on disk, enrolling or
// renewing as needed, and returns the CA, certificate, and key paths.
func (m *identityManager) ensure(ctx context.Context) (caPath, certPath, keyPath string, err error) {
	if strings.TrimSpace(m.identityDir) == "" {
		return "", "", "", errors.New("identity directory is required for agent enrollment")
	}
	if err := os.MkdirAll(m.identityDir, 0o700); err != nil {
		return "", "", "", fmt.Errorf("create identity directory: %w", err)
	}
	caPath, certPath, keyPath = m.paths()
	effectiveCA := m.effectiveCAFile(caPath)

	if cert, certPEM, readErr := readLeafCert(certPath); readErr == nil && fileExists(keyPath) && effectiveCA != "" {
		now := time.Now()
		if now.Before(cert.NotAfter) {
			if identity.IsEnrolledCert(cert) && inRenewalWindow(cert, now) {
				if renewErr := m.renewWithMTLS(ctx, effectiveCA, certPath, keyPath, cert.Subject.CommonName); renewErr != nil {
					m.logger.Printf("warning: startup certificate renewal failed (keeping valid cert): %v", renewErr)
				} else {
					effectiveCA = m.effectiveCAFile(caPath)
				}
			}
			return effectiveCA, certPath, keyPath, nil
		}
		// Existing certificate has expired: try tokenless expired-cert renewal
		// before consuming an enrollment token.
		if identity.IsEnrolledCert(cert) {
			if renewErr := m.renewExpired(ctx, effectiveCA, keyPath, certPEM, cert.Subject.CommonName); renewErr == nil {
				return m.effectiveCAFile(caPath), certPath, keyPath, nil
			} else {
				m.logger.Printf("warning: expired certificate renewal failed: %v", renewErr)
			}
		}
	}

	token, err := m.readEnrollToken()
	if err != nil {
		return "", "", "", err
	}
	if token == "" {
		return "", "", "", errors.New("no valid agent certificate in identity directory and no enrollment token provided")
	}
	if err := m.enrollWithToken(ctx, token); err != nil {
		return "", "", "", err
	}
	return m.effectiveCAFile(caPath), certPath, keyPath, nil
}

// maybeRenew checks whether the enrolled certificate should be renewed and
// refreshes it on disk when inside the renewal window or expired.
func (m *identityManager) maybeRenew(ctx context.Context) (bool, error) {
	caPath, certPath, keyPath := m.paths()
	effectiveCA := m.effectiveCAFile(caPath)
	if effectiveCA == "" || !fileExists(keyPath) {
		return false, nil
	}
	cert, certPEM, err := readLeafCert(certPath)
	if err != nil || !identity.IsEnrolledCert(cert) {
		return false, nil
	}
	now := time.Now()
	expired := !now.Before(cert.NotAfter)
	if !expired && !inRenewalWindow(cert, now) {
		return false, nil
	}
	if !m.lastRenewAttempt.IsZero() && now.Sub(m.lastRenewAttempt) < renewRetryInterval {
		return false, nil
	}
	m.lastRenewAttempt = now
	if expired {
		if err := m.renewExpired(ctx, effectiveCA, keyPath, certPEM, cert.Subject.CommonName); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := m.renewWithMTLS(ctx, effectiveCA, certPath, keyPath, cert.Subject.CommonName); err != nil {
		return false, err
	}
	return true, nil
}

// forceRenew tries to renew immediately (for example after a 401 heartbeat).
func (m *identityManager) forceRenew(ctx context.Context) (bool, error) {
	m.lastRenewAttempt = time.Time{}
	caPath, certPath, keyPath := m.paths()
	effectiveCA := m.effectiveCAFile(caPath)
	if effectiveCA == "" || !fileExists(keyPath) {
		return false, nil
	}
	cert, certPEM, err := readLeafCert(certPath)
	if err != nil || !identity.IsEnrolledCert(cert) {
		return false, nil
	}
	if !time.Now().Before(cert.NotAfter) {
		if err := m.renewExpired(ctx, effectiveCA, keyPath, certPEM, cert.Subject.CommonName); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := m.renewWithMTLS(ctx, effectiveCA, certPath, keyPath, cert.Subject.CommonName); err != nil {
		return false, err
	}
	return true, nil
}

func (m *identityManager) enrollWithToken(ctx context.Context, token string) error {
	caPath, certPath, keyPath := m.paths()
	keyPEM, err := loadOrCreateAgentKey(keyPath)
	if err != nil {
		return err
	}
	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		return err
	}
	subject := m.resolveSubject(certPath)
	csrPEM, err := identity.NewCSR(key, subject)
	if err != nil {
		return fmt.Errorf("create CSR: %w", err)
	}
	parsed, parseErr := identity.ParseToken(token)
	method := m.enrollAuthMethod
	if method == "" {
		method = "auto"
	}
	switch method {
	case "auto":
		if parseErr == nil {
			method = "token"
		} else {
			method = "kubernetes"
		}
	case "token":
		if parseErr != nil {
			return fmt.Errorf("invalid enrollment token: %w", parseErr)
		}
	case "kubernetes":
	default:
		return fmt.Errorf("invalid --enroll-auth-method %q (want auto, token, or kubernetes)", method)
	}
	var explicitPin []byte
	if m.caPin != "" {
		var err error
		explicitPin, err = parseCAPin(m.caPin)
		if err != nil {
			return err
		}
	}
	cfg := brokerclient.Config{
		BaseURL:           m.brokerURL,
		ServerName:        m.serverName,
		Timeout:           m.timeout,
		AllowNoClientCert: true,
	}
	switch {
	case m.caFile != "" && fileExists(m.caFile):
		cfg.CAFile = m.caFile
	case fileExists(caPath):
		cfg.CAFile = caPath
	case len(explicitPin) > 0:
		cfg.CAPin = explicitPin
	case method == "token" && len(parsed.CAPin) > 0:
		cfg.CAPin = parsed.CAPin
	default:
		return errors.New("agent enrollment requires --ca, --ca-pin, or a sagax1 token with an embedded CA pin")
	}
	client, err := brokerclient.New(cfg)
	if err != nil {
		return err
	}
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: csrPEM,
		Token:  token,
		Method: method,
	})
	if err != nil {
		return fmt.Errorf("enroll agent: %w", err)
	}
	if err := m.persistEnrollment(resp.CAPEM, resp.CertificatePEM, resp.SSHUserCAPublicKey); err != nil {
		return err
	}
	m.logger.Printf("enrolled agent certificate subject=%s role=%s expires=%s", resp.Subject, resp.Role, resp.ExpiresAt.Format(time.RFC3339))
	return nil
}

func (m *identityManager) renewWithMTLS(ctx context.Context, caFile, certPath, keyPath, subject string) error {
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("read agent key: %w", err)
	}
	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		return err
	}
	csrPEM, err := identity.NewCSR(key, subject)
	if err != nil {
		return fmt.Errorf("create renewal CSR: %w", err)
	}
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:    m.brokerURL,
		CAFile:     caFile,
		CertFile:   certPath,
		KeyFile:    keyPath,
		ServerName: m.serverName,
		Timeout:    m.timeout,
	})
	if err != nil {
		return err
	}
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: csrPEM,
		Method: "mtls",
	})
	if err != nil {
		return err
	}
	if err := m.persistEnrollment(resp.CAPEM, resp.CertificatePEM, resp.SSHUserCAPublicKey); err != nil {
		return err
	}
	m.logger.Printf("renewed agent certificate subject=%s expires=%s", resp.Subject, resp.ExpiresAt.Format(time.RFC3339))
	return nil
}

func (m *identityManager) renewExpired(ctx context.Context, caFile, keyPath string, expiredCertPEM []byte, subject string) error {
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("read agent key: %w", err)
	}
	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		return err
	}
	csrPEM, err := identity.NewCSR(key, subject)
	if err != nil {
		return fmt.Errorf("create expired renewal CSR: %w", err)
	}
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:           m.brokerURL,
		CAFile:            caFile,
		ServerName:        m.serverName,
		Timeout:           m.timeout,
		AllowNoClientCert: true,
	})
	if err != nil {
		return err
	}
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM:                csrPEM,
		Method:                "expired-cert",
		RenewalCertificatePEM: expiredCertPEM,
	})
	if err != nil {
		return err
	}
	if err := m.persistEnrollment(resp.CAPEM, resp.CertificatePEM, resp.SSHUserCAPublicKey); err != nil {
		return err
	}
	m.logger.Printf("renewed expired agent certificate subject=%s expires=%s", resp.Subject, resp.ExpiresAt.Format(time.RFC3339))
	return nil
}

func (m *identityManager) persistEnrollment(caPEM, certPEM, sshUserCAPub string) error {
	caPath, certPath, _ := m.paths()
	if strings.TrimSpace(caPEM) != "" {
		if err := writeFileAtomic(caPath, []byte(caPEM), 0o644); err != nil {
			return fmt.Errorf("write broker CA: %w", err)
		}
	}
	if err := writeFileAtomic(certPath, []byte(certPEM), 0o644); err != nil {
		return fmt.Errorf("write agent certificate: %w", err)
	}
	if m.sshUserCAOut != "" && strings.TrimSpace(sshUserCAPub) != "" {
		if err := syncSSHUserCA(m.sshUserCAOut, sshUserCAPub); err != nil {
			return fmt.Errorf("write SSH user CA public key: %w", err)
		}
		m.logger.Printf("synced SSH user CA public key to %s", m.sshUserCAOut)
	}
	return nil
}

func (m *identityManager) readEnrollToken() (string, error) {
	if tok := strings.TrimSpace(m.enrollToken); tok != "" {
		return tok, nil
	}
	if path := strings.TrimSpace(m.enrollTokenFile); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return "", nil
			}
			return "", fmt.Errorf("read enroll token file %s: %w", path, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
}

func (m *identityManager) effectiveCAFile(storedCAPath string) string {
	if fileExists(storedCAPath) {
		return storedCAPath
	}
	if m.caFile != "" && fileExists(m.caFile) {
		return m.caFile
	}
	return ""
}

func (m *identityManager) resolveSubject(certPath string) string {
	if m.enrollSubject != "" {
		return m.enrollSubject
	}
	if cert, _, err := readLeafCert(certPath); err == nil && strings.TrimSpace(cert.Subject.CommonName) != "" {
		return strings.TrimSpace(cert.Subject.CommonName)
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return "sagax-agent"
}

func loadOrCreateAgentKey(path string) ([]byte, error) {
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		return data, nil
	}
	key, err := identity.GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("generate agent key: %w", err)
	}
	keyPEM, err := identity.EncodePrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode agent key: %w", err)
	}
	if err := writeFileAtomic(path, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	return keyPEM, nil
}

func readLeafCert(path string) (*x509.Certificate, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil, errors.New("certificate file does not contain a CERTIFICATE PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, data, nil
}

func inRenewalWindow(cert *x509.Certificate, now time.Time) bool {
	lifetime := cert.NotAfter.Sub(cert.NotBefore)
	if lifetime <= 0 {
		return false
	}
	return cert.NotAfter.Sub(now) <= lifetime/3
}

func syncSSHUserCA(path, pubLine string) error {
	want := []byte(strings.TrimSpace(pubLine) + "\n")
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, want) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(path, want, 0o644)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sagax-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// parseCAPin decodes a SHA-256 CA certificate fingerprint from either hex
// (with optional "sha256:" prefix and colons) or raw base64url.
func parseCAPin(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "sha256:")
	s = strings.TrimPrefix(s, "SHA256:")
	hexClean := strings.ReplaceAll(s, ":", "")
	if len(hexClean) == sha256.Size*2 {
		if b, err := hex.DecodeString(hexClean); err == nil && len(b) == sha256.Size {
			return b, nil
		}
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil && len(b) == sha256.Size {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == sha256.Size {
		return b, nil
	}
	return nil, fmt.Errorf("invalid --ca-pin %q (want 64-char hex or base64url SHA-256 of broker CA DER)", raw)
}
