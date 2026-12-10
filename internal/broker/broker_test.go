package broker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/testutil"
)

func testReq(name, uid, kc string) api.HeartbeatRequest {
	return api.HeartbeatRequest{
		ClusterName:  name,
		ClusterUID:   uid,
		APIServer:    "https://192.0.2.10:6443",
		Namespace:    "default",
		Labels:       map[string]string{"env": "e2e"},
		Summary:      "test cluster",
		Capabilities: []string{"k8s-admin"},
		Kubeconfig:   kc,
		ReportedAt:   time.Now().UTC(),
	}
}

func TestRegistryStatusTransitions(t *testing.T) {
	r, err := NewRegistry(60*time.Second, 300*time.Second, 24*time.Hour, "", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r.Upsert(testReq("a", "uid-a", "kc"), now)
	if got, _ := r.StatusFor(now, now); got != api.StatusHealthy {
		t.Fatalf("at now: got %s, want healthy", got)
	}
	if got, _ := r.StatusFor(now, now.Add(61*time.Second)); got != api.StatusStale {
		t.Fatalf("at +46s: got %s, want stale", got)
	}
	if got, _ := r.StatusFor(now, now.Add(301*time.Second)); got != api.StatusOffline {
		t.Fatalf("at +91s: got %s, want offline", got)
	}
}

func TestRegistryUIDChangeReplacesRecord(t *testing.T) {
	r, err := NewRegistry(60*time.Second, 300*time.Second, 24*time.Hour, "", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r.Upsert(testReq("a", "uid-old", "old-kc"), now)
	r.Upsert(testReq("a", "uid-new", "new-kc"), now)
	got, ok := r.Get("a", now)
	if !ok {
		t.Fatal("cluster a missing")
	}
	if got.ClusterUID != "uid-new" || got.Kubeconfig != "new-kc" {
		t.Fatalf("uid/kubeconfig not replaced: %+v", got)
	}
	// An unchanged heartbeat omits kubeconfig and must preserve the new one.
	req := testReq("a", "uid-new", "")
	r.Upsert(req, now.Add(time.Second))
	got, _ = r.Get("a", now.Add(time.Second))
	if got.Kubeconfig != "new-kc" {
		t.Fatalf("kubeconfig should be preserved, got %q", got.Kubeconfig)
	}
	// A changed kubeconfig is accepted.
	r.Upsert(testReq("a", "uid-new", "newer-kc"), now.Add(2*time.Second))
	got, _ = r.Get("a", now.Add(2*time.Second))
	if got.Kubeconfig != "newer-kc" {
		t.Fatalf("kubeconfig should be updated, got %q", got.Kubeconfig)
	}
}

func TestListOmitsKubeconfig(t *testing.T) {
	r, err := NewRegistry(60*time.Second, 300*time.Second, 24*time.Hour, "", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r.Upsert(testReq("a", "uid-a", "secret-kc"), now)
	data, err := json.Marshal(r.List(now))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret-kc") {
		t.Fatalf("discovery payload leaked kubeconfig: %s", data)
	}
	var out []api.Cluster
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].ClusterName != "a" || out[0].Status != api.StatusHealthy {
		t.Fatalf("unexpected list: %+v", out)
	}
}

func TestServerIntegration(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    50 * time.Millisecond,
		OfflineAfter:  150 * time.Millisecond,
		SweepInterval: 20 * time.Millisecond,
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
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()
	baseURL := "https://" + ln.Addr().String()
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:  baseURL,
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := client.Heartbeat(ctx, testReq("a", "uid-a", "apiVersion: v1\nkind: Config\n")); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	clusters, err := client.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	protoReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+api.PathClusters, nil)
	if err != nil {
		t.Fatal(err)
	}
	protoResp, err := client.RoundTrip(protoReq)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	_ = protoResp.Body.Close()
	if protoResp.Proto != "HTTP/2.0" {
		t.Fatalf("expected HTTP/2.0, got %s", protoResp.Proto)
	}
	if len(clusters) != 1 || clusters[0].ClusterName != "a" || clusters[0].Status != api.StatusHealthy {
		t.Fatalf("unexpected clusters: %+v", clusters)
	}
	creds, err := client.Credentials(ctx, "a")
	if err != nil {
		t.Fatalf("credentials: %v", err)
	}
	if creds.Kubeconfig == "" || creds.Role != api.RoleClusterAdmin {
		t.Fatalf("unexpected credentials: %+v", creds)
	}

	_, err = client.Credentials(ctx, "missing")
	if !brokerclient.IsNotFound(err) {
		t.Fatalf("expected 404, got %v", err)
	}
	ae, ok := err.(*brokerclient.APIError)
	if !ok {
		t.Fatalf("expected APIError, got %T", err)
	}
	if len(ae.HealthyClusters) != 1 || ae.HealthyClusters[0] != "a" {
		t.Fatalf("expected healthy_clusters [a], got %+v", ae)
	}

	// Invalid payloads are rejected.
	if err := client.Heartbeat(ctx, api.HeartbeatRequest{ClusterUID: "x"}); !isStatus(err, http.StatusBadRequest) {
		t.Fatalf("expected 400 for missing name, got %v", err)
	}
	if err := client.Heartbeat(ctx, testReq("bad", "uid", "server: https://kubernetes.default.svc")); !isStatus(err, http.StatusBadRequest) {
		t.Fatalf("expected 400 for internal server, got %v", err)
	}

	// Stop heartbeats; the cluster must transition to stale/offline and the
	// credentials endpoint must return an actionable 409.
	time.Sleep(200 * time.Millisecond)
	clusters, err = client.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if clusters[0].Status != api.StatusOffline {
		t.Fatalf("expected offline, got %s", clusters[0].Status)
	}
	_, err = client.Credentials(ctx, "a")
	if !brokerclient.IsUnavailable(err) {
		t.Fatalf("expected 409, got %v", err)
	}
	ae, ok = err.(*brokerclient.APIError)
	if !ok || ae.Status != api.StatusOffline || ae.LastSeenAt == nil {
		t.Fatalf("unexpected unavailable error: %+v", ae)
	}
	if ae.HealthyClusters == nil || len(ae.HealthyClusters) != 0 {
		t.Fatalf("healthy_clusters should be empty, got %+v", ae.HealthyClusters)
	}

	// A client without a certificate must not be able to connect.
	caPEM, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	noCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool}}}
	if _, err := noCert.Get(baseURL + api.PathClusters); err == nil {
		t.Fatal("expected TLS handshake failure without client certificate")
	}

	// TLS 1.2 must be rejected.
	tls12 := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}}}
	if _, err := tls12.Get(baseURL + api.PathClusters); err == nil {
		t.Fatal("expected TLS 1.2 handshake failure")
	}
}

