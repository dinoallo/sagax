package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/broker"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/sshca"
	"github.com/dinoallo/sagax/internal/testutil"

	"golang.org/x/crypto/ssh"
)

type sshBroker struct {
	baseURL string
	bundle  *testutil.Bundle
}

func startSSHBroker(t *testing.T) *sshBroker {
	t.Helper()
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	sshCAKey, err := testutil.GenerateSSHCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	policyFile := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policyFile, []byte(`{
	  "rules": [
	    {"subjects": ["alice"], "targets": ["a/*"], "principals": ["root"]}
	  ]
	}`), 0o600); err != nil {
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
		SSH: broker.SSHConfig{
			Enabled:       true,
			UserCAKeyFile: sshCAKey,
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
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	})
	return &sshBroker{baseURL: "https://" + ln.Addr().String(), bundle: bundle}
}

func (b *sshBroker) heartbeat(t *testing.T) string {
	t.Helper()
	_, hostKey, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL: b.baseURL, CAFile: b.bundle.CAFile,
		CertFile: b.bundle.AgentCertFile, KeyFile: b.bundle.AgentKeyFile,
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Heartbeat(context.Background(), api.HeartbeatRequest{
		ClusterName: "a", ClusterUID: "uid-a", APIServer: "https://192.0.2.10:6443",
		Kubeconfig: "apiVersion: v1\nkind: Config\n",
		SSHTargets: []api.SSHTarget{{
			Name: "a/node-1", ClusterName: "a", NodeName: "node-1",
			Host: "192.0.2.10", Port: 22, Users: []string{"root"}, HostKey: hostKey,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	return hostKey
}

func (b *sshBroker) args(cert, key string) []string {
	return []string{"--broker-url", b.baseURL, "--ca", b.bundle.CAFile, "--cert", cert, "--key", key}
}

func TestSSHListAndUseAgainstBroker(t *testing.T) {
	b := startSSHBroker(t)
	hostKey := b.heartbeat(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "ssh-cli-test")

	var stdout, stderr bytes.Buffer
	args := append(b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile), "ssh", "ls", "--json")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh ls exit %d: %s", code, stderr.String())
	}
	var targets []api.SSHTarget
	if err := json.Unmarshal(stdout.Bytes(), &targets); err != nil {
		t.Fatalf("decode ssh ls: %v (%s)", err, stdout.String())
	}
	if len(targets) != 1 || targets[0].Name != "a/node-1" {
		t.Fatalf("unexpected targets: %+v", targets)
	}

	stdout.Reset()
	stderr.Reset()
	args = append(b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile), "ssh", "use", "a/node-1", "--user", "root")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh use exit %d: %s", code, stderr.String())
	}
	configPath := strings.TrimSpace(stdout.String())
	if !strings.HasSuffix(configPath, "/config") {
		t.Fatalf("unexpected config path %q", configPath)
	}
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Host a/node-1", "User root", "StrictHostKeyChecking yes", "IdentityFile ", "CertificateFile "} {
		if !strings.Contains(string(config), want) {
			t.Fatalf("config missing %q:\n%s", want, config)
		}
	}
	knownHosts, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(knownHosts), hostKey) {
		t.Fatalf("known_hosts does not pin the host key:\n%s", knownHosts)
	}
	certData, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "id_ed25519-cert.pub"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey(certData)
	if err != nil {
		t.Fatalf("parse session certificate: %v", err)
	}
	cert, ok := parsed.(*ssh.Certificate)
	if !ok {
		t.Fatalf("session certificate is %T", parsed)
	}
	if len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != "root" {
		t.Fatalf("unexpected principals: %v", cert.ValidPrincipals)
	}
	if cert.KeyId != "alice" {
		t.Fatalf("unexpected key id: %q", cert.KeyId)
	}

	// The private key must never be world-readable.
	info, err := os.Stat(filepath.Join(filepath.Dir(configPath), "id_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("private key mode is %o, want 600", info.Mode().Perm())
	}

	if strings.Contains(string(config), "ControlMaster auto") {
		t.Fatalf("mux must stay off by default:\n%s", config)
	}
	certPath := filepath.Join(filepath.Dir(configPath), "id_ed25519-cert.pub")
	certBefore, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}

	// Enabling mux rewrites only the config; the cached certificate is reused.
	stdout.Reset()
	stderr.Reset()
	args = append(b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile), "ssh", "use", "a/node-1", "--user", "root", "--mux")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh use --mux exit %d: %s", code, stderr.String())
	}
	config, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ControlMaster auto", "ControlPersist 60", "ServerAliveInterval 15", "ServerAliveCountMax 3", "TCPKeepAlive yes"} {
		if !strings.Contains(string(config), want) {
			t.Fatalf("mux config missing %q:\n%s", want, config)
		}
	}
	line := ""
	for _, l := range strings.Split(string(config), "\n") {
		if strings.HasPrefix(l, "  ControlPath ") {
			line = strings.TrimSpace(strings.TrimPrefix(l, "  ControlPath "))
		}
	}
	if !strings.Contains(line, "sagax-mux-") {
		t.Fatalf("unexpected control path %q in config:\n%s", line, config)
	}
	if info, err := os.Stat(filepath.Dir(line)); err != nil {
		t.Fatalf("mux directory: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("mux directory mode is %o, want 700", info.Mode().Perm())
	}
	certAfter, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(certBefore, certAfter) {
		t.Fatal("certificate was re-signed when only mux settings changed")
	}

	// Disabling mux restores a plain config without a control socket.
	stdout.Reset()
	stderr.Reset()
	args = append(b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile), "ssh", "use", "a/node-1", "--user", "root")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh use exit %d: %s", code, stderr.String())
	}
	config, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "ControlMaster no") || strings.Contains(string(config), "ControlPath") {
		t.Fatalf("mux was not disabled:\n%s", config)
	}

	// A static client certificate is authenticated but not authorized.
	stdout.Reset()
	stderr.Reset()
	args = append(b.args(b.bundle.ClientCertFile, b.bundle.ClientKeyFile), "ssh", "use", "a/node-1", "--user", "root")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSSHForbidden {
		t.Fatalf("policy denial exit %d, want %d: %s", code, ExitSSHForbidden, stderr.String())
	}
	if !strings.Contains(stderr.String(), "not allowed") {
		t.Fatalf("unexpected policy error: %s", stderr.String())
	}
}

