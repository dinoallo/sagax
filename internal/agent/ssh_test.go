package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dinoallo/sagax/internal/sshca"
)

func TestParseSSHHosts(t *testing.T) {
	hosts, err := ParseSSHHosts(`[{"name":"a/node-1","host":"192.0.2.10","users":["root"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].Name != "a/node-1" || hosts[0].Users[0] != "root" {
		t.Fatalf("unexpected hosts: %+v", hosts)
	}
	if hosts, err := ParseSSHHosts(""); err != nil || len(hosts) != 0 {
		t.Fatalf("empty value should mean no hosts: %v %v", hosts, err)
	}
	if _, err := ParseSSHHosts(`[{"unknown":1}]`); err == nil {
		t.Fatal("unknown fields should fail")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts.json")
	if err := os.WriteFile(path, []byte(`[{"name":"a/node-2","host":"192.0.2.11"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	hosts, err = ParseSSHHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].Name != "a/node-2" {
		t.Fatalf("unexpected hosts from file: %+v", hosts)
	}
}

func TestSSHHostResolve(t *testing.T) {
	dir := t.TempDir()
	_, hostKey, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hostKeyFile := filepath.Join(dir, "ssh_host_ed25519_key.pub")
	if err := os.WriteFile(hostKeyFile, []byte("  "+hostKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_NODE_NAME", "node-1")
	t.Setenv("SSH_HOST", "192.0.2.10")
	t.Setenv("SSH_PORT", "2222")
	t.Setenv("SSH_USERS", "root, ubuntu")
	t.Setenv("SSH_HOST_KEY_FILE", hostKeyFile)
	target, err := SSHHost{}.resolve("a")
	if err != nil {
		t.Fatal(err)
	}
	if target.Name != "a/node-1" {
		t.Fatalf("name %q, want a/node-1", target.Name)
	}
	if target.Host != "192.0.2.10" || target.Port != 2222 {
		t.Fatalf("unexpected endpoint: %+v", target)
	}
	if len(target.Users) != 2 || target.Users[0] != "root" || target.Users[1] != "ubuntu" {
		t.Fatalf("unexpected users: %v", target.Users)
	}
	if target.HostKey != hostKey {
		t.Fatalf("host key was not normalized: %q", target.HostKey)
	}
	if target.ClusterName != "a" || target.NodeName != "node-1" {
		t.Fatalf("unexpected metadata: %+v", target)
	}
}

func TestSSHHostResolveRequiresHost(t *testing.T) {
	t.Setenv("SSH_HOST", "")
	t.Setenv("STATUS_HOST_IP", "")
	t.Setenv("NODE_IP", "")
	t.Setenv("SSH_NODE_NAME", "node-1")
	if _, err := (SSHHost{}).resolve("a"); err == nil {
		t.Fatal("missing host should fail")
	}
}

func TestResolveSSHHostsSkipsInvalidAndWarns(t *testing.T) {
	t.Setenv("SSH_HOST", "192.0.2.10")
	t.Setenv("SSH_NODE_NAME", "node-1")
	t.Setenv("SSH_HOST_KEY_FILE", filepath.Join(t.TempDir(), "missing"))
	var buf strings.Builder
	logger := log.New(&buf, "", 0)
	targets := resolveSSHHosts("a", []SSHHost{{}, {Name: "wrong-prefix", Host: "192.0.2.11"}}, logger)
	if len(targets) != 1 {
		t.Fatalf("expected one target, got %+v", targets)
	}
	if !strings.Contains(buf.String(), "no host key") {
		t.Fatalf("missing host key warning not logged: %s", buf.String())
	}
}

func TestRunSSHOnlyReportsTarget(t *testing.T) {
	var mu sync.Mutex
	var heartbeat api.HeartbeatRequest
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PathHeartbeat {
			http.NotFound(w, r)
			return
		}
		var req api.HeartbeatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode heartbeat: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		heartbeat = req
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer brokerSrv.Close()

	dir := t.TempDir()
	_, hostKey, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hostKeyFile := filepath.Join(dir, "host_key.pub")
	if err := os.WriteFile(hostKeyFile, []byte(hostKey), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_HOST", "192.0.2.10")
	t.Setenv("SSH_NODE_NAME", "node-1")
	t.Setenv("SSH_HOST_KEY_FILE", hostKeyFile)

	err = Run(context.Background(), Config{
		BrokerURL:   brokerSrv.URL,
		ClusterName: "a",
		ClusterUID:  "uid-a",
		Insecure:    true,
		SSHOnly:     true,
		Timeout:     5 * time.Second,
		Once:        true,
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	mu.Lock()
	got := heartbeat
	mu.Unlock()
	if got.Kubeconfig != "" {
		t.Fatalf("ssh-only heartbeat must not carry a kubeconfig: %q", got.Kubeconfig)
	}
	if len(got.SSHTargets) != 1 {
		t.Fatalf("expected one SSH target, got %+v", got.SSHTargets)
	}
	target := got.SSHTargets[0]
	if target.Name != "a/node-1" || target.Host != "192.0.2.10" || target.HostKey != hostKey {
		t.Fatalf("unexpected target: %+v", target)
	}
	if len(got.Capabilities) != 1 || got.Capabilities[0] != api.CapabilitySSH {
		t.Fatalf("unexpected capabilities: %v", got.Capabilities)
	}
}
