// Package agent implements the cluster-side heartbeat reporter.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
)

// DefaultResendInterval is how often the agent re-sends the full kubeconfig
// even when it has not changed.
const DefaultResendInterval = 5 * time.Minute

// Config is the agent configuration, normally supplied by environment
// variables in the Deployment.
type Config struct {
	BrokerURL        string
	ClusterName      string
	ClusterUID       string
	APIServer        string
	Namespace        string
	Kubeconfig       string
	KubeconfigSource string
	TokenRequest     TokenRequestConfig
	CAFile           string
	CertFile         string
	KeyFile          string
	ServerName       string
	// Insecure allows a plaintext http:// BrokerURL without a client
	// certificate. Testing only. https:// brokers always use mTLS.
	Insecure bool
	// ResendInterval re-sends the full kubeconfig at least this often even
	// when unchanged, so a broker that lost its state (for example a restart
	// without persistence) recovers without an agent restart.
	// Defaults to DefaultResendInterval.
	ResendInterval time.Duration
	Interval       time.Duration
	Timeout        time.Duration
	Labels         map[string]string
	Summary        string
	Capabilities   []string
	Once           bool
	// SSHOnly runs the agent as an SSH target reporter. It does not load or
	// mint a kubeconfig, so it can run as a DaemonSet on every node or directly
	// on a standalone VM/host (when ClusterName is empty).
	SSHOnly bool
	// SSHHosts lists the SSH targets reported with each heartbeat.
	SSHHosts []SSHHost
	// HostGroup prefixes standalone SSH target names as <group>/<node> when
	// ClusterName is empty.
	HostGroup string
	// SSHInterface optionally pins the network interface used for automatic
	// host IP detection.
	SSHInterface string
	// IdentityDir stores enrolled agent credentials (ca.crt, agent.crt,
	// agent.key) and enables automatic mTLS certificate renewal.
	IdentityDir string
	// EnrollToken is a one-time or multi-use agent enrollment token.
	EnrollToken string
	// EnrollTokenFile reads the enrollment token from a file on disk.
	EnrollTokenFile string
	// EnrollAuthMethod selects enrollment auth: auto (default), token, or kubernetes.
	EnrollAuthMethod string
	// CAPin verifies the broker's CA certificate by SHA-256 fingerprint on
	// initial enrollment when no CA file is provided (useful with Kubernetes
	// ServiceAccount tokens, which do not embed a CA pin).
	CAPin string
	// EnrollSubject overrides the CSR CommonName sent during agent enrollment.
	EnrollSubject string
	// SSHUserCAOut writes the broker's SSH user CA public key returned during
	// enrollment to this path (for example /etc/ssh/sagax_user_ca.pub).
	SSHUserCAOut string
}

