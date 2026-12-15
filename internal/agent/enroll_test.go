package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/dinoallo/sagax/internal/broker"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/identity"
	"github.com/dinoallo/sagax/internal/sshca"
	"github.com/dinoallo/sagax/internal/testutil"
)

type vmBrokerFixture struct {
	baseURL      string
	bundle       *testutil.Bundle
	agentToken   identity.Token
	sshUserCAPub string
	userClient   *brokerclient.Client
	shutdown     func()
}

func startVMBroker(t *testing.T, certTTL time.Duration) *vmBrokerFixture {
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
	agentTok, err := identity.NewToken(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	tf := identity.TokenFile{Tokens: []identity.TokenRecord{{
		ID:        agentTok.ID,
		Hash:      identity.HashSecret(agentTok.Secret),
		Subject:   "pve/*",
		Role:      identity.RoleAgent,
		ExpiresAt: time.Now().Add(time.Hour),
		MaxUses:   1,
	}}}
	tokenBytes, err := json.Marshal(tf)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(tokenFile, tokenBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sshCAKey, sshCAPub, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sshCAFile := filepath.Join(dir, "ssh_user_ca")
	if err := os.WriteFile(sshCAFile, sshCAKey, 0o600); err != nil {
		t.Fatal(err)
	}
	policyFile := filepath.Join(dir, "ssh-policy.json")
	if err := os.WriteFile(policyFile, []byte(`{"rules":[{"subjects":["sagax-client"],"targets":["pve/*"],"principals":["root","ubuntu"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := broker.New(broker.Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Minute,
		OfflineAfter:  2 * time.Minute,
		SweepInterval: time.Minute,
		Logger:        log.New(io.Discard, "", 0),
		Enroll: broker.EnrollmentConfig{
			Enabled:      true,
			CAKeyFile:    filepath.Join(dir, "ca.key"),
			CertTTL:      certTTL,
			RenewalGrace: time.Hour,
			TokenFile:    tokenFile,
			StateFile:    filepath.Join(dir, "enroll-state.json"),
		},
		SSH: broker.SSHConfig{
			Enabled:       true,
			UserCAKeyFile: sshCAFile,
			CertTTL:       time.Hour,
			PolicyFile:    policyFile,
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
	baseURL := "https://" + ln.Addr().String()
	userClient, err := brokerclient.New(brokerclient.Config{
		BaseURL:  baseURL,
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &vmBrokerFixture{
		baseURL:      baseURL,
		bundle:       bundle,
		agentToken:   agentTok,
		sshUserCAPub: sshCAPub,
		userClient:   userClient,
		shutdown: func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			<-errCh
		},
	}
}

func TestRunStandaloneHostWithAgentEnrollmentAndAutoIP(t *testing.T) {
	f := startVMBroker(t, time.Hour)
	defer f.shutdown()

	dir := t.TempDir()
	idDir := filepath.Join(dir, "identity")
	sshCAOut := filepath.Join(dir, "etc", "ssh", "sagax_user_ca.pub")
	_, hostKey, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hostKeyFile := filepath.Join(dir, "ssh_host_ed25519_key.pub")
	if err := os.WriteFile(hostKeyFile, []byte(hostKey+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Leave SSH_HOST empty so standalone mode auto-detects the outbound IP.
	t.Setenv("SSH_HOST", "")
	t.Setenv("STATUS_HOST_IP", "")
	t.Setenv("NODE_IP", "")
	t.Setenv("SSH_NODE_NAME", "vm-101")
	t.Setenv("SSH_USERS", "root,ubuntu")
	t.Setenv("SSH_HOST_KEY_FILE", hostKeyFile)

	// First run: enrolls using only the pinned token, writes ssh_user_ca.pub,
	// auto-detects IP, and sends a standalone host heartbeat.
	if err := Run(context.Background(), Config{
		BrokerURL:    f.baseURL,
		SSHOnly:      true,
		HostGroup:    "pve",
		IdentityDir:  idDir,
		EnrollToken:  f.agentToken.String(),
		SSHUserCAOut: sshCAOut,
		Labels:       map[string]string{"env": "lab"},
		Timeout:      5 * time.Second,
		Once:         true,
	}, log.New(io.Discard, "", 0)); err != nil {
		t.Fatalf("first standalone Run: %v", err)
	}

	// Verify SSH user CA public key was synced to disk.
	gotCA, err := os.ReadFile(sshCAOut)
	if err != nil {
		t.Fatalf("read synced SSH user CA: %v", err)
	}
	if strings.TrimSpace(string(gotCA)) != f.sshUserCAPub {
		t.Fatalf("synced SSH user CA = %q, want %q", strings.TrimSpace(string(gotCA)), f.sshUserCAPub)
	}

	// Verify broker has the standalone SSH target and zero K8s clusters.
	ctx := context.Background()
	clusters, err := f.userClient.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(clusters) != 0 {
		t.Fatalf("standalone VM must not create a cluster record: %+v", clusters)
	}
	targets, err := f.userClient.SSHTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 {
		t.Fatalf("expected 1 SSH target, got %+v", targets)
	}
	got := targets[0]
	if got.Name != "pve/vm-101" || got.Group != "pve" || got.ClusterName != "" {
		t.Fatalf("unexpected target identity: %+v", got)
	}
	if got.Host == "" || got.HostKey != hostKey || got.Labels["env"] != "lab" {
		t.Fatalf("unexpected target fields: %+v", got)
	}

	// Second run: no token needed (token max_uses=1 is already exhausted anyway);
	// agent reuses persisted identity from IdentityDir.
	if err := Run(context.Background(), Config{
		BrokerURL:   f.baseURL,
		SSHOnly:     true,
		HostGroup:   "pve",
		IdentityDir: idDir,
		Timeout:     5 * time.Second,
		Once:        true,
	}, log.New(io.Discard, "", 0)); err != nil {
		t.Fatalf("second standalone Run without token: %v", err)
	}
}

func TestAgentIdentityManagerRenewsExpiredCert(t *testing.T) {
	f := startVMBroker(t, 2*time.Second)
	defer f.shutdown()

	dir := t.TempDir()
	idDir := filepath.Join(dir, "identity")
	mgr := newIdentityManager(Config{
		BrokerURL:   f.baseURL,
		IdentityDir: idDir,
		EnrollToken: f.agentToken.String(),
		Timeout:     5 * time.Second,
	}, "pve/vm-202", log.New(io.Discard, "", 0))

	ctx := context.Background()
	_, certPath, _, err := mgr.ensure(ctx)
	if err != nil {
		t.Fatalf("initial ensure: %v", err)
	}
	cert1, _, err := readLeafCert(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if !identity.IsAgentCert(cert1) || !identity.IsEnrolledCert(cert1) {
		t.Fatalf("initial cert missing OUs: %+v", cert1.Subject.OrganizationalUnit)
	}

	// Let the certificate expire, then clear the token and verify expired-cert
	// renewal succeeds automatically on the next startup/ensure.
	time.Sleep(3 * time.Second)
	mgr2 := newIdentityManager(Config{
		BrokerURL:   f.baseURL,
		IdentityDir: idDir,
		Timeout:     5 * time.Second,
	}, "pve/vm-202", log.New(io.Discard, "", 0))
	if _, _, _, err := mgr2.ensure(ctx); err != nil {
		t.Fatalf("expired cert ensure renewal: %v", err)
	}
	cert2, _, err := readLeafCert(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cert2.NotAfter.After(cert1.NotAfter) {
		t.Fatalf("expected renewed cert NotAfter (%s) > old (%s)", cert2.NotAfter, cert1.NotAfter)
	}
	if !identity.IsAgentCert(cert2) || !identity.IsEnrolledCert(cert2) {
		t.Fatalf("renewed cert missing OUs: %+v", cert2.Subject.OrganizationalUnit)
	}
}

func TestRunStandaloneHostWithKubernetesTokenAndCAPin(t *testing.T) {
	k8s := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"authenticated":true,"user":{"username":"system:serviceaccount:sagax-system:sagax-agent-enroller"},"audiences":["sagax-enroll"]}}`)
	})
	k8sLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	k8sSrv := &http.Server{Handler: k8s}
	go func() { _ = k8sSrv.Serve(k8sLn) }()
	defer func() { _ = k8sSrv.Close() }()

	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	sshCAKey, sshCAPub, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sshCAFile := filepath.Join(dir, "ssh_user_ca")
	if err := os.WriteFile(sshCAFile, sshCAKey, 0o600); err != nil {
		t.Fatal(err)
	}
	policyFile := filepath.Join(dir, "ssh-policy.json")
	if err := os.WriteFile(policyFile, []byte(`{"rules":[{"subjects":["sagax-test-client"],"targets":["pve/*"],"principals":["root"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := broker.New(broker.Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Minute,
		OfflineAfter:  2 * time.Minute,
		SweepInterval: time.Minute,
		Logger:        log.New(io.Discard, "", 0),
		Enroll: broker.EnrollmentConfig{
			Enabled:   true,
			CAKeyFile: filepath.Join(dir, "ca.key"),
			CertTTL:   time.Hour,
			Kubernetes: &identity.KubernetesConfig{
				APIServer:           "http://" + k8sLn.Addr().String(),
				ServiceAccount:      "system:serviceaccount:sagax-system:sagax-enroller",
				AgentServiceAccount: "system:serviceaccount:sagax-system:sagax-agent-enroller",
				Audience:            "sagax-enroll",
				HTTPClient:          &http.Client{Timeout: time.Second},
			},
		},
		SSH: broker.SSHConfig{
			Enabled:       true,
			UserCAKeyFile: sshCAFile,
			CertTTL:       time.Hour,
			PolicyFile:    policyFile,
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
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()

	// Compute sha256 hex fingerprint of broker CA DER.
	caPEM, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(caPEM)
	sum := sha256.Sum256(block.Bytes)
	caPin := "sha256:" + hex.EncodeToString(sum[:])

	_, hostKey, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hostKeyFile := filepath.Join(dir, "host.pub")
	if err := os.WriteFile(hostKeyFile, []byte(hostKey+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	idDir := filepath.Join(dir, "agent-id")
	sshCAOut := filepath.Join(dir, "sagax_user_ca.pub")
	t.Setenv("SSH_HOST", "192.0.2.150")
	t.Setenv("SSH_NODE_NAME", "vm-150")
	t.Setenv("SSH_HOST_KEY_FILE", hostKeyFile)

	// Enroll using a Kubernetes JWT (auto-detected) + CA_PIN (no CA file).
	if err := Run(context.Background(), Config{
		BrokerURL:    "https://" + ln.Addr().String(),
		SSHOnly:      true,
		HostGroup:    "pve",
		IdentityDir:  idDir,
		EnrollToken:  "eyJhbGciOiJSUzI1NiJ9.fake-k8s-jwt.sig",
		CAPin:        caPin,
		SSHUserCAOut: sshCAOut,
		Timeout:      5 * time.Second,
		Once:         true,
	}, log.New(io.Discard, "", 0)); err != nil {
		t.Fatalf("k8s agent enroll Run: %v", err)
	}

	gotCA, err := os.ReadFile(sshCAOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotCA)) != sshCAPub {
		t.Fatalf("synced SSH user CA = %q, want %q", strings.TrimSpace(string(gotCA)), sshCAPub)
	}
	userClient, err := brokerclient.New(brokerclient.Config{
		BaseURL:  "https://" + ln.Addr().String(),
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	targets, err := userClient.SSHTargets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Name != "pve/vm-150" || targets[0].Group != "pve" {
		t.Fatalf("unexpected targets after k8s agent enroll: %+v", targets)
	}
}
