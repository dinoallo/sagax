package sshca

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func testCA(t *testing.T) *CA {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "test ca")
	if err != nil {
		t.Fatal(err)
	}
	ca, err := New(pemBytes(block), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func pemBytes(block *pem.Block) []byte {
	return pem.EncodeToMemory(block)
}

func TestSignIssuesUserCertificate(t *testing.T) {
	ca := testCA(t)
	privatePEM, publicLine, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(privatePEM), "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatalf("unexpected private key PEM: %s", privatePEM)
	}
	pub, err := ParsePublicKey(publicLine)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	cert, err := ca.Sign(pub, "alice", []string{"root"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if cert.CertType != ssh.UserCert {
		t.Fatalf("cert type %d, want user cert", cert.CertType)
	}
	if len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != "root" {
		t.Fatalf("unexpected principals: %v", cert.ValidPrincipals)
	}
	if cert.ValidAfter != uint64(now.Add(-5*time.Minute).Unix()) {
		t.Fatalf("unexpected valid after: %d", cert.ValidAfter)
	}
	if cert.ValidBefore != uint64(now.Add(time.Hour).Unix()) {
		t.Fatalf("unexpected valid before: %d", cert.ValidBefore)
	}
	if _, ok := cert.Permissions.Extensions["permit-pty"]; !ok {
		t.Fatalf("permit-pty extension missing")
	}
	if _, ok := cert.Permissions.Extensions["permit-port-forwarding"]; ok {
		t.Fatalf("port forwarding must not be granted")
	}
	line := CertificateLine(cert)
	if !strings.HasPrefix(line, "ssh-ed25519-cert-v01@openssh.com ") {
		t.Fatalf("unexpected certificate line: %q", line)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatalf("re-parse certificate: %v", err)
	}
	parsedCert, ok := parsed.(*ssh.Certificate)
	if !ok {
		t.Fatalf("parsed key is %T, want *ssh.Certificate", parsed)
	}
	if parsedCert.KeyId != "alice" {
		t.Fatalf("key id %q, want alice", parsedCert.KeyId)
	}
}

func TestSignRejectsBadInput(t *testing.T) {
	ca := testCA(t)
	_, publicLine, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(publicLine)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := ca.Sign(nil, "alice", []string{"root"}, now); err == nil {
		t.Fatal("nil public key should fail")
	}
	if _, err := ca.Sign(pub, "", []string{"root"}, now); err == nil {
		t.Fatal("empty key id should fail")
	}
	if _, err := ca.Sign(pub, "alice", nil, now); err == nil {
		t.Fatal("empty principals should fail")
	}
}

func TestParsePublicKeyRejectsNonEd25519AndOptions(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPub, err := ssh.NewPublicKey(rsaKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePublicKey(PublicKeyLine(rsaPub)); err == nil {
		t.Fatal("RSA key should be rejected")
	}
	_, publicLine, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePublicKey("no-agent-forwarding " + publicLine); err == nil {
		t.Fatal("options should be rejected")
	}
	if _, err := ParsePublicKey(publicLine + "\n" + publicLine); err == nil {
		t.Fatal("multiple keys should be rejected")
	}
}

func TestParseHostKeyAcceptsAndNormalizes(t *testing.T) {
	_, publicLine, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub, normalized, err := ParseHostKey("  " + publicLine + "  \n")
	if err != nil {
		t.Fatal(err)
	}
	if pub.Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("unexpected host key type %s", pub.Type())
	}
	if normalized != publicLine {
		t.Fatalf("normalized %q, want %q", normalized, publicLine)
	}
	if _, _, err := ParseHostKey("no-agent-forwarding " + publicLine); err == nil {
		t.Fatal("options should be rejected")
	}
}

func TestPolicyAllowsExplicitMatches(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, []byte(`{
	  "rules": [
	    {"subjects": ["alice"], "targets": ["prod-*"], "principals": ["root"]},
	    {"subjects": ["bob"], "targets": ["*"], "principals": ["ubuntu", "root"]}
	  ]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Allows("alice", "prod-node-1", "root") {
		t.Fatal("alice should be allowed on prod-*")
	}
	if p.Allows("alice", "dev-node-1", "root") {
		t.Fatal("alice should be denied outside prod-*")
	}
	if p.Allows("alice", "prod-node-1", "ubuntu") {
		t.Fatal("alice should be denied ubuntu")
	}
	if !p.Allows("bob", "anything", "ubuntu") {
		t.Fatal("bob should be allowed")
	}
	if p.Allows("eve", "anything", "root") {
		t.Fatal("eve should be denied")
	}
	if (*Policy)(nil).Allows("alice", "prod-node-1", "root") {
		t.Fatal("nil policy must deny")
	}
}

func TestLoadPolicyRejectsInvalid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, []byte(`{"rules": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(path); err == nil {
		t.Fatal("empty policy should fail")
	}
	if err := os.WriteFile(path, []byte(`{"rules": [{"subjects": ["a"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(path); err == nil {
		t.Fatal("incomplete rule should fail")
	}
	if err := os.WriteFile(path, []byte(`{"rules": [{"subjects": ["a"], "targets": ["*"], "principals": ["*"]}], "extra": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(path); err == nil {
		t.Fatal("unknown fields should fail")
	}
}
