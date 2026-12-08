package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// KubeconfigSourceFile reads a pre-provisioned kubeconfig from disk.
	KubeconfigSourceFile = "file"
	// KubeconfigSourceTokenRequest mints a short-lived service account token
	// through the Kubernetes TokenRequest API and builds a kubeconfig from it.
	KubeconfigSourceTokenRequest = "tokenrequest"

	// DefaultSATokenFile is the projected service account token mounted into
	// every pod by default.
	DefaultSATokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	// DefaultSACAFile is the cluster CA trusted by the pod.
	DefaultSACAFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	// DefaultSANamespaceFile contains the pod namespace.
	DefaultSANamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	// DefaultTokenServiceAccount is the default credential identity.
	DefaultTokenServiceAccount = "sagax-agent-credential"

	defaultTokenExpiration = time.Hour
	minTokenExpiration     = 10 * time.Minute
)

// TokenRequestConfig configures in-cluster credential minting. The agent uses
// its own projected service account token to call the TokenRequest API for a
// dedicated credential service account; the resulting short-lived token is
// embedded in the kubeconfig sent to the broker.
type TokenRequestConfig struct {
	// InClusterAPIServer is the API server used for the TokenRequest call. It
	// defaults to KUBERNETES_SERVICE_HOST/PORT, then kubernetes.default.svc.
	InClusterAPIServer string
	// ExternalAPIServer is written into the generated kubeconfig and must be
	// reachable by CLI users outside the cluster.
	ExternalAPIServer string
	TokenFile         string
	CAFile            string
	NamespaceFile     string
	Namespace         string
	ServiceAccount    string
	Audiences         []string
	Expiration        time.Duration
	RefreshBefore     time.Duration
	ClusterName       string
	UserName          string
	ContextName       string
	ContextNamespace  string
	Timeout           time.Duration
	Logger            *log.Logger
	// Client overrides the HTTP client, primarily for tests.
	Client *http.Client
	// Now overrides the clock, primarily for tests.
	Now func() time.Time
}

type credentialProvider interface {
	Kubeconfig(ctx context.Context) (string, error)
}

type fileCredentialProvider struct {
	path      string
	apiServer string
}

func (p fileCredentialProvider) Kubeconfig(context.Context) (string, error) {
	return readKubeconfig(p.path, p.apiServer)
}

type tokenCredentialProvider struct {
	cfg    TokenRequestConfig
	client *http.Client
	caPEM  string

	mu         sync.Mutex
	token      string
	expiration time.Time
	refreshAt  time.Time
}

type tokenRequestSpec struct {
	Audiences         []string `json:"audiences,omitempty"`
	ExpirationSeconds int64    `json:"expirationSeconds"`
}

type tokenRequest struct {
	APIVersion string           `json:"apiVersion"`
	Kind       string           `json:"kind"`
	Spec       tokenRequestSpec `json:"spec"`
}

type tokenRequestStatus struct {
	Token               string    `json:"token"`
	ExpirationTimestamp time.Time `json:"expirationTimestamp"`
}

type tokenRequestResponse struct {
	Status tokenRequestStatus `json:"status"`
}

// newCredentialProvider builds the configured kubeconfig source.
func newCredentialProvider(cfg Config) (credentialProvider, error) {
	switch strings.TrimSpace(cfg.KubeconfigSource) {
	case "", KubeconfigSourceFile:
		if cfg.Kubeconfig == "" {
			return nil, fmt.Errorf("kubeconfig is required when --kubeconfig-source=%s", KubeconfigSourceFile)
		}
		return fileCredentialProvider{path: cfg.Kubeconfig, apiServer: cfg.APIServer}, nil
	case KubeconfigSourceTokenRequest:
		return newTokenCredentialProvider(cfg.APIServer, cfg.TokenRequest)
	default:
		return nil, fmt.Errorf("invalid kubeconfig source %q; expected %q or %q", cfg.KubeconfigSource, KubeconfigSourceFile, KubeconfigSourceTokenRequest)
	}
}

