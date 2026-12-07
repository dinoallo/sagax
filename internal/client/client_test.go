package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

func TestNewRejectsHTTPWithoutInsecure(t *testing.T) {
	_, err := New(Config{BaseURL: "http://127.0.0.1:8443"})
	if err == nil || !strings.Contains(err.Error(), "broker URL must use https") {
		t.Fatalf("expected https error, got %v", err)
	}
}

func TestNewInsecureHTTPNeedsNoCertificates(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:8443", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Transport.(*http.Transport).TLSClientConfig != nil {
		t.Fatal("plaintext client must not configure TLS")
	}
}

func TestNewInsecureKeepsTLSForHTTPS(t *testing.T) {
	// insecure only unlocks http://; it never weakens certificate checks.
	_, err := New(Config{BaseURL: "https://127.0.0.1:8443", Insecure: true})
	if err == nil || !strings.Contains(err.Error(), "CA, client certificate, and client key are required") {
		t.Fatalf("expected certificate error, got %v", err)
	}
	_, err = New(Config{BaseURL: "ftp://127.0.0.1:8443", Insecure: true})
	if err == nil || !strings.Contains(err.Error(), "broker URL must use https") {
		t.Fatalf("expected scheme error, got %v", err)
	}
}

func TestInsecurePlaintextRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PathClusters {
			http.NotFound(w, r)
			return
		}
		if r.TLS != nil {
			t.Error("plaintext stub received a TLS connection")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Insecure: true, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	clusters, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("list over plaintext: %v", err)
	}
	if len(clusters) != 0 {
		t.Fatalf("unexpected clusters: %+v", clusters)
	}
}
