// Command sagax-agent reports cluster heartbeats and admin credentials to
// sagaxd over mTLS.
//
// Credentials come from one of two sources:
//
//   - --kubeconfig-source=file (default): read a pre-provisioned
//     cluster-admin kubeconfig from disk.
//   - --kubeconfig-source=tokenrequest: call the Kubernetes TokenRequest API
//     with the pod's own service account token and build a kubeconfig from the
//     returned short-lived token.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dinoallo/sagax/internal/agent"
	"github.com/dinoallo/sagax/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	logger := log.New(os.Stderr, "sagax-agent: ", log.LstdFlags|log.LUTC)
	var (
		brokerURL          = flag.String("broker-url", envString("BROKER_URL", ""), "sagaxd base URL")
		clusterName        = flag.String("cluster-name", envString("CLUSTER_NAME", ""), "human-readable cluster name")
		clusterUID         = flag.String("cluster-uid", envString("CLUSTER_UID", ""), "globally unique cluster UID")
		apiServer          = flag.String("api-server", envString("EXTERNAL_API_SERVER", ""), "externally reachable Kubernetes API server")
		namespace          = flag.String("namespace", envString("DEFAULT_NAMESPACE", "default"), "default namespace")
		kubeconfig         = flag.String("kubeconfig", envString("ADMIN_KUBECONFIG", ""), "path to a cluster-admin kubeconfig (file mode)")
		kubeconfigSource   = flag.String("kubeconfig-source", envString("KUBECONFIG_SOURCE", agent.KubeconfigSourceFile), "credential source: file or tokenrequest")
		caFile             = flag.String("ca", envString("CA_FILE", ""), "CA bundle")
		certFile           = flag.String("cert", envString("CERT_FILE", ""), "client certificate")
		keyFile            = flag.String("key", envString("KEY_FILE", ""), "client key")
		serverName         = flag.String("server-name", envString("TLS_SERVER_NAME", ""), "TLS server name override")
		insecure           = flag.Bool("insecure", envBool("INSECURE", false), "INSECURE: allow a plaintext http:// broker URL (testing only)")
		interval           = flag.Duration("interval", envDuration("HEARTBEAT_INTERVAL", 15*time.Second), "heartbeat interval")
		resendInterval     = flag.Duration("kubeconfig-resend-interval", envDuration("KUBECONFIG_RESEND_INTERVAL", agent.DefaultResendInterval), "re-send the full kubeconfig at least this often even when unchanged")
		timeout            = flag.Duration("timeout", envDuration("HEARTBEAT_TIMEOUT", 10*time.Second), "request timeout")
		labelsValue        = flag.String("labels", envString("LABELS", ""), "labels as JSON or key=value,key=value")
		summary            = flag.String("summary", envString("SUMMARY", ""), "cluster summary")
		capabilities       = flag.String("capabilities", envString("CAPABILITIES", "k8s-admin"), "comma-separated capabilities")
		once               = flag.Bool("once", false, "send one heartbeat and exit")
		sshOnly            = flag.Bool("ssh-only", envBool("SSH_ONLY", false), "report SSH targets without loading or minting a kubeconfig")
		sshHostsValue      = flag.String("ssh-hosts", envString("SSH_HOSTS", ""), "SSH targets as a JSON array or a path to a JSON file")
		hostGroup          = flag.String("host-group", envString("HOST_GROUP", ""), "logical group prefix (<group>/<node>) for standalone --ssh-only hosts")
		sshInterface       = flag.String("ssh-interface", envString("SSH_INTERFACE", ""), "network interface for automatic SSH host IP detection")
		identityDir        = flag.String("identity-dir", envString("IDENTITY_DIR", ""), "directory for enrolled agent certificate, key, and CA")
		enrollToken        = flag.String("enroll-token", envString("ENROLL_TOKEN", ""), "agent enrollment token (sagax1 token or Kubernetes ServiceAccount JWT)")
		enrollTokenFile    = flag.String("enroll-token-file", envString("ENROLL_TOKEN_FILE", ""), "path to a file containing an agent enrollment token")
		enrollAuthMethod   = flag.String("enroll-auth-method", envString("ENROLL_AUTH_METHOD", "auto"), "enrollment credential type: auto, token, or kubernetes")
		caPin              = flag.String("ca-pin", envString("CA_PIN", ""), "broker CA SHA-256 fingerprint (hex or base64url) for initial enrollment without --ca")
		enrollSubject      = flag.String("enroll-subject", envString("ENROLL_SUBJECT", ""), "CSR common name override for agent enrollment")
		sshUserCAOut       = flag.String("ssh-user-ca-out", envString("SSH_USER_CA_OUT", ""), "write the broker's SSH user CA public key to this path on enrollment")
		showVersion        = flag.Bool("version", false, "print version and exit")
		tokenServiceAcct   = flag.String("token-service-account", envString("TOKEN_SERVICE_ACCOUNT", agent.DefaultTokenServiceAccount), "service account to mint tokens for (tokenrequest mode)")
		tokenNamespace     = flag.String("token-namespace", envString("TOKEN_NAMESPACE", ""), "namespace of the token service account (defaults to the pod namespace)")
		tokenAudiences     = flag.String("token-audiences", envString("TOKEN_AUDIENCES", ""), "comma-separated TokenRequest audiences")
		tokenExpiration    = flag.Duration("token-expiration", envDuration("TOKEN_EXPIRATION", time.Hour), "requested token lifetime")
		tokenRefreshBefore = flag.Duration("token-refresh-before", envDuration("TOKEN_REFRESH_BEFORE", 0), "refresh the token this long before expiry (default half the lifetime)")
		inClusterAPIServer = flag.String("in-cluster-api-server", envString("IN_CLUSTER_API_SERVER", ""), "Kubernetes API server used for TokenRequest (defaults to KUBERNETES_SERVICE_HOST/PORT)")
		saTokenFile        = flag.String("sa-token-file", envString("SA_TOKEN_FILE", agent.DefaultSATokenFile), "pod service account token")
		saCAFile           = flag.String("sa-ca-file", envString("SA_CA_FILE", agent.DefaultSACAFile), "pod service account CA")
		saNamespaceFile    = flag.String("sa-namespace-file", envString("SA_NAMESPACE_FILE", agent.DefaultSANamespaceFile), "pod namespace file")
	)
	flag.Parse()
	if *showVersion {
		fmt.Fprintf(os.Stdout, "sagax-agent %s (commit %s, built %s)\n", version.Version, version.Commit, version.BuildDate)
		return 0
	}
	labels, err := agent.ParseLabels(*labelsValue)
	if err != nil {
		logger.Printf("invalid labels: %v", err)
		return 2
	}
	sshHosts, err := agent.ParseSSHHosts(*sshHostsValue)
	if err != nil {
		logger.Printf("invalid SSH hosts: %v", err)
		return 2
	}
	capabilitiesValue := *capabilities
	if *sshOnly && strings.TrimSpace(capabilitiesValue) == "k8s-admin" {
		capabilitiesValue = "ssh"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.Run(ctx, agent.Config{
		BrokerURL:        *brokerURL,
		ClusterName:      *clusterName,
		ClusterUID:       *clusterUID,
		APIServer:        *apiServer,
		Namespace:        *namespace,
		Kubeconfig:       *kubeconfig,
		KubeconfigSource: *kubeconfigSource,
		TokenRequest: agent.TokenRequestConfig{
			InClusterAPIServer: *inClusterAPIServer,
			ExternalAPIServer:  *apiServer,
			TokenFile:          *saTokenFile,
			CAFile:             *saCAFile,
			NamespaceFile:      *saNamespaceFile,
			Namespace:          *tokenNamespace,
			ServiceAccount:     *tokenServiceAcct,
			Audiences:          agent.ParseAudiences(*tokenAudiences),
			Expiration:         *tokenExpiration,
			RefreshBefore:      *tokenRefreshBefore,
			ClusterName:        *clusterName,
			ContextNamespace:   *namespace,
			Timeout:            *timeout,
			Logger:             logger,
		},
		CAFile:           *caFile,
		CertFile:         *certFile,
		KeyFile:          *keyFile,
		ServerName:       *serverName,
		Insecure:         *insecure,
		ResendInterval:   *resendInterval,
		Interval:         *interval,
		Timeout:          *timeout,
		Labels:           labels,
		Summary:          *summary,
		Capabilities:     agent.ParseCapabilities(capabilitiesValue),
		Once:             *once,
		SSHOnly:          *sshOnly,
		SSHHosts:         sshHosts,
		HostGroup:        *hostGroup,
		SSHInterface:     *sshInterface,
		IdentityDir:      *identityDir,
		EnrollToken:      *enrollToken,
		EnrollTokenFile:  *enrollTokenFile,
		EnrollAuthMethod: *enrollAuthMethod,
		CAPin:            *caPin,
		EnrollSubject:    *enrollSubject,
		SSHUserCAOut:     *sshUserCAOut,
	}, logger); err != nil {
		logger.Printf("agent stopped: %v", err)
		return 1
	}
	return 0
}

func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