func newTokenCredentialProvider(externalAPIServer string, cfg TokenRequestConfig) (*tokenCredentialProvider, error) {
	externalAPIServer = strings.TrimSpace(externalAPIServer)
	if externalAPIServer == "" {
		return nil, fmt.Errorf("external API server is required when --kubeconfig-source=%s", KubeconfigSourceTokenRequest)
	}
	if strings.Contains(externalAPIServer, "kubernetes.default.svc") {
		return nil, fmt.Errorf("external API server must be reachable from outside the cluster, not kubernetes.default.svc")
	}
	externalURL, err := parseHTTPURL(externalAPIServer)
	if err != nil {
		return nil, fmt.Errorf("external API server: %w", err)
	}
	if externalURL.Scheme != "https" {
		return nil, fmt.Errorf("external API server must use https so the service account token is not sent in plaintext")
	}
	cfg.ExternalAPIServer = externalAPIServer
	if cfg.ServiceAccount == "" {
		cfg.ServiceAccount = DefaultTokenServiceAccount
	}
	if cfg.Expiration <= 0 {
		cfg.Expiration = defaultTokenExpiration
	}
	if cfg.Expiration < minTokenExpiration {
		return nil, fmt.Errorf("token expiration %s is below the Kubernetes minimum of %s", cfg.Expiration, minTokenExpiration)
	}
	if cfg.RefreshBefore <= 0 {
		cfg.RefreshBefore = cfg.Expiration / 2
	}
	if cfg.RefreshBefore >= cfg.Expiration {
		return nil, fmt.Errorf("token refresh-before (%s) must be less than token expiration (%s)", cfg.RefreshBefore, cfg.Expiration)
	}
	if cfg.TokenFile == "" {
		cfg.TokenFile = DefaultSATokenFile
	}
	if cfg.CAFile == "" {
		cfg.CAFile = DefaultSACAFile
	}
	if cfg.NamespaceFile == "" {
		cfg.NamespaceFile = DefaultSANamespaceFile
	}
	if cfg.ClusterName == "" {
		cfg.ClusterName = "kubernetes"
	}
	if cfg.UserName == "" {
		cfg.UserName = "sagax-agent"
	}
	if cfg.ContextName == "" {
		cfg.ContextName = "sagax-agent"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stderr, "", log.LstdFlags|log.LUTC)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.InClusterAPIServer == "" {
		cfg.InClusterAPIServer = inClusterAPIServerFromEnv()
	}
	cfg.InClusterAPIServer = strings.TrimSpace(cfg.InClusterAPIServer)
	if _, err := parseHTTPURL(cfg.InClusterAPIServer); err != nil {
		return nil, fmt.Errorf("in-cluster API server: %w", err)
	}
	if cfg.Namespace == "" {
		data, err := os.ReadFile(cfg.NamespaceFile)
		if err != nil {
			return nil, fmt.Errorf("read namespace file %s: %w", cfg.NamespaceFile, err)
		}
		cfg.Namespace = strings.TrimSpace(string(data))
	}
	if cfg.Namespace == "" {
		return nil, fmt.Errorf("token service account namespace is empty; set --token-namespace")
	}

	var caPEM string
	client := cfg.Client
	if client == nil {
		var err error
		client, err = buildHTTPClient(cfg.InClusterAPIServer, cfg.CAFile, cfg.Timeout)
		if err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(strings.ToLower(cfg.InClusterAPIServer), "https://") {
		data, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read cluster CA file %s: %w", cfg.CAFile, err)
		}
		caPEM = string(data)
	}
	return &tokenCredentialProvider{cfg: cfg, client: client, caPEM: caPEM}, nil
}

func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%q is not a valid URL: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q must be an http(s) URL with a host", raw)
	}
	return u, nil
}

func inClusterAPIServerFromEnv() string {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return "https://kubernetes.default.svc"
	}
	if port == "" {
		return "https://" + host
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return "https://" + host + ":" + port
}

