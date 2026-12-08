package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/testutil"
)

// TestRunTokenRequestEndToEnd runs the real heartbeat path against an mTLS
// broker stub and a TokenRequest API stub.
func TestRunTokenRequestEndToEnd(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatalf("generate test certificates: %v", err)
	}

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/ns-a/serviceaccounts/cred-a/token" {
			t.Errorf("unexpected TokenRequest path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenRequestResponse{
			Status: tokenRequestStatus{
				Token:               "end-to-end-token",
				ExpirationTimestamp: time.Now().Add(time.Hour).UTC(),
			},
		})
	}))
	defer tokenSrv.Close()

	var mu sync.Mutex
	var heartbeat api.HeartbeatRequest
	brokerSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PathHeartbeat {
			http.NotFound(w, r)
			return
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			t.Error("broker request has no client certificate")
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
	caPEM, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("test CA has no certificates")
	}
	brokerCert, err := tls.LoadX509KeyPair(bundle.BrokerCertFile, bundle.BrokerKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	brokerSrv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{brokerCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	brokerSrv.StartTLS()
	defer brokerSrv.Close()

	tokenFile := filepath.Join(dir, "sa-token")
	if err := os.WriteFile(tokenFile, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	err = Run(context.Background(), Config{
		BrokerURL:        brokerSrv.URL,
		ClusterName:      "a",
		ClusterUID:       "uid-a",
		APIServer:        "https://192.0.2.10:6443",
		Namespace:        "default",
		KubeconfigSource: KubeconfigSourceTokenRequest,
		CAFile:           bundle.CAFile,
		CertFile:         bundle.ClientCertFile,
		KeyFile:          bundle.ClientKeyFile,
		Timeout:          5 * time.Second,
		Once:             true,
		TokenRequest: TokenRequestConfig{
			InClusterAPIServer: tokenSrv.URL,
			TokenFile:          tokenFile,
			Namespace:          "ns-a",
			ServiceAccount:     "cred-a",
			Expiration:         time.Hour,
			RefreshBefore:      10 * time.Minute,
		},
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	got := heartbeat
	mu.Unlock()
	if got.APIServer != "https://192.0.2.10:6443" {
		t.Fatalf("heartbeat api_server = %q", got.APIServer)
	}
	if !strings.Contains(got.Kubeconfig, `token: "end-to-end-token"`) {
		t.Fatalf("heartbeat kubeconfig does not contain the minted token:\n%s", got.Kubeconfig)
	}
	if !strings.Contains(got.Kubeconfig, "server: https://192.0.2.10:6443") {
		t.Fatalf("heartbeat kubeconfig does not contain the external API server:\n%s", got.Kubeconfig)
	}
	if strings.Contains(got.Kubeconfig, "kubernetes.default.svc") {
		t.Fatalf("heartbeat kubeconfig must not use the in-cluster server:\n%s", got.Kubeconfig)
	}
}

// TestRunInsecurePlaintextBroker runs the heartbeat path against a plaintext
// broker stub without any certificates, and checks that the opt-in is
// still required.
func TestRunInsecurePlaintextBroker(t *testing.T) {
	var mu sync.Mutex
	var heartbeat api.HeartbeatRequest
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PathHeartbeat {
			http.NotFound(w, r)
			return
		}
		if r.TLS != nil {
			t.Error("plaintext broker stub received a TLS connection")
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

	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfigPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		BrokerURL:        brokerSrv.URL,
		ClusterName:      "a",
		ClusterUID:       "uid-a",
		KubeconfigSource: KubeconfigSourceFile,
		Kubeconfig:       kubeconfigPath,
		Timeout:          5 * time.Second,
		Once:             true,
	}
	logger := log.New(io.Discard, "", 0)

	cfg.Insecure = true
	if err := Run(context.Background(), cfg, logger); err != nil {
		t.Fatalf("Run insecure: %v", err)
	}
	mu.Lock()
	got := heartbeat
	mu.Unlock()
	if got.ClusterName != "a" || got.ClusterUID != "uid-a" {
		t.Fatalf("unexpected heartbeat: %+v", got)
	}

	// Without the opt-in the agent still requires mTLS material.
	cfg.Insecure = false
	err := Run(context.Background(), cfg, logger)
	if err == nil || !strings.Contains(err.Error(), "CA, certificate, and key are required") {
		t.Fatalf("expected certificate error, got %v", err)
	}
}

// TestRunResendsKubeconfigPeriodically checks that unchanged heartbeats omit
// the kubeconfig but it is re-sent at least once per ResendInterval, so a
// broker that lost its state recovers without an agent restart.
func TestRunResendsKubeconfigPeriodically(t *testing.T) {
	var mu sync.Mutex
	var withKubeconfig, withoutKubeconfig int
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PathHeartbeat {
			http.NotFound(w, r)
			return
		}
		var req api.HeartbeatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode heartbeat: %v", err)
		}
		mu.Lock()
		if req.Kubeconfig != "" {
			withKubeconfig++
		} else {
			withoutKubeconfig++
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer brokerSrv.Close()

	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfigPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// ~15 heartbeats over 300ms; a full send every 75ms yields >= 3 full
	// sends and several omitted ones in between.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := Run(ctx, Config{
		BrokerURL:        brokerSrv.URL,
		Insecure:         true,
		ClusterName:      "a",
		ClusterUID:       "uid-a",
		KubeconfigSource: KubeconfigSourceFile,
		Kubeconfig:       kubeconfigPath,
		Interval:         20 * time.Millisecond,
		ResendInterval:   75 * time.Millisecond,
		Timeout:          2 * time.Second,
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	full, omitted := withKubeconfig, withoutKubeconfig
	mu.Unlock()
	if full < 3 {
		t.Fatalf("expected the kubeconfig to be re-sent periodically, got %d full sends", full)
	}
	if omitted < 2 {
		t.Fatalf("expected unchanged heartbeats to omit the kubeconfig, got %d omitted", omitted)
	}
}
