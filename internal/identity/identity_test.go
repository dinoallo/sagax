package identity

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCA(t *testing.T) (certPEM, keyPEM []byte, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Sagax Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		cert
}

func TestTokenRoundTrip(t *testing.T) {
	caPEM, _, _ := testCA(t)
	tok, err := NewToken(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if len(tok.ID) != 16 || len(tok.Secret) < 40 || len(tok.CAPin) != 32 {
		t.Fatalf("unexpected token shape: %+v", tok)
	}
	parsed, err := ParseToken(tok.String())
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ID != tok.ID || parsed.Secret != tok.Secret || string(parsed.CAPin) != string(tok.CAPin) {
		t.Fatalf("round trip mismatch: %+v vs %+v", parsed, tok)
	}
	plain, err := NewToken(nil)
	if err != nil {
		t.Fatal(err)
	}
	if plain.CAPin != nil {
		t.Fatal("expected no pin without a CA")
	}
	parsedPlain, err := ParseToken(plain.String())
	if err != nil || parsedPlain.CAPin != nil {
		t.Fatalf("plain token parse: %+v %v", parsedPlain, err)
	}
}

func TestParseTokenRejectsGarbage(t *testing.T) {
	for _, raw := range []string{"", "nope", "sagax1.x", "sagax1.a.b.c", "sagax2.a.b", "sagax1..b"} {
		if _, err := ParseToken(raw); err == nil {
			t.Errorf("ParseToken(%q) should fail", raw)
		}
	}
}

func TestTokenStoreAuthenticate(t *testing.T) {
	dir := t.TempDir()
	token, err := NewToken(nil)
	if err != nil {
		t.Fatal(err)
	}
	tf := TokenFile{Tokens: []TokenRecord{{
		ID:        token.ID,
		Hash:      HashSecret(token.Secret),
		Subject:   "alice",
		ExpiresAt: time.Now().Add(time.Hour),
		MaxUses:   1,
	}}}
	data, _ := json.Marshal(tf)
	path := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewTokenStore(path, "", log.New(io.Discard, "", 0))
	if got := store.Count(); got != 1 {
		t.Fatalf("Count = %d, want 1", got)
	}
	ident, err := store.Authenticate(token.String(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if ident.Subject != "alice" || ident.Method != MethodToken {
		t.Fatalf("unexpected identity: %+v", ident)
	}
	if _, err := store.Authenticate(token.String(), time.Now()); err != ErrTokenExhausted {
		t.Fatalf("second use: got %v, want ErrTokenExhausted", err)
	}
	if _, err := store.Authenticate("sagax1.dead.beef", time.Now()); err != ErrTokenInvalid {
		t.Fatalf("unknown id: got %v", err)
	}
}

func TestTokenStoreExpiredAndReload(t *testing.T) {
	dir := t.TempDir()
	token, _ := NewToken(nil)
	path := filepath.Join(dir, "tokens.json")
	write := func(exp time.Time) {
		tf := TokenFile{Tokens: []TokenRecord{{
			ID: token.ID, Hash: HashSecret(token.Secret), Subject: "bob", ExpiresAt: exp,
		}}}
		data, _ := json.Marshal(tf)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		// Ensure the mtime changes even on coarse filesystems.
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(path, future, future)
	}
	write(time.Now().Add(-time.Minute))
	store := NewTokenStore(path, "", log.New(io.Discard, "", 0))
	if _, err := store.Authenticate(token.String(), time.Now()); err != ErrTokenExpired {
		t.Fatalf("expired: got %v", err)
	}
	write(time.Now().Add(time.Hour))
	ident, err := store.Authenticate(token.String(), time.Now())
	if err != nil {
		t.Fatalf("after reload: %v", err)
	}
	if ident.Subject != "bob" {
		t.Fatalf("reloaded subject = %q", ident.Subject)
	}
}

func TestTokenStorePersistsUses(t *testing.T) {
	dir := t.TempDir()
	token, _ := NewToken(nil)
	path := filepath.Join(dir, "tokens.json")
	tf := TokenFile{Tokens: []TokenRecord{{
		ID: token.ID, Hash: HashSecret(token.Secret), ExpiresAt: time.Now().Add(time.Hour), MaxUses: 1,
	}}}
	data, _ := json.Marshal(tf)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state", "enroll.json")
	store := NewTokenStore(path, state, log.New(io.Discard, "", 0))
	if _, err := store.Authenticate(token.String(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("state file not written: %v", err)
	}
	restarted := NewTokenStore(path, state, log.New(io.Discard, "", 0))
	if _, err := restarted.Authenticate(token.String(), time.Now()); err != ErrTokenExhausted {
		t.Fatalf("after restart: got %v, want ErrTokenExhausted", err)
	}
}

func TestIssuerSignsClientCertificate(t *testing.T) {
	caPEM, caKeyPEM, caCert := testCA(t)
	issuer, err := NewIssuer(caPEM, caKeyPEM, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	csrPEM, err := NewCSR(key, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	csr, err := ParseCSR(csrPEM)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, expires, err := issuer.Issue(csr, "alice", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("issued PEM is empty")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "alice" || cert.IsCA {
		t.Fatalf("unexpected subject/CA flag: %+v", cert.Subject)
	}
	if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Fatalf("unexpected EKU: %+v", cert.ExtKeyUsage)
	}
	if !IsEnrolledCert(cert) {
		t.Fatal("issued certificate must be recognized as enrolled")
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:     func() *x509.CertPool { p := x509.NewCertPool(); p.AddCert(caCert); return p }(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Fatalf("issued certificate does not verify: %v", err)
	}
	if time.Until(expires) > time.Hour || time.Until(expires) < 50*time.Minute {
		t.Fatalf("unexpected expiry: %s", expires)
	}
	// The chain in the PEM must include the CA.
	if got := strings.Count(string(certPEM), "BEGIN CERTIFICATE"); got != 2 {
		t.Fatalf("expected leaf + CA in PEM, got %d certificates", got)
	}
	// Wrong CA key must be rejected.
	_, otherKey, _ := testCA(t)
	if _, err := NewIssuer(caPEM, otherKey, time.Hour); err == nil {
		t.Fatal("expected mismatched CA key error")
	}
}

func TestParseCSRValidation(t *testing.T) {
	key, _ := GenerateKey()
	if _, err := ParseCSR([]byte("not a csr")); err == nil {
		t.Fatal("expected error for non-PEM input")
	}
	badSig, _ := NewCSR(key, "bob")
	block, _ := pem.Decode(badSig)
	block.Bytes[len(block.Bytes)-1] ^= 0xff
	if _, err := ParseCSR(pem.EncodeToMemory(block)); err == nil {
		t.Fatal("expected signature error")
	}
	// Ed25519 is accepted.
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edCSR, err := NewCSR(edKey, "carol")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCSR(edCSR); err != nil {
		t.Fatalf("Ed25519 CSR rejected: %v", err)
	}
}

func TestSanitizeCommonName(t *testing.T) {
	cases := map[string]string{
		"  alice ":               "alice",
		`a"b\c`:                  "abc",
		"a\nb":                   "ab",
		strings.Repeat("x", 100): strings.Repeat("x", 64),
		"":                       "",
	}
	for in, want := range cases {
		if got := sanitizeCommonName(in); got != want {
			t.Errorf("sanitizeCommonName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKubernetesAuthenticator(t *testing.T) {
	var lastBody tokenReviewRequest
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tokenReviewPath {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&lastBody); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-enroller","uid":"u1","groups":["g1"]},"audiences":["sagax-enroll"]}}`)
	})
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: handler}}
	srv.Start()
	defer srv.Close()

	auth, err := NewKubernetesAuthenticator(KubernetesConfig{
		APIServer:      srv.URL,
		ServiceAccount: "system:serviceaccount:sagax-system:sagax-enroller",
		Audience:       "sagax-enroll",
		Timeout:        time.Second,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ident, err := auth.Authenticate(context.Background(), "eyJfake")
	if err != nil {
		t.Fatal(err)
	}
	if ident.Subject != "system:serviceaccount:sagax-system:sagax-enroller" || ident.Method != MethodKubernetes {
		t.Fatalf("unexpected identity: %+v", ident)
	}
	if lastBody.Spec.Token != "eyJfake" || len(lastBody.Spec.Audiences) != 1 {
		t.Fatalf("unexpected request: %+v", lastBody.Spec)
	}

	// Wrong service account.
	auth.cfg.ServiceAccount = "system:serviceaccount:other:other"
	if _, err := auth.Authenticate(context.Background(), "eyJfake"); err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("expected SA mismatch error, got %v", err)
	}
	// Wrong audience.
	auth.cfg.ServiceAccount = "system:serviceaccount:sagax-system:sagax-enroller"
	auth.cfg.Audience = "other"
	if _, err := auth.Authenticate(context.Background(), "eyJfake"); err == nil || !strings.Contains(err.Error(), "audience") {
		t.Fatalf("expected audience error, got %v", err)
	}
}

func TestNormalizeRoleAndAgentIssuer(t *testing.T) {
	if role, err := NormalizeRole(""); err != nil || role != RoleClient {
		t.Fatalf("empty role -> (%q, %v), want (%q, nil)", role, err, RoleClient)
	}
	if role, err := NormalizeRole("agent"); err != nil || role != RoleAgent {
		t.Fatalf("agent role -> (%q, %v), want (%q, nil)", role, err, RoleAgent)
	}
	if _, err := NormalizeRole("admin"); err == nil {
		t.Fatal("expected unknown role to fail")
	}

	caCert, caKey, _ := testCA(t)
	issuer, err := NewIssuer(caCert, caKey, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	csrPEM, err := NewCSR(key, "pve/vm-101")
	if err != nil {
		t.Fatal(err)
	}
	csr, err := ParseCSR(csrPEM)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := issuer.IssueWithRole(csr, "pve/vm-101", RoleAgent, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !IsEnrolledCert(cert) {
		t.Fatal("agent enrolled cert must satisfy IsEnrolledCert")
	}
	if !IsAgentCert(cert) {
		t.Fatal("agent enrolled cert must satisfy IsAgentCert")
	}
	if cert.Subject.CommonName != "pve/vm-101" {
		t.Fatalf("CN = %q, want pve/vm-101", cert.Subject.CommonName)
	}
}

func TestKubernetesAuthenticatorAgentRole(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Spec struct {
				Token string `json:"token"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch body.Spec.Token {
		case "client-jwt":
			_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-enroller"},"audiences":["sagax-enroll"]}}`)
		case "agent-jwt":
			_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-agent-enroller"},"audiences":["sagax-enroll"]}}`)
		default:
			_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:other:intruder"},"audiences":["sagax-enroll"]}}`)
		}
	})
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: handler}}
	srv.Start()
	defer srv.Close()

	// Reject identical client and agent SAs.
	if _, err := NewKubernetesAuthenticator(KubernetesConfig{
		APIServer:           srv.URL,
		ServiceAccount:      "system:serviceaccount:sagax-system:same",
		AgentServiceAccount: "system:serviceaccount:sagax-system:same",
		HTTPClient:          srv.Client(),
	}); err == nil {
		t.Fatal("expected identical client and agent SAs to be rejected")
	}

	auth, err := NewKubernetesAuthenticator(KubernetesConfig{
		APIServer:           srv.URL,
		ServiceAccount:      "system:serviceaccount:sagax-system:sagax-enroller",
		AgentServiceAccount: "system:serviceaccount:sagax-system:sagax-agent-enroller",
		AgentSubjectPattern: "pve/*",
		Audience:            "sagax-enroll",
		HTTPClient:          srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	clientIdent, err := auth.Authenticate(context.Background(), "client-jwt")
	if err != nil {
		t.Fatalf("client token: %v", err)
	}
	if clientIdent.Role != RoleClient || clientIdent.Subject != "system:serviceaccount:sagax-system:sagax-enroller" {
		t.Fatalf("unexpected client identity: %+v", clientIdent)
	}

	agentIdent, err := auth.Authenticate(context.Background(), "agent-jwt")
	if err != nil {
		t.Fatalf("agent token: %v", err)
	}
	if agentIdent.Role != RoleAgent || agentIdent.Subject != "pve/*" {
		t.Fatalf("unexpected agent identity: %+v", agentIdent)
	}

	if _, err := auth.Authenticate(context.Background(), "other-jwt"); err == nil {
		t.Fatal("expected unknown SA to be rejected")
	}
}