// Run reports immediately, then on every interval until ctx is cancelled.
func Run(ctx context.Context, cfg Config, logger *log.Logger) error {
	standalone := cfg.SSHOnly && strings.TrimSpace(cfg.ClusterName) == ""
	if standalone {
		if strings.TrimSpace(cfg.ClusterUID) != "" {
			return fmt.Errorf("cluster uid cannot be set without cluster name")
		}
	} else if cfg.ClusterName == "" || cfg.ClusterUID == "" {
		return fmt.Errorf("cluster name and cluster uid are required")
	}
	if cfg.BrokerURL == "" {
		return fmt.Errorf("broker URL is required")
	}
	useEnrollment := strings.TrimSpace(cfg.IdentityDir) != "" ||
		strings.TrimSpace(cfg.EnrollToken) != "" ||
		strings.TrimSpace(cfg.EnrollTokenFile) != ""
	if !cfg.Insecure && !useEnrollment && (cfg.CAFile == "" || cfg.CertFile == "" || cfg.KeyFile == "") {
		return fmt.Errorf("broker CA, certificate, and key are required (or configure --identity-dir with --enroll-token)")
	}
	source := strings.TrimSpace(cfg.KubeconfigSource)
	if source == "" {
		source = KubeconfigSourceFile
	}
	cfg.KubeconfigSource = source
	if cfg.APIServer == "" && source == KubeconfigSourceTokenRequest && !cfg.SSHOnly {
		return fmt.Errorf("external API server is required when --kubeconfig-source=%s", KubeconfigSourceTokenRequest)
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.ResendInterval <= 0 {
		cfg.ResendInterval = DefaultResendInterval
	}
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags|log.LUTC)
	}
	var provider credentialProvider
	if cfg.SSHOnly {
		if len(cfg.SSHHosts) == 0 {
			// A single target configured entirely through SSH_* environment
			// variables (or auto-detected in standalone mode).
			cfg.SSHHosts = []SSHHost{{}}
		}
		if standalone {
			logger.Printf("standalone ssh-only mode with %d target(s)", len(cfg.SSHHosts))
		} else {
			logger.Printf("ssh-only mode with %d target(s)", len(cfg.SSHHosts))
		}
	} else {
		var err error
		provider, err = newCredentialProvider(cfg)
		if err != nil {
			return err
		}
		logger.Printf("credential source=%s", source)
	}
	if cfg.Insecure && strings.HasPrefix(strings.ToLower(cfg.BrokerURL), "http://") {
		logger.Printf("WARNING: insecure plaintext connection to broker %s (no TLS, no client authentication); testing only", cfg.BrokerURL)
	}

	caFile, certFile, keyFile := cfg.CAFile, cfg.CertFile, cfg.KeyFile
	var idMgr *identityManager
	if !cfg.Insecure && useEnrollment {
		defaultSubj := cfg.ClusterName
		if standalone {
			defaultSubj = defaultStandaloneSubject(cfg)
		}
		idMgr = newIdentityManager(cfg, defaultSubj, logger)
		var err error
		caFile, certFile, keyFile, err = idMgr.ensure(ctx)
		if err != nil {
			return err
		}
	}
	buildClient := func() (*brokerclient.Client, error) {
		return brokerclient.New(brokerclient.Config{
			BaseURL:    cfg.BrokerURL,
			CAFile:     caFile,
			CertFile:   certFile,
			KeyFile:    keyFile,
			ServerName: cfg.ServerName,
			Timeout:    cfg.Timeout,
			Insecure:   cfg.Insecure,
		})
	}
	client, err := buildClient()
	if err != nil {
		return err
	}
	if len(cfg.Capabilities) == 0 {
		if cfg.SSHOnly {
			cfg.Capabilities = []string{api.CapabilitySSH}
		} else {
			cfg.Capabilities = []string{api.CapabilityK8sAdmin}
		}
	}

	var (
		lastHash     string
		lastFullSend time.Time // zero until the first heartbeat that carried the kubeconfig
	)
	send := func() error {
		if idMgr != nil {
			renewed, err := idMgr.maybeRenew(ctx)
			if err != nil {
				logger.Printf("warning: certificate renewal failed: %v", err)
			} else if renewed {
				caPath, certPath, keyPath := idMgr.paths()
				caFile = idMgr.effectiveCAFile(caPath)
				certFile = certPath
				keyFile = keyPath
				if refreshed, err := buildClient(); err == nil {
					client = refreshed
				} else {
					logger.Printf("warning: reload TLS client after renewal: %v", err)
				}
			}
		}
		var kubeconfig string
		if provider != nil {
			var err error
			kubeconfig, err = provider.Kubeconfig(ctx)
			if err != nil {
				logger.Printf("warning: load kubeconfig: %v", err)
			}
		}
		now := time.Now()
		include := false
		if provider != nil {
			// Carry the kubeconfig on the first heartbeat (lastFullSend is
			// zero), whenever it changed, and periodically even when it did
			// not. The broker keeps the last kubeconfig it saw, but it can lose
			// that state on restart; the periodic resend makes that recover.
			sum := sha256.Sum256([]byte(kubeconfig))
			hash := hex.EncodeToString(sum[:])
			include = hash != lastHash || now.Sub(lastFullSend) >= cfg.ResendInterval
			if include {
				lastHash = hash
				lastFullSend = now
			}
		}
		var req api.HeartbeatRequest
		if standalone {
			req = api.HeartbeatRequest{
				Capabilities: cfg.Capabilities,
				ReportedAt:   now.UTC(),
			}
		} else {
			req = api.HeartbeatRequest{
				ClusterName:  cfg.ClusterName,
				ClusterUID:   cfg.ClusterUID,
				APIServer:    cfg.APIServer,
				Namespace:    cfg.Namespace,
				Labels:       cfg.Labels,
				Summary:      cfg.Summary,
				Capabilities: cfg.Capabilities,
				ReportedAt:   now.UTC(),
			}
		}
		if include {
			req.Kubeconfig = kubeconfig
		}
		if cfg.SSHOnly || len(cfg.SSHHosts) > 0 {
			var defaultLabels map[string]string
			if standalone {
				defaultLabels = cfg.Labels
			}
			req.SSHTargets = resolveSSHHostsWithOptions(sshResolveOptions{
				ClusterName:   cfg.ClusterName,
				HostGroup:     cfg.HostGroup,
				BrokerURL:     cfg.BrokerURL,
				Interface:     cfg.SSHInterface,
				AutoHostIP:    standalone,
				DefaultLabels: defaultLabels,
			}, cfg.SSHHosts, logger)
			if standalone && len(req.SSHTargets) == 0 {
				return fmt.Errorf("standalone ssh-only mode resolved no valid SSH targets")
			}
		}
		err := client.Heartbeat(ctx, req)
		if err != nil && idMgr != nil {
			var ae *brokerclient.APIError
			if errors.As(err, &ae) && ae.StatusCode == http.StatusUnauthorized {
				if renewed, rerr := idMgr.forceRenew(ctx); rerr == nil && renewed {
					caPath, certPath, keyPath := idMgr.paths()
					caFile = idMgr.effectiveCAFile(caPath)
					certFile = certPath
					keyFile = keyPath
					if refreshed, berr := buildClient(); berr == nil {
						client = refreshed
						err = client.Heartbeat(ctx, req)
					}
				}
			}
		}
		if err != nil {
			return err
		}
		if standalone {
			logger.Printf("heartbeat sent standalone ssh_targets=%d", len(req.SSHTargets))
		} else {
			logger.Printf("heartbeat sent cluster=%s uid=%s kubeconfig=%t ssh_targets=%d", cfg.ClusterName, cfg.ClusterUID, include, len(req.SSHTargets))
		}
		return nil
	}

	if err := send(); err != nil {
		if cfg.Once {
			return err
		}
		logger.Printf("warning: initial heartbeat failed: %v", err)
	}
	if cfg.Once {
		return nil
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := send(); err != nil {
				logger.Printf("warning: heartbeat failed: %v", err)
			}
		}
	}
}