func buildHTTPClient(apiServer, caFile string, timeout time.Duration) (*http.Client, error) {
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	if strings.HasPrefix(strings.ToLower(apiServer), "https://") {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read cluster CA file %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no certificates found in cluster CA file %s", caFile)
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}

// Kubeconfig returns a kubeconfig containing a valid short-lived token.
func (p *tokenCredentialProvider) Kubeconfig(ctx context.Context) (string, error) {
	token, expiration, refreshed, err := p.currentToken(ctx)
	if err != nil {
		return "", err
	}
	if refreshed {
		p.cfg.Logger.Printf("minted service account token service_account=%s namespace=%s expires=%s",
			p.cfg.ServiceAccount, p.cfg.Namespace, expiration.Format(time.RFC3339))
	}
	return buildTokenKubeconfig(p.cfg.ExternalAPIServer, p.caPEM, token, p.cfg.ClusterName, p.cfg.UserName, p.cfg.ContextName, p.cfg.ContextNamespace), nil
}

func (p *tokenCredentialProvider) currentToken(ctx context.Context) (token string, expiration time.Time, refreshed bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.cfg.Now()
	if p.token != "" && now.Before(p.refreshAt) {
		return p.token, p.expiration, false, nil
	}
	token, expiration, err = p.request(ctx)
	if err != nil {
		if p.token != "" && now.Before(p.expiration) {
			p.cfg.Logger.Printf("warning: token refresh failed, reusing cached token until %s: %v",
				p.expiration.Format(time.RFC3339), err)
			return p.token, p.expiration, false, nil
		}
		return "", time.Time{}, false, err
	}
	p.token = token
	p.expiration = expiration
	p.refreshAt = refreshDeadline(now, expiration, p.cfg.RefreshBefore)
	return token, expiration, true, nil
}

func (p *tokenCredentialProvider) request(ctx context.Context) (string, time.Time, error) {
	saToken, err := os.ReadFile(p.cfg.TokenFile)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read service account token: %w", err)
	}
	saToken = bytes.TrimSpace(saToken)
	if len(saToken) == 0 {
		return "", time.Time{}, fmt.Errorf("service account token file %s is empty", p.cfg.TokenFile)
	}
	body, err := json.Marshal(tokenRequest{
		APIVersion: "authentication.k8s.io/v1",
		Kind:       "TokenRequest",
		Spec: tokenRequestSpec{
			Audiences:         p.cfg.Audiences,
			ExpirationSeconds: int64(p.cfg.Expiration / time.Second),
		},
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("encode TokenRequest: %w", err)
	}
	endpoint := strings.TrimSuffix(p.cfg.InClusterAPIServer, "/") +
		"/api/v1/namespaces/" + url.PathEscape(p.cfg.Namespace) +
		"/serviceaccounts/" + url.PathEscape(p.cfg.ServiceAccount) + "/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("build TokenRequest: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(saToken))

	resp, err := p.client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("call TokenRequest API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read TokenRequest response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("TokenRequest API returned %s: %s", resp.Status, statusMessage(data))
	}
	var out tokenRequestResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("decode TokenRequest response: %w", err)
	}
	if out.Status.Token == "" {
		return "", time.Time{}, fmt.Errorf("TokenRequest response has no token")
	}
	expiration := out.Status.ExpirationTimestamp
	if expiration.IsZero() {
		expiration = p.cfg.Now().Add(p.cfg.Expiration)
	}
	return out.Status.Token, expiration, nil
}

// refreshDeadline returns when a token should be replaced. If the server
// returns a shorter lifetime than requested, it falls back to half of the
// remaining lifetime instead of refreshing on every heartbeat.
func refreshDeadline(now, expiration time.Time, before time.Duration) time.Time {
	deadline := expiration.Add(-before)
	if deadline.After(now) {
		return deadline
	}
	return now.Add(expiration.Sub(now) / 2)
}

func statusMessage(data []byte) string {
	var st struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(data, &st); err == nil && st.Message != "" {
		return st.Message
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "no response body"
	}
	if len(text) > 512 {
		text = text[:512]
	}
	return text
}

// buildTokenKubeconfig emits a YAML kubeconfig that points at the externally
// reachable API server and authenticates with the minted service account token.
func buildTokenKubeconfig(externalServer, caPEM, token, clusterName, userName, contextName, namespace string) string {
	caData := base64.StdEncoding.EncodeToString([]byte(caPEM))
	namespaceLine := ""
	if namespace != "" {
		namespaceLine = fmt.Sprintf("\n    namespace: %q", namespace)
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %q
  cluster:
    server: %s
    certificate-authority-data: %s
users:
- name: %q
  user:
    token: %q
contexts:
- name: %q
  context:
    cluster: %q
    user: %q%s
current-context: %q
`, clusterName, externalServer, caData, userName, token, contextName, clusterName, userName, namespaceLine, contextName)
}

// ParseAudiences parses a comma-separated TokenRequest audience list.
func ParseAudiences(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
