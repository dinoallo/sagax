// Package client implements the mTLS client used by sagax-agent and the
// sagax CLI. An opt-in insecure mode allows a plaintext http:// broker for
// testing; it never weakens certificate verification for https:// URLs.
package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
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
	// AllowNoClientCert permits an HTTPS client with no client certificate.
	// It is only used for POST /v1/enroll, which authenticates with a
	// one-time token instead of mTLS.
	AllowNoClientCert bool
	// CAPin is the SHA-256 of the CA certificate that must have signed the
	// broker server certificate. It lets the first enrollment connection
	// verify the broker without a CA file on disk.
	CAPin []byte
}

// ErrCredentialsRequired is returned when an https:// broker URL is used
// without a client identity. The CLI maps it to the "not authenticated" exit
// code so agents can ask for an enrollment token instead of retrying.
var ErrCredentialsRequired = errors.New("CA, client certificate, and client key are required")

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

// loadTLSConfig builds the TLS 1.3 client configuration. Mutual TLS is the
// default; enrollment may omit the client certificate and may instead pin the
// broker CA through a hash embedded in the enrollment token.
func loadTLSConfig(cfg Config, hostname string) (*tls.Config, error) {
	hasClientCert := cfg.CertFile != "" || cfg.KeyFile != ""
	switch {
	case cfg.CertFile != "" && cfg.KeyFile == "":
		return nil, fmt.Errorf("client key is required when a client certificate is set")
	case cfg.CertFile == "" && cfg.KeyFile != "":
		return nil, fmt.Errorf("client certificate is required when a client key is set")
	case !hasClientCert && !cfg.AllowNoClientCert:
		return nil, ErrCredentialsRequired
	}
	if cfg.CAFile == "" && len(cfg.CAPin) == 0 && !cfg.AllowNoClientCert {
		return nil, fmt.Errorf("a CA bundle or a pinned enrollment token is required")
	}
	serverName := cfg.ServerName
	if serverName == "" {
		serverName = hostname
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"h2", "http/1.1"},
		ServerName: serverName,
	}
	if len(cfg.CAPin) > 0 {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // VerifyPeerCertificate enforces the pin and the chain.
		tlsCfg.VerifyPeerCertificate = pinnedVerifier(cfg.CAPin, serverName)
	} else {
		caPEM, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no certificates found in %s", cfg.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	if hasClientCert {
		cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client key pair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	return tlsCfg, nil
}

// pinnedVerifier trusts exactly the certificate whose SHA-256 matches pin and
// verifies that the peer leaf chains to it for the requested server name.
func pinnedVerifier(pin []byte, serverName string) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return fmt.Errorf("broker presented no certificate")
		}
		certs := make([]*x509.Certificate, 0, len(rawCerts))
		for _, raw := range rawCerts {
			cert, err := x509.ParseCertificate(raw)
			if err != nil {
				return fmt.Errorf("parse broker certificate: %w", err)
			}
			certs = append(certs, cert)
		}
		roots := x509.NewCertPool()
		intermediates := x509.NewCertPool()
		pinned := false
		for _, cert := range certs {
			sum := sha256.Sum256(cert.Raw)
			if subtle.ConstantTimeCompare(sum[:], pin) == 1 {
				roots.AddCert(cert)
				pinned = true
			} else {
				intermediates.AddCert(cert)
			}
		}
		if !pinned {
			return fmt.Errorf("broker CA does not match the fingerprint in the enrollment token")
		}
		if _, err := certs[0].Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			DNSName:       serverName,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			return fmt.Errorf("verify broker certificate: %w", err)
		}
		return nil
	}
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

// SSHTargets calls GET /v1/ssh/targets.
func (c *Client) SSHTargets(ctx context.Context) ([]api.SSHTarget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(api.PathSSHTargets), nil)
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
	var out []api.SSHTarget
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode SSH target list: %w", err)
	}
	if out == nil {
		out = []api.SSHTarget{}
	}
	return out, nil
}

// SignSSH calls POST /v1/ssh/sign.
func (c *Client) SignSSH(ctx context.Context, signReq api.SSHSignRequest) (*api.SSHSignResponse, error) {
	body, err := json.Marshal(signReq)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(api.PathSSHSign), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, wrapTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, readAPIError(resp)
	}
	var out api.SSHSignResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode SSH sign response: %w", err)
	}
	return &out, nil
}

// EnrollOptions configures a POST /v1/enroll request.
type EnrollOptions struct {
	// CSRPEM is the PEM-encoded certificate signing request.
	CSRPEM []byte
	// Token is the enrollment credential. Empty for renewal, where the
	// client certificate in the TLS handshake is the credential.
	Token string
	// Method selects the authentication header: "token",
	// "kubernetes", "mtls", or "expired-cert".
	Method string
	// RenewalCertificatePEM is an expired certificate sent in the request
	// body for tokenless renewal. It must not be presented as the TLS
	// client certificate: the handshake rejects expired certificates.
	RenewalCertificatePEM []byte
}

// Enroll calls POST /v1/enroll.
func (c *Client) Enroll(ctx context.Context, opts EnrollOptions) (*api.EnrollResponse, error) {
	body, err := json.Marshal(api.EnrollRequest{
		CSRPEM:                string(opts.CSRPEM),
		RenewalCertificatePEM: string(opts.RenewalCertificatePEM),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(api.PathEnroll), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	switch opts.Method {
	case "token":
		req.Header.Set("X-Sagax-Enroll-Token", opts.Token)
	case "kubernetes":
		req.Header.Set("Authorization", "Bearer "+opts.Token)
	case "mtls":
		// The client certificate is the credential.
	case "expired-cert":
		// The expired certificate in the request body is the credential.
	default:
		return nil, fmt.Errorf("unknown enrollment method %q", opts.Method)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, wrapTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, readAPIError(resp)
	}
	var out api.EnrollResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode enrollment response: %w", err)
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
	HealthyTargets  []string   `json:"healthy_targets,omitempty"`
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