func TestIsLoopbackListen(t *testing.T) {
	tests := map[string]bool{
		"127.0.0.1:8443":          true,
		"[::1]:8443":              true,
		"localhost:8443":          true,
		"LOCALHOST:8443":          true,
		":8443":                   false,
		"0.0.0.0:8443":            false,
		"[::]:8443":               false,
		"192.0.2.1:8443":          false,
		"broker.sagax.local:8443": false,
		"8443":                    false,
	}
	for addr, want := range tests {
		if got := isLoopbackListen(addr); got != want {
			t.Errorf("isLoopbackListen(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestInsecureListenGuard(t *testing.T) {
	discard := log.New(io.Discard, "", 0)
	for _, addr := range []string{":0", "0.0.0.0:0", "192.0.2.1:0", "broker.sagax.local:0"} {
		_, err := New(Config{Insecure: true, Listen: addr, StaleAfter: time.Second, OfflineAfter: 2 * time.Second, Logger: discard})
		if err == nil || !strings.Contains(err.Error(), "--insecure requires a loopback") {
			t.Errorf("listen %q: expected loopback guard error, got %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "localhost:0"} {
		if _, err := New(Config{Insecure: true, Listen: addr, StaleAfter: time.Second, OfflineAfter: 2 * time.Second, Logger: discard}); err != nil {
			t.Errorf("listen %q: %v", addr, err)
		}
	}
	if _, err := New(Config{Insecure: true, Listen: "0.0.0.0:0", InsecureAllowNonLoopback: true, StaleAfter: time.Second, OfflineAfter: 2 * time.Second, Logger: discard}); err != nil {
		t.Errorf("explicit non-loopback opt-in: %v", err)
	}
	// mTLS mode still requires certificate material.
	if _, err := New(Config{Logger: discard}); err == nil || !strings.Contains(err.Error(), "--ca, --cert, and --key are required") {
		t.Errorf("expected certificate error, got %v", err)
	}
}

func TestServerInsecureIntegration(t *testing.T) {
	srv, err := New(Config{
		Insecure:      true,
		Listen:        "127.0.0.1:0",
		StaleAfter:    50 * time.Millisecond,
		OfflineAfter:  150 * time.Millisecond,
		SweepInterval: 20 * time.Millisecond,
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
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()
	baseURL := "http://" + ln.Addr().String()
	client, err := brokerclient.New(brokerclient.Config{BaseURL: baseURL, Insecure: true, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// No certificates anywhere: the plaintext round trip must just work.
	if err := client.Heartbeat(ctx, testReq("a", "uid-a", "apiVersion: v1\nkind: Config\n")); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	clusters, err := client.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(clusters) != 1 || clusters[0].ClusterName != "a" {
		t.Fatalf("unexpected clusters: %+v", clusters)
	}
	creds, err := client.Credentials(ctx, "a")
	if err != nil || creds.Kubeconfig == "" {
		t.Fatalf("credentials: %+v %v", creds, err)
	}

	// Without the opt-in the shared client refuses the plaintext URL.
	if _, err := brokerclient.New(brokerclient.Config{BaseURL: baseURL}); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("expected https error, got %v", err)
	}

	// A TLS client cannot use the plaintext listener.
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	cert, err := tls.LoadX509KeyPair(bundle.ClientCertFile, bundle.ClientKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	tlsClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion:   tls.VersionTLS13,
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		ServerName:   "localhost",
	}}}
	// The URL scheme selects TLS, so use https:// against the plain listener.
	if _, err := tlsClient.Get("https://" + ln.Addr().String() + api.PathClusters); err == nil {
		t.Fatal("expected TLS handshake failure against the plaintext listener")
	}
}

func isStatus(err error, status int) bool {
	ae, ok := err.(*brokerclient.APIError)
	return ok && ae.StatusCode == status
}
