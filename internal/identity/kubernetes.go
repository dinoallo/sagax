package identity

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	defaultKubernetesCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	defaultKubernetesTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	tokenReviewPath            = "/apis/authentication.k8s.io/v1/tokenreviews"
)

// KubernetesConfig configures ServiceAccount token enrollment. When
// APIServer is empty the in-cluster environment and projected service
// account volume are used.
type KubernetesConfig struct {
	APIServer      string
	CAFile         string
	TokenFile      string
	Audience       string
	ServiceAccount string
	// AgentServiceAccount is an optional ServiceAccount username (for example
	// system:serviceaccount:sagax-system:sagax-agent-enroller) whose tokens
	// enroll agent certificates (OU=agent) instead of client certificates.
	AgentServiceAccount string
	// AgentSubjectPattern constrains the CSR common name for tokens minted by
	// AgentServiceAccount. Defaults to "*" (any valid non-empty common name).
	AgentSubjectPattern string
	Timeout             time.Duration
	// HTTPClient overrides the API server client, primarily for tests.
	HTTPClient *http.Client
}

// KubernetesAuthenticator validates Kubernetes ServiceAccount tokens through
// the TokenReview API.
type KubernetesAuthenticator struct {
	cfg    KubernetesConfig
	client *http.Client
}

// NewKubernetesAuthenticator builds an authenticator from in-cluster
// defaults or explicit settings.
func NewKubernetesAuthenticator(cfg KubernetesConfig) (*KubernetesAuthenticator, error) {
	if cfg.APIServer == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("the Kubernetes API server is not configured and KUBERNETES_SERVICE_HOST/PORT are unset")
		}
		cfg.APIServer = "https://" + net.JoinHostPort(host, port)
	} else if !strings.Contains(cfg.APIServer, "://") {
		cfg.APIServer = "https://" + cfg.APIServer
	}
	if cfg.CAFile == "" {
		cfg.CAFile = defaultKubernetesCAFile
	}
	if cfg.TokenFile == "" {
		cfg.TokenFile = defaultKubernetesTokenFile
	}
	cfg.ServiceAccount = strings.TrimSpace(cfg.ServiceAccount)
	cfg.AgentServiceAccount = strings.TrimSpace(cfg.AgentServiceAccount)
	cfg.AgentSubjectPattern = strings.TrimSpace(cfg.AgentSubjectPattern)
	if cfg.AgentServiceAccount != "" && cfg.ServiceAccount != "" && cfg.AgentServiceAccount == cfg.ServiceAccount {
		return nil, errors.New("Kubernetes client and agent enrollment ServiceAccounts must be distinct")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.HTTPClient != nil {
		return &KubernetesAuthenticator{cfg: cfg, client: cfg.HTTPClient}, nil
	}
	caPEM, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read Kubernetes CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificates found in %s", cfg.CAFile)
	}
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		ForceAttemptHTTP2: true,
	}
	return &KubernetesAuthenticator{
		cfg: cfg,
		client: &http.Client{
			Transport: &serviceAccountRoundTripper{tokenFile: cfg.TokenFile, base: transport},
			Timeout:   cfg.Timeout,
		},
	}, nil
}

type serviceAccountRoundTripper struct {
	tokenFile string
	base      http.RoundTripper
}

func (t *serviceAccountRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := os.ReadFile(t.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	clone.Header.Set("Content-Type", "application/json")
	return t.base.RoundTrip(clone)
}

type tokenReviewRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Token     string   `json:"token"`
		Audiences []string `json:"audiences,omitempty"`
	} `json:"spec"`
}

type tokenReviewResponse struct {
	Status struct {
		Authenticated bool `json:"authenticated"`
		User          struct {
			Username string   `json:"username"`
			UID      string   `json:"uid"`
			Groups   []string `json:"groups"`
		} `json:"user"`
		Audiences []string `json:"audiences"`
		Error     string   `json:"error"`
	} `json:"status"`
}

// Authenticate validates a ServiceAccount token through the API server.
func (k *KubernetesAuthenticator) Authenticate(ctx context.Context, token string) (*Identity, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("the Kubernetes token is empty")
	}
	var req tokenReviewRequest
	req.APIVersion = "authentication.k8s.io/v1"
	req.Kind = TokenReview
	req.Spec.Token = token
	if k.cfg.Audience != "" {
		req.Spec.Audiences = []string{k.cfg.Audience}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(k.cfg.APIServer, "/")+tokenReviewPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := k.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("call TokenReview: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read TokenReview response: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("the TokenReview API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out tokenReviewResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse TokenReview response: %w", err)
	}
	if out.Status.Error != "" {
		return nil, fmt.Errorf("TokenReview rejected the token: %s", out.Status.Error)
	}
	if !out.Status.Authenticated {
		return nil, errors.New("TokenReview did not authenticate the token")
	}
	if k.cfg.Audience != "" && !containsString(out.Status.Audiences, k.cfg.Audience) {
		return nil, fmt.Errorf("token is not valid for audience %q", k.cfg.Audience)
	}
	if k.cfg.AgentServiceAccount != "" && out.Status.User.Username == k.cfg.AgentServiceAccount {
		pattern := k.cfg.AgentSubjectPattern
		if pattern == "" {
			pattern = "*"
		}
		return &Identity{
			Subject: pattern,
			Name:    out.Status.User.Username,
			Role:    RoleAgent,
			Groups:  append([]string(nil), out.Status.User.Groups...),
			Method:  MethodKubernetes,
		}, nil
	}
	if k.cfg.ServiceAccount != "" && out.Status.User.Username != k.cfg.ServiceAccount {
		if k.cfg.AgentServiceAccount != "" {
			return nil, fmt.Errorf("token belongs to %q, expected %q or %q", out.Status.User.Username, k.cfg.ServiceAccount, k.cfg.AgentServiceAccount)
		}
		return nil, fmt.Errorf("token belongs to %q, expected %q", out.Status.User.Username, k.cfg.ServiceAccount)
	}
	return &Identity{
		Subject: out.Status.User.Username,
		Name:    out.Status.User.Username,
		Role:    RoleClient,
		Groups:  append([]string(nil), out.Status.User.Groups...),
		Method:  MethodKubernetes,
	}, nil
}

// TokenReview is the Kubernetes kind for the TokenReview API.
const TokenReview = "TokenReview"

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
