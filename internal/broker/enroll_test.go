package broker

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/identity"
	"github.com/dinoallo/sagax/internal/testutil"
)

type enrollFixture struct {
	srv      *Server
	baseURL  string
	dir      string
	bundle   *testutil.Bundle
	token    identity.Token
	caPin    []byte
	shutdown func()
}

func startEnrollServer(t *testing.T, mutate func(*Config)) *enrollFixture {
	t.Helper()
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	token, err := identity.NewToken(nil)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := identity.NewToken(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "tokens.json")
	writeTokenFile(t, tokenFile, token)
	cfg := Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    50 * time.Millisecond,
		OfflineAfter:  150 * time.Millisecond,
		SweepInterval: 20 * time.Millisecond,
		Logger:        log.New(io.Discard, "", 0),
		Enroll: EnrollmentConfig{
			Enabled:   true,
			CAKeyFile: filepath.Join(dir, "ca.key"),
			CertTTL:   time.Hour,
			TokenFile: tokenFile,
			StateFile: filepath.Join(dir, "enroll-state.json"),
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	return &enrollFixture{
		srv:     srv,
		baseURL: "https://" + ln.Addr().String(),
		dir:     dir,
		bundle:  bundle,
		token:   token,
		caPin:   pinned.CAPin,
		shutdown: func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			<-errCh
		},
	}
}

