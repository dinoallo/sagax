package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/broker"
	"github.com/dinoallo/sagax/internal/identity"
	"github.com/dinoallo/sagax/internal/testutil"
)

type loginBroker struct {
	baseURL string
	bundle  *testutil.Bundle
	token   identity.Token
}

func startLoginBroker(t *testing.T, certTTL time.Duration) *loginBroker {
	t.Helper()
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	// The token carries the CA fingerprint so the CLI needs no CA file.
	token, err := identity.NewToken(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	tf := identity.TokenFile{Tokens: []identity.TokenRecord{{
		ID:        token.ID,
		Hash:      identity.HashSecret(token.Secret),
		Subject:   "alice",
		ExpiresAt: time.Now().Add(time.Hour),
	}}}
	data, err := json.Marshal(tf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokens.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := broker.New(broker.Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Second,
		OfflineAfter:  2 * time.Second,
		SweepInterval: 100 * time.Millisecond,
		Logger:        log.New(io.Discard, "", 0),
		Enroll: broker.EnrollmentConfig{
			Enabled:      true,
			CAKeyFile:    filepath.Join(dir, "ca.key"),
			CertTTL:      certTTL,
			RenewalGrace: time.Hour,
			TokenFile:    filepath.Join(dir, "tokens.json"),
			StateFile:    filepath.Join(dir, "enroll-state.json"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	})
	return &loginBroker{baseURL: "https://" + ln.Addr().String(), bundle: bundle, token: token}
}

func TestLoginStoresIdentityAndLogout(t *testing.T) {
	b := startLoginBroker(t, time.Hour)
	t.Setenv("SAGAX_ENROLL_TOKEN", b.token.String())
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	idDir := filepath.Join(t.TempDir(), "identity")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--config", cfgPath, "--identity-dir", idDir, "login", b.baseURL}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("login exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "logged in to") {
		t.Fatalf("unexpected login output: %q", stdout.String())
	}
	for _, name := range []string{"ca.crt", "client.crt", "client.key"} {
		path := filepath.Join(idDir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("identity file %s missing: %v", name, err)
		}
		if name == "client.key" && info.Mode().Perm() != 0o600 {
			t.Fatalf("client.key mode = %o, want 600", info.Mode().Perm())
		}
	}
	var fc fileConfig
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fc); err != nil {
		t.Fatal(err)
	}
	if fc.BrokerURL != b.baseURL || fc.IdentityDir != idDir || fc.CertFile != filepath.Join(idDir, "client.crt") {
		t.Fatalf("unexpected config: %+v", fc)
	}

	// The stored identity works for a normal command with no flags beyond
	// the config file.
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "ls", "--json"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("ls exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("expected an empty cluster list, got %q", stdout.String())
	}

	// A second login without a token reuses the identity.
	t.Setenv("SAGAX_ENROLL_TOKEN", "")
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "login"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("re-login exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "already logged in") {
		t.Fatalf("unexpected re-login output: %q", stdout.String())
	}

	// Logout removes the identity and leaves the broker unreachable.
	stdout.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "logout"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("logout exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(idDir, "client.key")); !os.IsNotExist(err) {
		t.Fatalf("client.key still present after logout: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "ls"}, &stdout, &stderr)
	if code != ExitNotAuthenticated {
		t.Fatalf("expected exit 4 after logout, got %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "SAGAX_ENROLL_TOKEN") {
		t.Fatalf("expected an actionable hint, got: %s", stderr.String())
	}

	// Re-login with the same config, whose ca_file now points at a file the
	// logout removed. The token's embedded CA pin must take over.
	t.Setenv("SAGAX_ENROLL_TOKEN", b.token.String())
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "login"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("re-login after logout exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(idDir, "client.crt")); err != nil {
		t.Fatalf("identity not restored: %v", err)
	}
}

func TestLoginRequiresTokenWithoutIdentity(t *testing.T) {
	b := startLoginBroker(t, time.Hour)
	t.Setenv("SAGAX_ENROLL_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--config", filepath.Join(t.TempDir(), "config.json"), "--identity-dir", filepath.Join(t.TempDir(), "id"), "login", b.baseURL}, &stdout, &stderr)
	if code != ExitNotAuthenticated {
		t.Fatalf("expected exit 4, got %d: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "token:") {
		t.Fatal("must not print a prompt or token when stdin is not a terminal")
	}
}

func TestLoginRenewsCertificate(t *testing.T) {
	b := startLoginBroker(t, 8*time.Second)
	t.Setenv("SAGAX_ENROLL_TOKEN", b.token.String())
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	idDir := filepath.Join(t.TempDir(), "identity")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--config", cfgPath, "--identity-dir", idDir, "login", b.baseURL}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("login exit %d: %s", code, stderr.String())
	}
	certPath := filepath.Join(idDir, "client.crt")
	before := readNotAfter(t, certPath)
	// Wait until the certificate enters the last third of its lifetime,
	// while leaving enough validity for the request itself.
	time.Sleep(6 * time.Second)
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "ls"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("ls exit %d: %s", code, stderr.String())
	}
	after := readNotAfter(t, certPath)
	if !after.After(before) {
		t.Fatalf("certificate was not renewed: before=%s after=%s", before, after)
	}
	if !strings.Contains(stderr.String(), "renewed client certificate") {
		t.Fatalf("expected a renewal notice, got: %s", stderr.String())
	}
}

func TestLoginRenewsWithExpiredCertificate(t *testing.T) {
	b := startLoginBroker(t, 2*time.Second)
	t.Setenv("SAGAX_ENROLL_TOKEN", b.token.String())
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	idDir := filepath.Join(t.TempDir(), "identity")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--config", cfgPath, "--identity-dir", idDir, "login", b.baseURL}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("login exit %d: %s", code, stderr.String())
	}
	certPath := filepath.Join(idDir, "client.crt")
	before := readNotAfter(t, certPath)

	// Let the certificate expire. The next command must renew it without a
	// token: the CLI sends the expired certificate in the request body and
	// proves possession of the private key with the CSR.
	time.Sleep(3 * time.Second)
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"--config", cfgPath, "ls", "--json"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("ls after expiry exit %d: %s", code, stderr.String())
	}
	after := readNotAfter(t, certPath)
	if !after.After(before) {
		t.Fatalf("expired certificate was not renewed: before=%s after=%s", before, after)
	}
	if !strings.Contains(stderr.String(), "renewed client certificate") {
		t.Fatalf("expected a renewal notice, got: %s", stderr.String())
	}
}

