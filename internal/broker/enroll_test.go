package broker

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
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
	"github.com/dinoallo/sagax/internal/sshca"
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

func TestEnrollAgentTokenRenewalAndLeastPrivilege(t *testing.T) {
	var agentToken identity.Token
	var userToken identity.Token
	var sshUserCAPub string
	f := startEnrollServer(t, func(cfg *Config) {
		dir := filepath.Dir(cfg.Enroll.TokenFile)
		caPEM, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			t.Fatal(err)
		}
		agentToken, err = identity.NewToken(caPEM)
		if err != nil {
			t.Fatal(err)
		}
		userToken, err = identity.NewToken(caPEM)
		if err != nil {
			t.Fatal(err)
		}
		tf := identity.TokenFile{Tokens: []identity.TokenRecord{
			{
				ID:        agentToken.ID,
				Hash:      identity.HashSecret(agentToken.Secret),
				Subject:   "pve/*",
				Role:      identity.RoleAgent,
				ExpiresAt: time.Now().Add(time.Hour),
				MaxUses:   3,
			},
			{
				ID:        userToken.ID,
				Hash:      identity.HashSecret(userToken.Secret),
				Subject:   "alice",
				Role:      identity.RoleClient,
				ExpiresAt: time.Now().Add(time.Hour),
				MaxUses:   1,
			},
		}}
		data, err := json.Marshal(tf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Enroll.TokenFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
		sshCAKey, pub, err := sshca.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		sshUserCAPub = pub
		sshCAFile := filepath.Join(dir, "ssh_user_ca")
		if err := os.WriteFile(sshCAFile, sshCAKey, 0o600); err != nil {
			t.Fatal(err)
		}
		policyFile := filepath.Join(dir, "ssh-policy.json")
		if err := os.WriteFile(policyFile, []byte(`{"rules":[{"subjects":["alice"],"targets":["pve/*"],"principals":["root"]}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.Enroll.CertTTL = 2 * time.Second
		cfg.Enroll.RenewalGrace = time.Hour
		cfg.SSH = SSHConfig{
			Enabled:       true,
			UserCAKeyFile: sshCAFile,
			CertTTL:       time.Hour,
			PolicyFile:    policyFile,
		}
	})
	defer f.shutdown()
	ctx := context.Background()

	// Seed a K8s cluster so we can verify an agent cert cannot read its kubeconfig.
	staticClient, err := brokerclient.New(brokerclient.Config{
		BaseURL:  f.baseURL,
		CAFile:   f.bundle.CAFile,
		CertFile: f.bundle.ClientCertFile,
		KeyFile:  f.bundle.ClientKeyFile,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := staticClient.Heartbeat(ctx, testReq("k8s-a", "uid-k8s-a", "apiVersion: v1\nkind: Config\n")); err != nil {
		t.Fatal(err)
	}

	// Wrong subject outside the agent token's glob pattern must be rejected.
	badCSR, _ := makeCSR(t, "other/vm-1")
	pinnedClient, err := brokerclient.New(brokerclient.Config{
		BaseURL:           f.baseURL,
		CAPin:             agentToken.CAPin,
		AllowNoClientCert: true,
		Timeout:           2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pinnedClient.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: badCSR, Token: agentToken.String(), Method: "token",
	}); err == nil {
		t.Fatal("expected agent enrollment outside glob pattern to be rejected")
	}

	// Matching subject enrolls an agent cert and returns the SSH user CA public key.
	csr, keyPEM := makeCSR(t, "pve/vm-101")
	resp, err := pinnedClient.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: csr, Token: agentToken.String(), Method: "token",
	})
	if err != nil {
		t.Fatalf("enroll agent: %v", err)
	}
	if resp.Role != identity.RoleAgent || resp.Subject != "pve/vm-101" {
		t.Fatalf("unexpected enroll response: role=%q subject=%q", resp.Role, resp.Subject)
	}
	if resp.SSHUserCAPublicKey != sshUserCAPub {
		t.Fatalf("ssh_user_ca_public_key = %q, want %q", resp.SSHUserCAPublicKey, sshUserCAPub)
	}
	block, _ := pem.Decode([]byte(resp.CertificatePEM))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !identity.IsEnrolledCert(cert) || !identity.IsAgentCert(cert) {
		t.Fatalf("enrolled agent cert missing required OUs: %+v", cert.Subject.OrganizationalUnit)
	}

	certFile := filepath.Join(f.dir, "enrolled-agent.crt")
	keyFile := filepath.Join(f.dir, "enrolled-agent.key")
	caFile := filepath.Join(f.dir, "enrolled-ca.crt")
	if err := os.WriteFile(certFile, []byte(resp.CertificatePEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, []byte(resp.CAPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	agentClient, err := brokerclient.New(brokerclient.Config{
		BaseURL:  f.baseURL,
		CAFile:   caFile,
		CertFile: certFile,
		KeyFile:  keyFile,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enrolled agent can report a standalone SSH host without creating a cluster.
	_, hostKey, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := agentClient.Heartbeat(ctx, api.HeartbeatRequest{
		Capabilities: []string{api.CapabilitySSH},
		SSHTargets: []api.SSHTarget{{
			Name:    "pve/vm-101",
			Host:    "192.0.2.101",
			Users:   []string{"root"},
			HostKey: hostKey,
		}},
	}); err != nil {
		t.Fatalf("standalone heartbeat with enrolled agent cert: %v", err)
	}

	// Enrolled agent cannot download cluster-admin credentials.
	_, err = agentClient.Credentials(ctx, "k8s-a")
	var ae *brokerclient.APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent reading cluster credentials, got %v", err)
	}

	// Enrolled agent cannot sign SSH user certificates.
	_, userPub, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, err = agentClient.SignSSH(ctx, api.SSHSignRequest{Target: "pve/vm-101", PublicKey: userPub})
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent signing SSH cert, got %v", err)
	}

	// Wait until the agent certificate expires, then verify expired-cert renewal preserves OU=agent.
	time.Sleep(3 * time.Second)
	renewResp, err := enrollClient(t, f.baseURL, f.bundle, "", "").Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM:                csr,
		Method:                "expired-cert",
		RenewalCertificatePEM: []byte(resp.CertificatePEM),
	})
	if err != nil {
		t.Fatalf("expired agent renewal: %v", err)
	}
	if renewResp.Role != identity.RoleAgent {
		t.Fatalf("renewed role = %q, want %q", renewResp.Role, identity.RoleAgent)
	}
	rBlock, _ := pem.Decode([]byte(renewResp.CertificatePEM))
	rCert, err := x509.ParseCertificate(rBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !identity.IsEnrolledCert(rCert) || !identity.IsAgentCert(rCert) {
		t.Fatalf("renewed agent cert lost required OUs: %+v", rCert.Subject.OrganizationalUnit)
	}
}

func TestEnrollWithKubernetesAgentToken(t *testing.T) {
	k8s := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Spec struct {
				Token string `json:"token"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Spec.Token {
		case "agent-sa-jwt":
			_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-agent-enroller"},"audiences":["sagax-enroll"]}}`)
		case "user-sa-jwt":
			_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-enroller"},"audiences":["sagax-enroll"]}}`)
		default:
			_, _ = io.WriteString(w, `{"status":{"authenticated":false}}`)
		}
	})
	k8sLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	k8sSrv := &http.Server{Handler: k8s}
	go func() { _ = k8sSrv.Serve(k8sLn) }()
	defer func() { _ = k8sSrv.Close() }()

	f := startEnrollServer(t, func(cfg *Config) {
		cfg.Enroll.TokenFile = ""
		cfg.Enroll.Kubernetes = &identity.KubernetesConfig{
			APIServer:           "http://" + k8sLn.Addr().String(),
			ServiceAccount:      "system:serviceaccount:sagax-system:sagax-enroller",
			AgentServiceAccount: "system:serviceaccount:sagax-system:sagax-agent-enroller",
			AgentSubjectPattern: "pve/*",
			Audience:            "sagax-enroll",
			HTTPClient:          &http.Client{Timeout: time.Second},
		}
	})
	defer f.shutdown()
	ctx := context.Background()
	client := enrollClient(t, f.baseURL, f.bundle, "", "")

	// Agent SA JWT with matching CSR CN enrolls as OU=agent.
	agentCSR, _ := makeCSR(t, "pve/vm-301")
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: agentCSR, Token: "agent-sa-jwt", Method: "kubernetes",
	})
	if err != nil {
		t.Fatalf("k8s agent enroll: %v", err)
	}
	if resp.Role != identity.RoleAgent || resp.Subject != "pve/vm-301" {
		t.Fatalf("unexpected k8s agent enroll response: role=%q subject=%q", resp.Role, resp.Subject)
	}
	block, _ := pem.Decode([]byte(resp.CertificatePEM))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !identity.IsEnrolledCert(cert) || !identity.IsAgentCert(cert) {
		t.Fatalf("k8s agent cert missing OUs: %+v", cert.Subject.OrganizationalUnit)
	}

	// CSR CN outside AgentSubjectPattern is rejected.
	badCSR, _ := makeCSR(t, "other/vm-301")
	if _, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: badCSR, Token: "agent-sa-jwt", Method: "kubernetes",
	}); err == nil {
		t.Fatal("expected k8s agent CSR outside pattern to be rejected")
	}

	// Client SA JWT still enrolls as client (no OU=agent).
	userResp, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: agentCSR, Token: "user-sa-jwt", Method: "kubernetes",
	})
	if err != nil {
		t.Fatalf("k8s client enroll: %v", err)
	}
	uBlock, _ := pem.Decode([]byte(userResp.CertificatePEM))
	uCert, err := x509.ParseCertificate(uBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if identity.IsAgentCert(uCert) {
		t.Fatalf("client SA must never receive OU=agent: %+v", uCert.Subject.OrganizationalUnit)
	}
}
