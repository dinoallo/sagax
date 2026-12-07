// Package client implements the mTLS client used by sagax-agent and the
// sagax CLI. An opt-in insecure mode allows a plaintext http:// broker for
// testing; it never weakens certificate verification for https:// URLs.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

// Config configures the mTLS client.
type Config struct {
	BaseURL    string
	CAFile     string
	CertFile   string
	KeyFile    string
	ServerName string
	Timeout    time.Duration
	// Insecure allows a plaintext http:// broker URL without client
	// certificates. Testing only. https:// URLs always use mTLS.
	Insecure bool
}

// Client is an HTTP/2 mTLS client for sagaxd, or a plaintext HTTP/1.1 client
// when insecure mode is enabled for an http:// broker URL.
type Client struct {
	base *url.URL
	http *http.Client
}

// New builds a client with TLS 1.3 and HTTP/2 connection reuse.
func New(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("broker URL is required")
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse broker URL: %w", err)
	}
	// Plaintext is only reachable through the explicit insecure opt-in.
	plaintext := cfg.Insecure && base.Scheme == "http"
	if base.Scheme != "https" && !plaintext {
		if base.Scheme == "http" {
			return nil, fmt.Errorf("broker URL must use https (http:// requires insecure mode)")
		}
		return nil, fmt.Errorf("broker URL must use https")
	}
	if base.Path == "" {
		base.Path = "/"
	}
	base.RawQuery = ""
	base.Fragment = ""
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	transport := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
	}
	if !plaintext {
		tlsCfg, err := loadTLSConfig(cfg, base.Hostname())
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = tlsCfg
	}
	return &Client{
		base: base,
		http: &http.Client{Transport: transport, Timeout: cfg.Timeout},
	}, nil
}

// loadTLSConfig builds the TLS 1.3 client configuration with mutual TLS.
func loadTLSConfig(cfg Config, hostname string) (*tls.Config, error) {
	if cfg.CAFile == "" || cfg.CertFile == "" || cfg.KeyFile == "" {
		return nil, fmt.Errorf("CA, client certificate, and client key are required")
	}
	caPEM, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificates found in %s", cfg.CAFile)
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load client key pair: %w", err)
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		ServerName:   cfg.ServerName,
	}
	if tlsCfg.ServerName == "" {
		tlsCfg.ServerName = hostname
	}
	return tlsCfg, nil
}

// RoundTrip executes a request through the shared HTTP/2 transport. It is
// primarily useful for tests that assert the negotiated protocol.
func (c *Client) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.http.Do(req)
}

func (c *Client) url(path string) string {
	return strings.TrimRight(c.base.String(), "/") + path
}

// List calls GET /v1/clusters.
func (c *Client) List(ctx context.Context) ([]api.Cluster, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(api.PathClusters), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, wrapTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, readAPIError(resp)
	}
	var out []api.Cluster
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode cluster list: %w", err)
	}
	if out == nil {
		out = []api.Cluster{}
	}
	return out, nil
}

// Credentials calls GET /v1/clusters/{name}/credentials.
func (c *Client) Credentials(ctx context.Context, name string) (*api.Credentials, error) {
	if name == "" || strings.ContainsAny(name, "/?#") {
		return nil, fmt.Errorf("invalid cluster name")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(strings.TrimRight(api.PathClusters, "/")+"/"+name+api.PathSuffix), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, wrapTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, readAPIError(resp)
	}
	var out api.Credentials
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode credentials: %w", err)
	}
	return &out, nil
}

// Heartbeat calls POST /v1/agents/heartbeat.
func (c *Client) Heartbeat(ctx context.Context, hb api.HeartbeatRequest) error {
	body, err := json.Marshal(hb)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(api.PathHeartbeat), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return wrapTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return readAPIError(resp)
}

// APIError is returned for non-2xx responses. Raw preserves the response body
// for diagnostics.
type APIError struct {
	StatusCode      int        `json:"-"`
	Code            string     `json:"error"`
	ClusterName     string     `json:"cluster_name,omitempty"`
	Status          string     `json:"status,omitempty"`
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
	Message         string     `json:"message"`
	HealthyClusters []string   `json:"healthy_clusters"`
	Raw             []byte     `json:"-"`
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("sagaxd returned %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("sagaxd returned %d", e.StatusCode)
}

// IsNotFound reports whether err is a 404 API error.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound
}

// IsUnavailable reports whether err is a 409 API error.
func IsUnavailable(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusConflict
}

func readAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	ae := &APIError{StatusCode: resp.StatusCode, Raw: raw, HealthyClusters: []string{}}
	if len(raw) > 0 {
		var decoded APIError
		if err := json.Unmarshal(raw, &decoded); err == nil {
			decoded.StatusCode = resp.StatusCode
			decoded.Raw = raw
			if decoded.HealthyClusters == nil {
				decoded.HealthyClusters = []string{}
			}
			return &decoded
		}
		ae.Message = strings.TrimSpace(string(raw))
	}
	return ae
}

func wrapTransportError(err error) error {
	return fmt.Errorf("broker request failed: %w", err)
}