func TestTokenNewWritesRecord(t *testing.T) {
	b := startLoginBroker(t, time.Hour)
	out := filepath.Join(t.TempDir(), "tokens.json")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"token", "new", "--ttl", "2h", "--subject", "bob", "--ca", b.bundle.CAFile, "--out", out}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("token new exit %d: %s", code, stderr.String())
	}
	var tokenLine, hashLine string
	for _, line := range strings.Split(stdout.String(), "\n") {
		switch {
		case strings.HasPrefix(line, "token:"):
			tokenLine = strings.TrimSpace(strings.TrimPrefix(line, "token:"))
		case strings.HasPrefix(line, "hash:"):
			hashLine = strings.TrimSpace(strings.TrimPrefix(line, "hash:"))
		}
	}
	parsed, err := identity.ParseToken(tokenLine)
	if err != nil {
		t.Fatalf("printed token does not parse: %v", err)
	}
	if identity.HashSecret(parsed.Secret) != hashLine {
		t.Fatal("printed hash does not match the token secret")
	}
	if len(parsed.CAPin) == 0 {
		t.Fatal("expected a CA pin in the token")
	}
	caPEM, err := os.ReadFile(b.bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(caPEM)
	sum := sha256.Sum256(block.Bytes)
	if string(sum[:]) != string(parsed.CAPin) {
		t.Fatal("CA pin does not match the CA certificate")
	}
	tf, err := identity.ReadTokenFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(tf.Tokens) != 1 || tf.Tokens[0].ID != parsed.ID || tf.Tokens[0].Hash != hashLine {
		t.Fatalf("unexpected token file: %+v", tf.Tokens)
	}
	if tf.Tokens[0].MaxUses != 1 || tf.Tokens[0].Subject != "bob" {
		t.Fatalf("unexpected token record: %+v", tf.Tokens[0])
	}
}

func readNotAfter(t *testing.T, path string) time.Time {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatalf("no PEM block in %s", path)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert.NotAfter
}

func TestFilteredEnvDropsEnrollToken(t *testing.T) {
	t.Setenv("SAGAX_ENROLL_TOKEN", "sagax1.secret.secret")
	t.Setenv("KUBECONFIG", "/tmp/dirty-kubeconfig")
	t.Setenv("SAGAX_CLUSTER", "dirty-cluster")
	t.Setenv("HELM_KUBECONTEXT", "dirty-context")
	t.Setenv("HELM_KUBEAPISERVER", "https://dirty.example.com")
	t.Setenv("HELM_KUBETOKEN", "dirty-token")
	t.Setenv("HELM_CACHE_HOME", "/tmp/helm-cache")
	t.Setenv("SAGAX_BROKER_URL", "https://broker.example.com")

	env := filteredEnv()
	for _, kv := range env {
		for _, blocked := range []string{"SAGAX_ENROLL_TOKEN=", "KUBECONFIG=", "SAGAX_CLUSTER=", "HELM_KUBE"} {
			if strings.HasPrefix(kv, blocked) {
				t.Fatalf("filtered variable leaked into child environment: %q", kv)
			}
		}
	}
	wantKeep := map[string]bool{
		"SAGAX_BROKER_URL=https://broker.example.com": false,
		"HELM_CACHE_HOME=/tmp/helm-cache":             false,
	}
	for _, kv := range env {
		if _, ok := wantKeep[kv]; ok {
			wantKeep[kv] = true
		}
	}
	for kv, found := range wantKeep {
		if !found {
			t.Fatalf("benign environment variable %q was dropped", kv)
		}
	}
}

func TestTokenNewAgentRole(t *testing.T) {
	out := filepath.Join(t.TempDir(), "tokens.json")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"token", "new",
		"--role", "agent",
		"--subject", "pve/*",
		"--max-uses", "10",
		"--out", out,
	}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("token new --role agent exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "role:     agent") {
		t.Fatalf("expected agent role in stdout, got:\n%s", stdout.String())
	}
	tf, err := identity.ReadTokenFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(tf.Tokens) != 1 || tf.Tokens[0].Role != identity.RoleAgent || tf.Tokens[0].Subject != "pve/*" || tf.Tokens[0].MaxUses != 10 {
		t.Fatalf("unexpected agent token record: %+v", tf.Tokens)
	}

	// Reject invalid role.
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"token", "new", "--role", "superuser"}, &stdout, &stderr); code == ExitSuccess {
		t.Fatal("expected invalid role to fail")
	}
}