func TestSSHExecUsesSessionConfig(t *testing.T) {
	b := startSSHBroker(t)
	b.heartbeat(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "ssh-exec-test")

	fakeBin := t.TempDir()
	script := "#!/bin/sh\nprintf 'FAKE_SSH %s\\n' \"$*\"\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin)

	var stdout, stderr bytes.Buffer
	args := append(b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile), "ssh", "a/node-1", "--user", "root", "--", "echo", "hi")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh exec exit %d: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "FAKE_SSH") || !strings.Contains(out, "a/node-1") || !strings.Contains(out, "-F ") {
		t.Fatalf("unexpected fake ssh output: %q", out)
	}
}

func TestSSHMuxPersistLimit(t *testing.T) {
	b := startSSHBroker(t)
	b.heartbeat(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "ssh-mux-limit")

	var stdout, stderr bytes.Buffer
	args := append(b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile),
		"ssh", "use", "a/node-1", "--user", "root", "--mux", "--mux-persist", "10m")
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitGeneral {
		t.Fatalf("oversized mux persist exit %d, want %d: %s", code, ExitGeneral, stderr.String())
	}
	if !strings.Contains(stderr.String(), "must not exceed") {
		t.Fatalf("unexpected error: %s", stderr.String())
	}
}

func TestCleanStaleMuxSocket(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "c")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(socketPath); err != nil {
		t.Fatalf("stale socket was not created: %v", err)
	}

	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "ssh"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cleanStaleMuxSocket(filepath.Join(fakeBin, "ssh"), "unused-config", "a/node-1", socketPath)
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("stale socket was not removed: %v", err)
	}

	// A responsive master keeps its socket.
	ln, err = net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "ssh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cleanStaleMuxSocket(filepath.Join(fakeBin, "ssh"), "unused-config", "a/node-1", socketPath)
	if _, err := os.Stat(socketPath); err != nil {
		t.Fatalf("live socket was removed: %v", err)
	}
}

func TestSSHMuxSocketPath(t *testing.T) {
	t.Setenv("SAGAX_SESSION_ID", "mux-path")
	var stdout bytes.Buffer
	target := api.SSHTarget{Name: "a/node-1", Host: "192.0.2.10", Port: 22, HostKey: "ssh-ed25519 AAAA"}
	first, err := sshMuxSocketPath("https://broker.example", target, "root", "id1", &stdout)
	if err != nil {
		t.Fatal(err)
	}
	again, err := sshMuxSocketPath("https://broker.example", target, "root", "id1", &stdout)
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatalf("control path is not stable: %q vs %q", first, again)
	}
	if len(first) > 100 {
		t.Fatalf("control path is %d bytes, too close to the Unix socket limit: %s", len(first), first)
	}

	changedHost := target
	changedHost.Host = "192.0.2.11"
	if p, _ := sshMuxSocketPath("https://broker.example", changedHost, "root", "id1", &stdout); p == first {
		t.Fatal("different host reused the control path")
	}
	if p, _ := sshMuxSocketPath("https://broker.example", target, "ubuntu", "id1", &stdout); p == first {
		t.Fatal("different user reused the control path")
	}
	if p, _ := sshMuxSocketPath("https://broker.example", target, "root", "id2", &stdout); p == first {
		t.Fatal("different client identity reused the control path")
	}
	if p, _ := sshMuxSocketPath("https://other.example", target, "root", "id1", &stdout); p == first {
		t.Fatal("different broker reused the control path")
	}
}