func writeTokenFile(t *testing.T, path string, token identity.Token) {
	t.Helper()
	tf := identity.TokenFile{Tokens: []identity.TokenRecord{{
		ID:        token.ID,
		Hash:      identity.HashSecret(token.Secret),
		Subject:   "alice",
		ExpiresAt: time.Now().Add(time.Hour),
		MaxUses:   1,
	}}}
	data, err := json.Marshal(tf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeCSR(t *testing.T, commonName string) (csrPEM, keyPEM []byte) {
	t.Helper()
	key, err := identity.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := identity.NewCSR(key, commonName)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err = identity.EncodePrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return csr, keyPEM
}

func enrollClient(t *testing.T, baseURL string, bundle *testutil.Bundle, certFile, keyFile string) *brokerclient.Client {
	t.Helper()
	c, err := brokerclient.New(brokerclient.Config{
		BaseURL:           baseURL,
		CAFile:            bundle.CAFile,
		CertFile:          certFile,
		KeyFile:           keyFile,
		AllowNoClientCert: certFile == "",
		Timeout:           2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEnrollUsesTokenSubjectInsteadOfCSR(t *testing.T) {
	f := startEnrollServer(t, nil)
	defer f.shutdown()

	// The CSR asks for a different common name; the token's subject must win.
	csr, _ := makeCSR(t, "mallory")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	resp, err := client.Enroll(context.Background(), brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if resp.Subject != "alice" {
		t.Fatalf("issued subject %q, want token subject alice", resp.Subject)
	}
	block, _ := pem.Decode([]byte(resp.CertificatePEM))
	if block == nil {
		t.Fatal("issued certificate is empty")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "alice" {
		t.Fatalf("issued CN %q, want token subject alice", cert.Subject.CommonName)
	}
}

func TestEnrollWithTokenAndRenew(t *testing.T) {
	f := startEnrollServer(t, nil)
	defer f.shutdown()
	ctx := context.Background()

	csr, keyPEM := makeCSR(t, "alice")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if resp.Subject != "alice" || resp.CAPEM == "" || resp.CertificatePEM == "" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if time.Until(resp.ExpiresAt) > time.Hour {
		t.Fatalf("unexpected expiry: %s", resp.ExpiresAt)
	}
	// The token is single-use.
	if _, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"}); err == nil {
		t.Fatal("expected the token to be exhausted")
	} else if !strings.Contains(err.Error(), "already been used") {
		t.Fatalf("unexpected exhaustion error: %v", err)
	}

	// Use the issued certificate for a normal mTLS request.
	certFile := filepath.Join(f.dir, "issued.crt")
	keyFile := filepath.Join(f.dir, "issued.key")
	if err := os.WriteFile(certFile, []byte(resp.CertificatePEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	issued := enrollClient(t, f.baseURL, f.bundle, certFile, keyFile)
	if _, err := issued.List(ctx); err != nil {
		t.Fatalf("list with issued certificate: %v", err)
	}

	// Renewal with the issued certificate. The certificate is fresh, so the
	// broker must refuse to extend it outside the renewal window.
	renewCSR, _ := makeCSR(t, "alice")
	if _, err := issued.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: renewCSR, Method: "mtls"}); err == nil {
		t.Fatal("expected renewal outside the window to be rejected")
	}
}

func TestEnrollRenewsWithExpiredCertificate(t *testing.T) {
	f := startEnrollServer(t, func(cfg *Config) {
		cfg.Enroll.CertTTL = 2 * time.Second
		cfg.Enroll.RenewalGrace = time.Hour
	})
	defer f.shutdown()
	ctx := context.Background()

	csr, keyPEM := makeCSR(t, "alice")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	certFile := filepath.Join(f.dir, "issued.crt")
	keyFile := filepath.Join(f.dir, "issued.key")
	if err := os.WriteFile(certFile, []byte(resp.CertificatePEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	issued := enrollClient(t, f.baseURL, f.bundle, certFile, keyFile)
	if _, err := issued.List(ctx); err != nil {
		t.Fatalf("list with issued certificate: %v", err)
	}
	time.Sleep(3 * time.Second)

	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	renewCSR, err := identity.NewCSR(key, "alice")
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM:                renewCSR,
		Method:                "expired-cert",
		RenewalCertificatePEM: []byte(resp.CertificatePEM),
	})
	if err != nil {
		t.Fatalf("renew expired certificate: %v", err)
	}
	if !renewed.ExpiresAt.After(resp.ExpiresAt) {
		t.Fatalf("renewed certificate does not extend the expiry: before=%s after=%s", resp.ExpiresAt, renewed.ExpiresAt)
	}
	newCertFile := filepath.Join(f.dir, "renewed.crt")
	if err := os.WriteFile(newCertFile, []byte(renewed.CertificatePEM), 0o600); err != nil {
		t.Fatal(err)
	}
	renewedClient := enrollClient(t, f.baseURL, f.bundle, newCertFile, keyFile)
	if _, err := renewedClient.List(ctx); err != nil {
		t.Fatalf("list with renewed certificate: %v", err)
	}
}

func TestEnrollRejectsExpiredCertificateWithWrongKey(t *testing.T) {
	f := startEnrollServer(t, func(cfg *Config) {
		cfg.Enroll.CertTTL = 2 * time.Second
		cfg.Enroll.RenewalGrace = time.Hour
	})
	defer f.shutdown()
	ctx := context.Background()

	csr, _ := makeCSR(t, "alice")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	time.Sleep(3 * time.Second)

	otherCSR, _ := makeCSR(t, "alice")
	_, err = client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM:                otherCSR,
		Method:                "expired-cert",
		RenewalCertificatePEM: []byte(resp.CertificatePEM),
	})
	if err == nil {
		t.Fatal("expected renewal with a different key to be rejected")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("unexpected renewal error: %v", err)
	}
}

func TestEnrollRejectsExpiredCertificateBeyondGrace(t *testing.T) {
	f := startEnrollServer(t, func(cfg *Config) {
		cfg.Enroll.CertTTL = 2 * time.Second
		cfg.Enroll.RenewalGrace = time.Second
	})
	defer f.shutdown()
	ctx := context.Background()

	csr, keyPEM := makeCSR(t, "alice")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	time.Sleep(3 * time.Second)

	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	renewCSR, err := identity.NewCSR(key, "alice")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM:                renewCSR,
		Method:                "expired-cert",
		RenewalCertificatePEM: []byte(resp.CertificatePEM),
	})
	if err == nil {
		t.Fatal("expected renewal beyond the grace period to be rejected")
	}
	if !strings.Contains(err.Error(), "grace period") {
		t.Fatalf("unexpected renewal error: %v", err)
	}
}

func TestEnrollRejectsBadCredentials(t *testing.T) {
	f := startEnrollServer(t, nil)
	defer f.shutdown()
	ctx := context.Background()
	csr, _ := makeCSR(t, "mallory")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")

	if _, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Token: "sagax1.aaaa.bbbb", Method: "token"}); err == nil {
		t.Fatal("expected an unknown token to be rejected")
	}
	if _, err := client.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Method: "token"}); err == nil {
		t.Fatal("expected a missing token to be rejected")
	}
	// Other routes still require a client certificate.
	resp, err := client.RoundTrip(mustRequest(t, http.MethodGet, f.baseURL+api.PathClusters))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without a client certificate, got %d", resp.StatusCode)
	}
	// An agent certificate signed by the same CA cannot enroll.
	agent := enrollClient(t, f.baseURL, f.bundle, f.bundle.ClientCertFile, f.bundle.ClientKeyFile)
	if _, err := agent.Enroll(ctx, brokerclient.EnrollOptions{CSRPEM: csr, Method: "mtls"}); err == nil {
		t.Fatal("expected a non-enrollment client certificate to be rejected")
	}
}

