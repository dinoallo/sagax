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
	"github.com/dinoallo/sagax/internal/testutil"
)

func TestStatusAgainstBroker(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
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
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	baseURL := "https://" + ln.Addr().String()
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:  baseURL,
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Heartbeat(context.Background(), api.HeartbeatRequest{
		ClusterName: "a", ClusterUID: "uid-a", APIServer: "https://192.0.2.10:6443", Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--broker-url", baseURL,
		"--ca", bundle.CAFile,
		"--cert", bundle.ClientCertFile,
		"--key", bundle.ClientKeyFile,
		"status", "--json",
	}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("status exit %d: %s", code, stderr.String())
	}
	var report statusReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode status JSON: %v\n%s", err, stdout.String())
	}
	if report.BrokerURL != baseURL {
		t.Fatalf("broker URL = %q, want %q", report.BrokerURL, baseURL)
	}
	if report.Identity == nil || report.Identity.Subject != "sagax-test-client" || !report.Identity.Valid {
		t.Fatalf("unexpected identity: %+v", report.Identity)
	}
	if report.Identity.SecondsUntilExpiry <= 0 {
		t.Fatalf("identity has no remaining validity: %+v", report.Identity)
	}
	if report.Summary.Total != 1 || report.Summary.Healthy != 1 || report.Summary.Stale != 0 || report.Summary.Offline != 0 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if len(report.Clusters) != 1 || report.Clusters[0].ClusterName != "a" || report.Clusters[0].Status != api.StatusHealthy {
		t.Fatalf("unexpected clusters: %+v", report.Clusters)
	}
	if report.CheckedAt.IsZero() {
		t.Fatalf("checked_at is zero")
	}
}

func TestStatusWithoutIdentity(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--broker-url", "https://127.0.0.1:1", "status"}, &stdout, &stderr)
	if code != ExitNotAuthenticated {
		t.Fatalf("status exit %d, want %d: %s", code, ExitNotAuthenticated, stderr.String())
	}
	if !strings.Contains(stderr.String(), "identity=not configured") {
		t.Fatalf("stderr did not include local identity context: %q", stderr.String())
	}
}

func TestPrintStatusReport(t *testing.T) {
	report := statusReport{
		BrokerURL:  "https://broker.example:8443",
		ConfigFile: "/home/user/.config/sagax/config.json",
		Identity: &statusIdentity{
			Subject:   "alice",
			ExpiresAt: time.Now().Add(time.Hour),
			Valid:     true,
		},
		Clusters: []api.Cluster{{
			ClusterName: "a",
			ClusterUID:  "uid-a",
			Status:      api.StatusHealthy,
			LastSeenAt:  time.Now(),
			APIServer:   "https://192.0.2.10:6443",
			Namespace:   "default",
		}},
		Summary:   statusSummary{Total: 1, Healthy: 1},
		CheckedAt: time.Now(),
	}
	var buf bytes.Buffer
	printStatusReport(&buf, report)
	out := buf.String()
	for _, want := range []string{"Broker:", "https://broker.example:8443", "Config:", "Identity:", "alice", "Clusters:", "healthy 1", "a"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status report missing %q:\n%s", want, out)
		}
	}
}

func TestIdentityStatus(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	info := identityStatus(bundle.ClientCertFile)
	if info == nil || !info.Valid || info.Subject != "sagax-test-client" {
		t.Fatalf("unexpected identity status: %+v", info)
	}
	if info.SecondsUntilExpiry <= 0 {
		t.Fatalf("identity should be valid: %+v", info)
	}

	missing := identityStatus(filepath.Join(dir, "missing.crt"))
	if missing == nil || missing.Valid || missing.Error == "" {
		t.Fatalf("expected invalid identity for a missing file: %+v", missing)
	}

	badPath := filepath.Join(dir, "bad.crt")
	if err := os.WriteFile(badPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := identityStatus(badPath)
	if bad == nil || bad.Valid || !strings.Contains(bad.Error, "PEM") {
		t.Fatalf("expected PEM error: %+v", bad)
	}
}

func TestSummarizeClusters(t *testing.T) {
	summary := summarizeClusters([]api.Cluster{
		{Status: api.StatusHealthy},
		{Status: api.StatusHealthy},
		{Status: api.StatusStale},
		{Status: api.StatusOffline},
		{Status: "future-state"},
	})
	want := statusSummary{Total: 5, Healthy: 2, Stale: 1, Offline: 1, Other: 1}
	if summary != want {
		t.Fatalf("summary = %+v, want %+v", summary, want)
	}
	if got := summaryText(summary); got != "5 (healthy 2, stale 1, offline 1, other 1)" {
		t.Fatalf("summary text = %q", got)
	}
}
