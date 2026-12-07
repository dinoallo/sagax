package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildTokenKubeconfig(t *testing.T) {
	kc := buildTokenKubeconfig(
		"https://192.0.2.10:6443",
		"ca-pem",
		"token-1",
		"cluster-a",
		"user-a",
		"ctx-a",
		"default",
	)
	want := []string{
		"apiVersion: v1",
		"kind: Config",
		"server: https://192.0.2.10:6443",
		"certificate-authority-data: " + base64.StdEncoding.EncodeToString([]byte("ca-pem")),
		`token: "token-1"`,
		`name: "cluster-a"`,
		`current-context: "ctx-a"`,
		`namespace: "default"`,
	}
	for _, item := range want {
		if !strings.Contains(kc, item) {
			t.Fatalf("generated kubeconfig missing %q:\n%s", item, kc)
		}
	}
	if strings.Contains(kc, "kubernetes.default.svc") {
		t.Fatalf("generated kubeconfig must not use the in-cluster server:\n%s", kc)
	}
}

func TestTokenProviderRequestsAndCaches(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/api/v1/namespaces/ns-a/serviceaccounts/cred-a/token" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sa-token" {
			t.Errorf("authorization = %q", got)
		}
		var req tokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.APIVersion != "authentication.k8s.io/v1" || req.Kind != "TokenRequest" {
			t.Errorf("unexpected request: %+v", req)
		}
		if req.Spec.ExpirationSeconds != 3600 {
			t.Errorf("expirationSeconds = %d, want 3600", req.Spec.ExpirationSeconds)
		}
		if len(req.Spec.Audiences) != 1 || req.Spec.Audiences[0] != "api" {
			t.Errorf("audiences = %v", req.Spec.Audiences)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenRequestResponse{
			Status: tokenRequestStatus{
				Token:               "token-1",
				ExpirationTimestamp: time.Now().Add(time.Hour).UTC(),
			},
		})
	}))
	defer srv.Close()

	p := newTestTokenProvider(t, srv.URL, nil)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		kc, err := p.Kubeconfig(ctx)
		if err != nil {
			t.Fatalf("Kubeconfig: %v", err)
		}
		if !strings.Contains(kc, `token: "token-1"`) {
			t.Fatalf("kubeconfig does not contain minted token:\n%s", kc)
		}
		if !strings.Contains(kc, "server: https://192.0.2.10:6443") {
			t.Fatalf("kubeconfig does not contain the external API server:\n%s", kc)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("TokenRequest calls = %d, want 1 (cached)", got)
	}
}

func TestTokenProviderRefreshesBeforeExpiry(t *testing.T) {
	var calls int32
	var nowMu sync.Mutex
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt32(&calls, 1)
		token := "token-1"
		expiration := now.Add(30 * time.Second)
		if call == 2 {
			token = "token-2"
			expiration = now.Add(time.Hour)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenRequestResponse{
			Status: tokenRequestStatus{Token: token, ExpirationTimestamp: expiration.UTC()},
		})
	}))
	defer srv.Close()

	p := newTestTokenProvider(t, srv.URL, func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	})
	p.cfg.RefreshBefore = 20 * time.Second

	kc, err := p.Kubeconfig(context.Background())
	if err != nil {
		t.Fatalf("first Kubeconfig: %v", err)
	}
	if !strings.Contains(kc, "token-1") {
		t.Fatalf("first kubeconfig = %s", kc)
	}

	nowMu.Lock()
	now = now.Add(15 * time.Second)
	nowMu.Unlock()

	kc, err = p.Kubeconfig(context.Background())
	if err != nil {
		t.Fatalf("second Kubeconfig: %v", err)
	}
	if !strings.Contains(kc, "token-2") {
		t.Fatalf("second kubeconfig was not refreshed: %s", kc)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("TokenRequest calls = %d, want 2", got)
	}
}

func TestTokenProviderReusesCachedTokenWhenRefreshFails(t *testing.T) {
	var calls int32
	var nowMu sync.Mutex
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) > 1 {
			http.Error(w, `{"kind":"Status","status":"Failure","message":"forbidden"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenRequestResponse{
			Status: tokenRequestStatus{
				Token:               "token-1",
				ExpirationTimestamp: now.Add(time.Hour).UTC(),
			},
		})
	}))
	defer srv.Close()

	p := newTestTokenProvider(t, srv.URL, func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	})
	p.cfg.RefreshBefore = 30 * time.Minute

	if _, err := p.Kubeconfig(context.Background()); err != nil {
		t.Fatalf("first Kubeconfig: %v", err)
	}
	nowMu.Lock()
	now = now.Add(31 * time.Minute)
	nowMu.Unlock()

	kc, err := p.Kubeconfig(context.Background())
	if err != nil {
		t.Fatalf("cached token should survive a failed refresh: %v", err)
	}
	if !strings.Contains(kc, "token-1") {
		t.Fatalf("kubeconfig does not contain cached token: %s", kc)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("TokenRequest calls = %d, want 2", got)
	}
}

func TestTokenProviderReportsAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","message":"serviceaccounts/token is forbidden"}`))
	}))
	defer srv.Close()

	p := newTestTokenProvider(t, srv.URL, nil)
	_, err := p.Kubeconfig(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "serviceaccounts/token is forbidden") {
		t.Fatalf("error = %v, want the API server message", err)
	}
}

func TestTokenProviderUsesClusterCAForTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenRequestResponse{
			Status: tokenRequestStatus{
				Token:               "token-tls",
				ExpirationTimestamp: time.Now().Add(time.Hour).UTC(),
			},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := newTokenCredentialProvider("https://192.0.2.10:6443", TokenRequestConfig{
		InClusterAPIServer: srv.URL,
		CAFile:             caFile,
		TokenFile:          tokenFile,
		Namespace:          "ns-a",
		ServiceAccount:     "cred-a",
		Expiration:         time.Hour,
		RefreshBefore:      10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("newTokenCredentialProvider: %v", err)
	}
	kc, err := p.Kubeconfig(context.Background())
	if err != nil {
		t.Fatalf("Kubeconfig: %v", err)
	}
	if !strings.Contains(kc, `token: "token-tls"`) {
		t.Fatalf("kubeconfig = %s", kc)
	}
}

func TestTokenProviderValidation(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := TokenRequestConfig{
		InClusterAPIServer: "https://127.0.0.1:6443",
		TokenFile:          tokenFile,
		Namespace:          "ns-a",
		Expiration:         time.Hour,
	}
	cases := []struct {
		name     string
		external string
		mutate   func(*TokenRequestConfig)
		wantErr  string
	}{
		{name: "empty external server", external: "", wantErr: "external API server is required"},
		{name: "internal external server", external: "https://kubernetes.default.svc", wantErr: "reachable from outside"},
		{name: "bad URL", external: "192.0.2.10:6443", wantErr: "valid URL"},
		{name: "plaintext external server", external: "http://192.0.2.10:6443", wantErr: "must use https"},
		{name: "short expiration", external: "https://192.0.2.10:6443", mutate: func(c *TokenRequestConfig) { c.Expiration = time.Minute }, wantErr: "minimum"},
		{name: "refresh before expiration", external: "https://192.0.2.10:6443", mutate: func(c *TokenRequestConfig) { c.RefreshBefore = time.Hour }, wantErr: "refresh-before"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			if tc.mutate != nil {
				tc.mutate(&cfg)
			}
			_, err := newTokenCredentialProvider(tc.external, cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewCredentialProviderSourceSelection(t *testing.T) {
	if _, err := newCredentialProvider(Config{Kubeconfig: "/tmp/kubeconfig"}); err != nil {
		t.Fatalf("file source: %v", err)
	}
	if _, err := newCredentialProvider(Config{KubeconfigSource: KubeconfigSourceFile}); err == nil {
		t.Fatal("file source without kubeconfig should fail")
	}
	if _, err := newCredentialProvider(Config{KubeconfigSource: KubeconfigSourceTokenRequest}); err == nil {
		t.Fatal("tokenrequest source without API server should fail")
	}
	if _, err := newCredentialProvider(Config{KubeconfigSource: "bogus"}); err == nil {
		t.Fatal("invalid source should fail")
	}
}

func TestParseAudiences(t *testing.T) {
	got := ParseAudiences("a, b,,c")
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("audiences = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("audiences = %v, want %v", got, want)
		}
	}
	if got := ParseAudiences("  "); got != nil {
		t.Fatalf("empty audiences = %v, want nil", got)
	}
}

func newTestTokenProvider(t *testing.T, apiServer string, now func() time.Time) *tokenCredentialProvider {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := newTokenCredentialProvider("https://192.0.2.10:6443", TokenRequestConfig{
		InClusterAPIServer: apiServer,
		TokenFile:          tokenFile,
		Namespace:          "ns-a",
		ServiceAccount:     "cred-a",
		Audiences:          []string{"api"},
		Expiration:         time.Hour,
		RefreshBefore:      10 * time.Minute,
		Now:                now,
	})
	if err != nil {
		t.Fatalf("newTokenCredentialProvider: %v", err)
	}
	return p
}

func TestRefreshDeadline(t *testing.T) {
	now := time.Now()
	if got := refreshDeadline(now, now.Add(time.Hour), 10*time.Minute); !got.Equal(now.Add(50 * time.Minute)) {
		t.Fatalf("refresh deadline = %s, want %s", got, now.Add(50*time.Minute))
	}
	// A server-capped token shorter than the requested refresh window falls
	// back to half of the actual remaining lifetime.
	if got := refreshDeadline(now, now.Add(5*time.Minute), 30*time.Minute); !got.Equal(now.Add(150 * time.Second)) {
		t.Fatalf("capped refresh deadline = %s, want %s", got, now.Add(150*time.Second))
	}
}
