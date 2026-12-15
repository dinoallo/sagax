package broker

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/sshca"
	"github.com/dinoallo/sagax/internal/testutil"

	"golang.org/x/crypto/ssh"
)

func testHostKey(t *testing.T) string {
	t.Helper()
	_, line, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func sshHeartbeat(t *testing.T, name, hostKey string) api.HeartbeatRequest {
	t.Helper()
	req := testReq("a", "uid-a", "apiVersion: v1\nkind: Config\n")
	req.SSHTargets = []api.SSHTarget{
		{
			Name:        "a/" + name,
			NodeName:    name,
			Host:        "192.0.2.10",
			Port:        22,
			Users:       []string{"root", "ubuntu"},
			HostKey:     hostKey,
			Labels:      map[string]string{"role": "worker"},
			ClusterName: "a",
		},
	}
	return req
}

func TestRegistrySSHTargetStatusAndMerge(t *testing.T) {
	r, err := NewRegistry(60*time.Second, 300*time.Second, 24*time.Hour, "", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	req := testReq("a", "uid-a", "kc")
	req.SSHTargets = []api.SSHTarget{
		{Name: "a/node-1", Host: "192.0.2.10", Port: 22, Users: []string{"root"}, HostKey: "host-key-1"},
		{Name: "a/node-2", Host: "192.0.2.11", Port: 22, Users: []string{"root"}, HostKey: "host-key-2"},
	}
	r.Upsert(req, now)
	targets := r.ListSSHTargets(now)
	if len(targets) != 2 {
		t.Fatalf("got %d targets, want 2", len(targets))
	}
	if targets[0].Name != "a/node-1" || targets[0].Status != api.StatusHealthy {
		t.Fatalf("unexpected target: %+v", targets[0])
	}
	if targets[0].ClusterName != "a" {
		t.Fatalf("target cluster name %q, want a", targets[0].ClusterName)
	}

	// Only node-1 heartbeats again: node-2 becomes stale independently.
	req = testReq("a", "uid-a", "")
	req.SSHTargets = []api.SSHTarget{{Name: "a/node-1", Host: "192.0.2.10", Users: []string{"root"}}}
	later := now.Add(61 * time.Second)
	r.Upsert(req, later)
	if got, _ := r.GetSSHTarget("a/node-1", later); got.Status != api.StatusHealthy {
		t.Fatalf("node-1 status %q, want healthy", got.Status)
	}
	if got, _ := r.GetSSHTarget("a/node-2", later); got.Status != api.StatusStale {
		t.Fatalf("node-2 status %q, want stale", got.Status)
	}
	if got := r.HealthySSHTargets(later); len(got) != 1 || got[0] != "a/node-1" {
		t.Fatalf("unexpected healthy targets: %v", got)
	}

	// A UID change replaces the record and its targets.
	req = testReq("a", "uid-new", "new-kc")
	r.Upsert(req, later.Add(time.Second))
	if got := r.ListSSHTargets(later.Add(time.Second)); len(got) != 0 {
		t.Fatalf("UID change should clear SSH targets, got %+v", got)
	}
}

func TestRegistrySSHTargetsSurviveHeartbeatWithoutTargets(t *testing.T) {
	r, err := NewRegistry(60*time.Second, 300*time.Second, 24*time.Hour, "", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	req := testReq("a", "uid-a", "kc")
	req.SSHTargets = []api.SSHTarget{{Name: "a/node-1", Host: "192.0.2.10", Users: []string{"root"}}}
	r.Upsert(req, now)
	// A cluster-only heartbeat (no SSH targets, no kubeconfig) must not erase
	// targets or the kubeconfig.
	r.Upsert(testReq("a", "uid-a", ""), now.Add(time.Second))
	if got := r.ListSSHTargets(now.Add(time.Second)); len(got) != 1 {
		t.Fatalf("SSH targets were erased: %+v", got)
	}
	rec, _ := r.Get("a", now.Add(time.Second))
	if rec.Kubeconfig != "kc" {
		t.Fatalf("kubeconfig was erased: %q", rec.Kubeconfig)
	}
}

func TestRegistrySSHTargetPrune(t *testing.T) {
	// Retention (100ms) is independent of offlineAfter; the old rule of
	// 2*offlineAfter would have dropped the target at 40ms.
	r, err := NewRegistry(10*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond, "", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	req := testReq("a", "uid-a", "kc")
	req.SSHTargets = []api.SSHTarget{{Name: "a/node-1", Host: "192.0.2.10", Users: []string{"root"}}}
	r.Upsert(req, now)
	at := now.Add(60 * time.Millisecond)
	r.Sweep(at)
	if got := r.ListSSHTargets(at); len(got) != 1 || got[0].Status != api.StatusOffline {
		t.Fatalf("offline target was pruned before the retention elapsed: %+v", got)
	}
	at = now.Add(101 * time.Millisecond)
	r.Sweep(at)
	if got := r.ListSSHTargets(at); len(got) != 0 {
		t.Fatalf("target outlived the retention window: %+v", got)
	}
}

func TestRegistryRejectsNonPositiveSSHTargetRetention(t *testing.T) {
	for _, retention := range []time.Duration{0, -time.Minute} {
		if _, err := NewRegistry(time.Second, 2*time.Second, retention, "", nil); err == nil || !strings.Contains(err.Error(), "ssh-target-retention") {
			t.Fatalf("retention %s: unexpected error: %v", retention, err)
		}
	}
}

func TestServerSSHTargetRetention(t *testing.T) {
	start := func(retention time.Duration) *Registry {
		t.Helper()
		srv, err := New(Config{
			Insecure:           true,
			Listen:             "127.0.0.1:0",
			StaleAfter:         time.Minute,
			OfflineAfter:       5 * time.Minute,
			SSHTargetRetention: retention,
			Logger:             log.New(io.Discard, "", 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		return srv.reg
	}
	// targetsAt sweeps at the given time and lists what is still registered.
	targetsAt := func(r *Registry, at time.Time) []api.SSHTarget {
		r.Sweep(at)
		return r.ListSSHTargets(at)
	}
	now := time.Now().UTC()

	// Default: a target whose agent has been down for most of a day is
	// still listed, as offline, so allow_stale can reach it.
	reg := start(0)
	reg.Upsert(sshHeartbeat(t, "node-1", testHostKey(t)), now)
	if got := targetsAt(reg, now.Add(23*time.Hour)); len(got) != 1 || got[0].Status != api.StatusOffline {
		t.Fatalf("default retention dropped the target early: %+v", got)
	}
	if got := targetsAt(reg, now.Add(25*time.Hour)); len(got) != 0 {
		t.Fatalf("default retention kept the target too long: %+v", got)
	}

	// An explicit retention replaces the default.
	reg = start(10 * time.Minute)
	reg.Upsert(sshHeartbeat(t, "node-1", testHostKey(t)), now)
	if got := targetsAt(reg, now.Add(9*time.Minute)); len(got) != 1 {
		t.Fatalf("explicit retention dropped the target early: %+v", got)
	}
	if got := targetsAt(reg, now.Add(11*time.Minute)); len(got) != 0 {
		t.Fatalf("explicit retention kept the target too long: %+v", got)
	}
}

func TestServerSSHIntegration(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	sshCAKey, err := testutil.GenerateSSHCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	policyFile := filepath.Join(dir, "ssh-policy.json")
	if err := os.WriteFile(policyFile, []byte(`{
	  "rules": [
	    {"subjects": ["alice"], "targets": ["a/*"], "principals": ["root", "ubuntu"]}
	  ]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// offlineAfter is generous so the allow_stale requests below always see
	// the stale state; only staleAfter drives the assertions.
	srv, err := New(Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    50 * time.Millisecond,
		OfflineAfter:  2 * time.Second,
		SweepInterval: 20 * time.Millisecond,
		Logger:        log.New(io.Discard, "", 0),
		SSH: SSHConfig{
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
	defer func() { _ = ln.Close() }()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()
	baseURL := "https://" + ln.Addr().String()

	agentClient, err := brokerclient.New(brokerclient.Config{
		BaseURL: baseURL, CAFile: bundle.CAFile,
		CertFile: bundle.AgentCertFile, KeyFile: bundle.AgentKeyFile,
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	enrolledClient, err := brokerclient.New(brokerclient.Config{
		BaseURL: baseURL, CAFile: bundle.CAFile,
		CertFile: bundle.EnrolledCertFile, KeyFile: bundle.EnrolledKeyFile,
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	staticClient, err := brokerclient.New(brokerclient.Config{
		BaseURL: baseURL, CAFile: bundle.CAFile,
		CertFile: bundle.ClientCertFile, KeyFile: bundle.ClientKeyFile,
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	hostKey := testHostKey(t)

	// Only agent certificates may report SSH targets.
	if err := enrolledClient.Heartbeat(ctx, sshHeartbeat(t, "node-1", hostKey)); err == nil {
		t.Fatal("enrolled client should not be allowed to report SSH targets")
	} else {
		var ae *brokerclient.APIError
		if !errors.As(err, &ae) || ae.Code != api.ErrorSSHAgentIdentity {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if err := agentClient.Heartbeat(ctx, sshHeartbeat(t, "node-1", hostKey)); err != nil {
		t.Fatalf("agent heartbeat: %v", err)
	}

	targets, err := enrolledClient.SSHTargets(ctx)
	if err != nil {
		t.Fatalf("list SSH targets: %v", err)
	}
	if len(targets) != 1 || targets[0].Name != "a/node-1" || targets[0].Status != api.StatusHealthy {
		t.Fatalf("unexpected targets: %+v", targets)
	}

	_, publicLine, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-1", PublicKey: publicLine, Principals: []string{"root"}})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(resp.Certificate))
	if err != nil {
		t.Fatalf("parse signed certificate: %v", err)
	}
	cert, ok := parsed.(*ssh.Certificate)
	if !ok {
		t.Fatalf("signed key is %T, want *ssh.Certificate", parsed)
	}
	if cert.KeyId != "alice" || len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != "root" {
		t.Fatalf("unexpected certificate: id=%q principals=%v", cert.KeyId, cert.ValidPrincipals)
	}
	if resp.Target.HostKey != hostKey {
		t.Fatalf("response host key mismatch")
	}
	if !strings.HasPrefix(resp.CAPublicKey, "ssh-ed25519 ") {
		t.Fatalf("unexpected CA public key: %q", resp.CAPublicKey)
	}

	// Policy allows ubuntu for alice too.
	if _, err := enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-1", PublicKey: publicLine, Principals: []string{"ubuntu"}}); err != nil {
		t.Fatalf("sign as ubuntu: %v", err)
	}
	// The target does not offer this principal.
	_, err = enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-1", PublicKey: publicLine, Principals: []string{"admin"}})
	var ae *brokerclient.APIError
	if !errors.As(err, &ae) || ae.StatusCode != 400 {
		t.Fatalf("unexpected error for unoffered principal: %v", err)
	}
	// A static CLI certificate is authenticated but not authorized by policy.
	_, err = staticClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-1", PublicKey: publicLine, Principals: []string{"root"}})
	if !errors.As(err, &ae) || ae.StatusCode != 403 || ae.Code != api.ErrorSSHForbidden {
		t.Fatalf("unexpected policy error: %v", err)
	}
	// Unknown target.
	_, err = enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/missing", PublicKey: publicLine, Principals: []string{"root"}})
	if !errors.As(err, &ae) || ae.StatusCode != 404 || ae.Code != api.ErrorSSHTargetNotFound {
		t.Fatalf("unexpected not found error: %v", err)
	}
	// Invalid public key.
	_, err = enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-1", PublicKey: "not-a-key", Principals: []string{"root"}})
	if !errors.As(err, &ae) || ae.StatusCode != 400 || ae.Code != api.ErrorSSHPublicKeyInvalid {
		t.Fatalf("unexpected public key error: %v", err)
	}

	// A target without a host key cannot be used.
	noKey := testReq("a", "uid-a", "")
	noKey.SSHTargets = []api.SSHTarget{{Name: "a/node-2", Host: "192.0.2.11", Users: []string{"root"}}}
	if err := agentClient.Heartbeat(ctx, noKey); err != nil {
		t.Fatal(err)
	}
	_, err = enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-2", PublicKey: publicLine, Principals: []string{"root"}})
	if !errors.As(err, &ae) || ae.StatusCode != 409 || ae.Code != api.ErrorSSHHostKeyUnavailable {
		t.Fatalf("unexpected host key error: %v", err)
	}

	// Once the target is stale, signing is circuit-broken.
	time.Sleep(60 * time.Millisecond)
	_, err = enrolledClient.SignSSH(ctx, api.SSHSignRequest{Target: "a/node-1", PublicKey: publicLine, Principals: []string{"root"}})
	if !errors.As(err, &ae) || ae.StatusCode != 409 || ae.Code != api.ErrorSSHTargetUnavailable {
		t.Fatalf("unexpected stale error: %v", err)
	}

	// allow_stale opts out of the heartbeat circuit-breaker and reports the
	// status that was in effect.
	staleResp, err := enrolledClient.SignSSH(ctx, api.SSHSignRequest{
		Target: "a/node-1", PublicKey: publicLine, Principals: []string{"root"}, AllowStale: true,
	})
	if err != nil {
		t.Fatalf("sign with allow_stale: %v", err)
	}
	if staleResp.Target.Status != api.StatusStale {
		t.Fatalf("allow_stale response status %q, want %q", staleResp.Target.Status, api.StatusStale)
	}
	// It does not opt out of the SSH policy.
	_, err = staticClient.SignSSH(ctx, api.SSHSignRequest{
		Target: "a/node-1", PublicKey: publicLine, Principals: []string{"root"}, AllowStale: true,
	})
	if !errors.As(err, &ae) || ae.StatusCode != 403 || ae.Code != api.ErrorSSHForbidden {
		t.Fatalf("allow_stale bypassed the policy: %v", err)
	}
	// Nor out of the host key requirement.
	_, err = enrolledClient.SignSSH(ctx, api.SSHSignRequest{
		Target: "a/node-2", PublicKey: publicLine, Principals: []string{"root"}, AllowStale: true,
	})
	if !errors.As(err, &ae) || ae.StatusCode != 409 || ae.Code != api.ErrorSSHHostKeyUnavailable {
		t.Fatalf("allow_stale bypassed the host key requirement: %v", err)
	}
}

func TestRegistryStandaloneSSHTargets(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	r, err := NewRegistry(10*time.Second, 30*time.Second, 2*time.Minute, statePath, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Register a cluster target so we can test collision detection.
	clusterReq := testReq("a", "uid-a", "apiVersion: v1\nkind: Config\n")
	clusterReq.SSHTargets = []api.SSHTarget{{Name: "a/node-1", Host: "192.0.2.10", Users: []string{"root"}}}
	r.Upsert(clusterReq, now)

	if _, err := r.UpsertSSHTargets([]api.SSHTarget{{Name: "a/node-1", Host: "192.0.2.99", Users: []string{"root"}}}, now); err == nil {
		t.Fatal("expected collision with cluster-owned SSH target to fail")
	}

	// Register standalone targets (grouped and ungrouped).
	if _, err := r.UpsertSSHTargets([]api.SSHTarget{
		{Name: "pve/vm-101", Group: "pve", NodeName: "vm-101", Host: "192.0.2.101", Port: 22, Users: []string{"root"}},
		{Name: "bare-vm", NodeName: "bare-vm", Host: "192.0.2.102", Port: 2222, Users: []string{"ubuntu"}},
	}, now); err != nil {
		t.Fatalf("UpsertSSHTargets: %v", err)
	}

	// Standalone hosts must not pollute the cluster list.
	clusters := r.List(now)
	if len(clusters) != 1 || clusters[0].ClusterName != "a" {
		t.Fatalf("standalone hosts polluted cluster list: %+v", clusters)
	}
	targets := r.ListSSHTargets(now)
	if len(targets) != 3 {
		t.Fatalf("expected 3 SSH targets, got %+v", targets)
	}
	vm, ok := r.GetSSHTarget("pve/vm-101", now)
	if !ok || vm.ClusterName != "" || vm.Group != "pve" || vm.Status != api.StatusHealthy {
		t.Fatalf("unexpected standalone target: %+v ok=%v", vm, ok)
	}

	// Persistence across reload (state v3).
	reloaded, err := NewRegistry(10*time.Second, 30*time.Second, 2*time.Minute, statePath, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	if got := reloaded.ListSSHTargets(now); len(got) != 3 {
		t.Fatalf("expected 3 reloaded SSH targets, got %+v", got)
	}

	// Sweeper removes standalone targets after sshTargetRetention.
	reloaded.Sweep(now.Add(2*time.Minute + time.Second))
	if got := reloaded.ListSSHTargets(now.Add(2*time.Minute + time.Second)); len(got) != 0 {
		t.Fatalf("expected all targets pruned after retention, got %+v", got)
	}
}

func TestServerStandaloneHostHeartbeatIntegration(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	sshCAKey, _, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sshCAFile := filepath.Join(dir, "ssh_user_ca")
	if err := os.WriteFile(sshCAFile, sshCAKey, 0o600); err != nil {
		t.Fatal(err)
	}
	policyFile := filepath.Join(dir, "ssh-policy.json")
	if err := os.WriteFile(policyFile, []byte(`{"rules":[{"subjects":["sagax-test-client"],"targets":["pve/*","bare-vm"],"principals":["root","ubuntu"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Minute,
		OfflineAfter:  2 * time.Minute,
		SweepInterval: time.Minute,
		Logger:        log.New(io.Discard, "", 0),
		SSH: SSHConfig{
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

	baseURL := "https://" + ln.Addr().String()
	agentClient, err := brokerclient.New(brokerclient.Config{
		BaseURL: baseURL, CAFile: bundle.CAFile,
		CertFile: bundle.AgentCertFile, KeyFile: bundle.AgentKeyFile,
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	userClient, err := brokerclient.New(brokerclient.Config{
		BaseURL: baseURL, CAFile: bundle.CAFile,
		CertFile: bundle.ClientCertFile, KeyFile: bundle.ClientKeyFile,
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, hostKey1, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, hostKey2, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := agentClient.Heartbeat(ctx, api.HeartbeatRequest{
		Capabilities: []string{api.CapabilitySSH},
		SSHTargets: []api.SSHTarget{
			{Name: "pve/vm-101", Host: "192.0.2.101", Users: []string{"root"}, HostKey: hostKey1},
			{Name: "bare-vm", Host: "192.0.2.102", Port: 2222, Users: []string{"ubuntu"}, HostKey: hostKey2},
		},
	}); err != nil {
		t.Fatalf("standalone heartbeat: %v", err)
	}

	// Cluster discovery must remain empty.
	clusters, err := userClient.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(clusters) != 0 {
		t.Fatalf("expected 0 clusters for standalone hosts, got %+v", clusters)
	}

	// SSH target discovery and signing work for both grouped and bare targets.
	targets, err := userClient.SSHTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("expected 2 SSH targets, got %+v", targets)
	}
	_, userPub, err := sshca.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := userClient.SignSSH(ctx, api.SSHSignRequest{Target: "pve/vm-101", PublicKey: userPub, Principals: []string{"root"}}); err != nil {
		t.Fatalf("sign pve/vm-101: %v", err)
	}
	if _, err := userClient.SignSSH(ctx, api.SSHSignRequest{Target: "bare-vm", PublicKey: userPub, Principals: []string{"ubuntu"}}); err != nil {
		t.Fatalf("sign bare-vm: %v", err)
	}
}