func TestEnrollPinnedCAWithoutCAFile(t *testing.T) {
	f := startEnrollServer(t, nil)
	defer f.shutdown()
	csr, _ := makeCSR(t, "pinned")
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:           f.baseURL,
		CAPin:             f.caPin,
		AllowNoClientCert: true,
		Timeout:           2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Enroll(context.Background(), brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"}); err != nil {
		t.Fatalf("pinned enrollment: %v", err)
	}
	// A wrong pin must fail the handshake.
	bad, err := brokerclient.New(brokerclient.Config{
		BaseURL:           f.baseURL,
		CAPin:             []byte(strings.Repeat("x", 32)),
		AllowNoClientCert: true,
		Timeout:           2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Enroll(context.Background(), brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"}); err == nil {
		t.Fatal("expected a CA pin mismatch to fail")
	}
}

func TestEnrollWithKubernetesToken(t *testing.T) {
	// Fake TokenReview API that only accepts one token.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	review := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Spec struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Spec.Token != "sa-token" || len(req.Spec.Audiences) != 1 || req.Spec.Audiences[0] != "sagax-enroll" {
			_, _ = io.WriteString(w, `{"status":{"authenticated":false}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-enroller"},"audiences":["sagax-enroll"]}}`)
	})}
	go func() { _ = review.Serve(ln) }()
	defer func() { _ = review.Close() }()

	f := startEnrollServer(t, func(cfg *Config) {
		cfg.Enroll.TokenFile = ""
		cfg.Enroll.Kubernetes = &identity.KubernetesConfig{
			APIServer:      "http://" + ln.Addr().String(),
			ServiceAccount: "system:serviceaccount:sagax-system:sagax-enroller",
			Audience:       "sagax-enroll",
			Timeout:        time.Second,
			HTTPClient:     &http.Client{Timeout: time.Second},
		}
	})
	defer f.shutdown()

	csr, _ := makeCSR(t, "k8s-user")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	if _, err := client.Enroll(context.Background(), brokerclient.EnrollOptions{CSRPEM: csr, Token: "sa-token", Method: "kubernetes"}); err != nil {
		t.Fatalf("kubernetes enrollment: %v", err)
	}
	if _, err := client.Enroll(context.Background(), brokerclient.EnrollOptions{CSRPEM: csr, Token: "wrong", Method: "kubernetes"}); err == nil {
		t.Fatal("expected an invalid ServiceAccount token to be rejected")
	}
}

func mustRequest(t *testing.T, method, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestIssuerMarker(t *testing.T) {
	f := startEnrollServer(t, nil)
	defer f.shutdown()
	csr, _ := makeCSR(t, "alice")
	client := enrollClient(t, f.baseURL, f.bundle, "", "")
	resp, err := client.Enroll(context.Background(), brokerclient.EnrollOptions{CSRPEM: csr, Token: f.token.String(), Method: "token"})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(resp.CertificatePEM))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !identity.IsEnrolledCert(cert) {
		t.Fatal("issued certificate must carry the enrollment marker")
	}
	if cert.Subject.CommonName != "alice" || len(cert.Subject.OrganizationalUnit) != 1 {
		t.Fatalf("unexpected subject: %+v", cert.Subject)
	}
}
