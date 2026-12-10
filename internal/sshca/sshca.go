// Package sshca implements OpenSSH user-certificate signing for sagaxd. It
// is deliberately separate from the X.509 broker CA: SSH certificates use a
// different format and are signed by an OpenSSH CA key held by sagaxd.
package sshca

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// DefaultCertTTL is the lifetime of an issued SSH user certificate.
const DefaultCertTTL = time.Hour

// CA signs SSH user certificates with an OpenSSH CA key.
type CA struct {
	signer ssh.Signer
	ttl    time.Duration
}

// New loads an OpenSSH user CA private key in OpenSSH or PEM format.
func New(userCAKeyPEM []byte, ttl time.Duration) (*CA, error) {
	if len(userCAKeyPEM) == 0 {
		return nil, errors.New("SSH user CA key is required")
	}
	signer, err := ssh.ParsePrivateKey(userCAKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse SSH user CA key: %w", err)
	}
	if ttl <= 0 {
		ttl = DefaultCertTTL
	}
	return &CA{signer: signer, ttl: ttl}, nil
}

// TTL returns the configured certificate lifetime.
func (c *CA) TTL() time.Duration { return c.ttl }

// PublicKey returns the CA public key.
func (c *CA) PublicKey() ssh.PublicKey { return c.signer.PublicKey() }

// PublicKeyLine returns the CA public key in authorized_keys form.
func (c *CA) PublicKeyLine() string { return PublicKeyLine(c.PublicKey()) }

// Sign issues a short-lived user certificate for pub. Only permit-pty is
// granted; forwarding and agent access stay disabled unless a later change
// makes them explicit.
func (c *CA) Sign(pub ssh.PublicKey, keyID string, principals []string, now time.Time) (*ssh.Certificate, error) {
	if pub == nil {
		return nil, errors.New("a public key is required")
	}
	if strings.TrimSpace(keyID) == "" {
		return nil, errors.New("a certificate key id is required")
	}
	if len(principals) == 0 {
		return nil, errors.New("at least one principal is required")
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 63))
	if err != nil {
		return nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	cert := &ssh.Certificate{
		Serial:          serial.Uint64(),
		Key:             pub,
		CertType:        ssh.UserCert,
		KeyId:           keyID,
		ValidPrincipals: append([]string(nil), principals...),
		ValidAfter:      uint64(now.Add(-5 * time.Minute).Unix()),
		ValidBefore:     uint64(now.Add(c.ttl).Unix()),
		Permissions: ssh.Permissions{
			Extensions: map[string]string{"permit-pty": ""},
		},
	}
	if err := cert.SignCert(rand.Reader, c.signer); err != nil {
		return nil, fmt.Errorf("sign SSH certificate: %w", err)
	}
	return cert, nil
}

// CertificateLine renders a certificate in authorized_keys form. OpenSSH
// expects this in the <identity>-cert.pub file next to the private key.
func CertificateLine(cert *ssh.Certificate) string {
	return strings.TrimRight(string(ssh.MarshalAuthorizedKey(cert)), "\n")
}

// ParsePublicKey reads a bare ed25519 public key in authorized_keys form.
// Certificates, options, and other key types are rejected.
func ParsePublicKey(line string) (ssh.PublicKey, error) {
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	if len(options) > 0 {
		return nil, errors.New("public key must not contain authorized_keys options")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("public key must contain exactly one key")
	}
	if pub.Type() != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("public key must be %s, got %s", ssh.KeyAlgoED25519, pub.Type())
	}
	return pub, nil
}

// ParseHostKey reads a host public key in authorized_keys form and returns
// the normalized line. Any OpenSSH key type is accepted.
func ParseHostKey(line string) (ssh.PublicKey, string, error) {
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return nil, "", fmt.Errorf("parse host key: %w", err)
	}
	if len(options) > 0 {
		return nil, "", errors.New("host key must not contain authorized_keys options")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return nil, "", errors.New("host key must contain exactly one key")
	}
	if strings.HasSuffix(pub.Type(), "-cert-v01@openssh.com") {
		return nil, "", errors.New("host certificates are not supported; report the host public key")
	}
	return pub, PublicKeyLine(pub), nil
}

// PublicKeyLine renders a public key in authorized_keys form.
func PublicKeyLine(pub ssh.PublicKey) string {
	return strings.TrimRight(string(ssh.MarshalAuthorizedKey(pub)), "\n")
}

// GenerateKey creates an ed25519 private key in OpenSSH format and returns
// its PEM bytes and the public key line.
func GenerateKey() (privatePEM []byte, publicLine string, err error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("generate ed25519 key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(key, "sagax session key")
	if err != nil {
		return nil, "", fmt.Errorf("marshal private key: %w", err)
	}
	privatePEM = pem.EncodeToMemory(block)
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, "", fmt.Errorf("create signer: %w", err)
	}
	return privatePEM, PublicKeyLine(signer.PublicKey()), nil
}

// Policy maps enrolled subjects to SSH targets and principals. It is deny by
// default: a rule must explicitly match the subject, target, and principal.
type Policy struct {
	Rules []Rule `json:"rules"`
}

// Rule is one allow rule. Patterns use path.Match syntax; "*" matches any
// single path segment.
type Rule struct {
	Subjects   []string `json:"subjects"`
	Targets    []string `json:"targets"`
	Principals []string `json:"principals"`
}

// LoadPolicy reads and validates a policy file.
func LoadPolicy(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read SSH policy: %w", err)
	}
	var p Policy
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("parse SSH policy %s: %w", path, err)
	}
	if len(p.Rules) == 0 {
		return nil, fmt.Errorf("SSH policy %s has no rules", path)
	}
	for i, rule := range p.Rules {
		if len(rule.Subjects) == 0 || len(rule.Targets) == 0 || len(rule.Principals) == 0 {
			return nil, fmt.Errorf("SSH policy rule %d must set subjects, targets, and principals", i)
		}
	}
	return &p, nil
}

// Allows reports whether subject may receive a certificate for target and
// principal.
func (p *Policy) Allows(subject, target, principal string) bool {
	if p == nil {
		return false
	}
	for _, rule := range p.Rules {
		if matchAny(rule.Subjects, subject) &&
			matchAny(rule.Targets, target) &&
			matchAny(rule.Principals, principal) {
			return true
		}
	}
	return false
}

func matchAny(patterns []string, value string) bool {
	for _, pattern := range patterns {
		if pattern == "*" || pattern == value {
			return true
		}
		if ok, err := path.Match(pattern, value); err == nil && ok {
			return true
		}
	}
	return false
}