func readKubeconfig(path, apiServer string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	kc := string(data)
	if apiServer != "" {
		kc = rewriteKubeconfigServer(kc, apiServer)
	}
	return kc, nil
}

// rewriteKubeconfigServer points the kubeconfig at an externally reachable API
// server. It handles both YAML-style and JSON-style kubeconfigs.
func rewriteKubeconfigServer(kc, apiServer string) string {
	trimmed := strings.TrimSpace(kc)
	if strings.HasPrefix(trimmed, "{") {
		var doc map[string]any
		if err := json.Unmarshal([]byte(kc), &doc); err == nil {
			if clusters, ok := doc["clusters"].([]any); ok {
				changed := false
				for _, item := range clusters {
					entry, ok := item.(map[string]any)
					if !ok {
						continue
					}
					cluster, ok := entry["cluster"].(map[string]any)
					if !ok {
						continue
					}
					cluster["server"] = apiServer
					changed = true
				}
				if changed {
					if out, err := json.MarshalIndent(doc, "", "  "); err == nil {
						return string(out) + "\n"
					}
				}
			}
		}
	}
	lines := strings.Split(kc, "\n")
	for i, line := range lines {
		trimmedLine := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmedLine, "server:") {
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		lines[i] = indent + "server: " + apiServer
	}
	return strings.Join(lines, "\n")
}

// ParseLabels accepts either a JSON object or key=value,key=value.
func ParseLabels(value string) (map[string]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if strings.HasPrefix(value, "{") {
		out := map[string]string{}
		if err := json.Unmarshal([]byte(value), &out); err != nil {
			return nil, fmt.Errorf("parse labels JSON: %w", err)
		}
		return out, nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		key, val, found := strings.Cut(pair, "=")
		if !found || strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("invalid label %q; expected key=value", pair)
		}
		out[strings.TrimSpace(key)] = strings.TrimSpace(val)
	}
	return out, nil
}

// ParseCapabilities parses a comma-separated capability list.
func ParseCapabilities(value string) []string {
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
