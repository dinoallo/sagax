// Command sagaxd is the mTLS cluster credential broker.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dinoallo/sagax/internal/broker"
	"github.com/dinoallo/sagax/internal/identity"
	"github.com/dinoallo/sagax/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	logger := log.New(os.Stderr, "sagaxd: ", log.LstdFlags|log.LUTC)
	var (
		listen                = flag.String("listen", ":8443", "listen address")
		caFile                = flag.String("ca", envString("SAGAX_CA_FILE", ""), "CA bundle used to verify client certificates")
		certFile              = flag.String("cert", envString("SAGAX_CERT_FILE", ""), "broker server certificate")
		keyFile               = flag.String("key", envString("SAGAX_KEY_FILE", ""), "broker server key")
		stateFile             = flag.String("state-file", envString("SAGAX_STATE_FILE", ""), "optional JSON state file (mode 0600)")
		staleAfter            = flag.Duration("stale-after", 60*time.Second, "heartbeat age after which a cluster is stale")
		offlineAfter          = flag.Duration("offline-after", 300*time.Second, "heartbeat age after which a cluster is offline")
		sshRetention          = flag.Duration("ssh-target-retention", 24*time.Hour, "how long an SSH target stays registered after its last heartbeat")
		sweepInterval         = flag.Duration("sweep-interval", 10*time.Second, "status sweeper interval")
		maxBodyBytes          = flag.Int64("max-body-bytes", 4<<20, "maximum heartbeat request body size")
		insecure              = flag.Bool("insecure", envBool("SAGAX_INSECURE", false), "INSECURE: serve plaintext HTTP without mTLS (testing only; needs a loopback --listen)")
		insecureAll           = flag.Bool("insecure-allow-non-loopback", envBool("SAGAX_INSECURE_ALLOW_NON_LOOPBACK", false), "INSECURE: allow --insecure on a non-loopback --listen address")
		enroll                = flag.Bool("enroll", envBool("SAGAX_ENROLL", false), "enable POST /v1/enroll certificate enrollment")
		caKey                 = flag.String("ca-key", envString("SAGAX_CA_KEY_FILE", ""), "CA private key used to sign enrolled client certificates")
		enrollTTL             = flag.Duration("enroll-cert-ttl", envDuration("SAGAX_ENROLL_CERT_TTL", 24*time.Hour), "lifetime of enrolled client certificates")
		enrollGrace           = flag.Duration("enroll-renewal-grace", envDuration("SAGAX_ENROLL_RENEWAL_GRACE", 24*time.Hour), "how long an expired certificate may renew itself without a token (0 disables)")
		enrollTokens          = flag.String("enroll-token-file", envString("SAGAX_ENROLL_TOKEN_FILE", ""), "JSON file of one-time enrollment token records")
		enrollState           = flag.String("enroll-state-file", envString("SAGAX_ENROLL_STATE_FILE", ""), "optional file for per-token use counters")
		enrollK8s             = flag.Bool("enroll-kubernetes", envBool("SAGAX_ENROLL_KUBERNETES", false), "accept Kubernetes ServiceAccount tokens through TokenReview")
		enrollK8sSA           = flag.String("enroll-kubernetes-sa", envString("SAGAX_ENROLL_KUBERNETES_SA", "system:serviceaccount:sagax-system:sagax-enroller"), "ServiceAccount accepted for client enrollment")
		enrollK8sAgentSA      = flag.String("enroll-kubernetes-agent-sa", envString("SAGAX_ENROLL_KUBERNETES_AGENT_SA", ""), "optional ServiceAccount accepted for agent enrollment (OU=agent)")
		enrollK8sAgentPattern = flag.String("enroll-kubernetes-agent-subject-pattern", envString("SAGAX_ENROLL_KUBERNETES_AGENT_SUBJECT_PATTERN", "*"), "glob pattern constraining CSR common names for Kubernetes agent enrollment")
		enrollK8sAud          = flag.String("enroll-kubernetes-audience", envString("SAGAX_ENROLL_KUBERNETES_AUDIENCE", "sagax-enroll"), "required TokenReview audience")
		enrollK8sAPI          = flag.String("enroll-kubernetes-api-server", envString("SAGAX_ENROLL_KUBERNETES_API_SERVER", ""), "Kubernetes API server (default: in-cluster environment)")
		enrollK8sCA           = flag.String("enroll-kubernetes-ca-file", envString("SAGAX_ENROLL_KUBERNETES_CA_FILE", ""), "Kubernetes API CA bundle (default: projected service account CA)")
		enrollK8sTok          = flag.String("enroll-kubernetes-token-file", envString("SAGAX_ENROLL_KUBERNETES_TOKEN_FILE", ""), "broker service account token (default: projected token)")
		ssh                   = flag.Bool("ssh", envBool("SAGAX_SSH", false), "enable SSH target discovery and certificate signing")
		sshCAKey              = flag.String("ssh-user-ca-key", envString("SAGAX_SSH_USER_CA_KEY_FILE", ""), "OpenSSH user CA private key")
		sshCertTTL            = flag.Duration("ssh-cert-ttl", envDuration("SAGAX_SSH_CERT_TTL", 0), "lifetime of issued SSH user certificates (default 1h)")
		sshPolicy             = flag.String("ssh-policy-file", envString("SAGAX_SSH_POLICY_FILE", ""), "JSON policy mapping subjects to SSH targets and principals")
		showVersion           = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Fprintf(os.Stdout, "sagaxd %s (commit %s, built %s)\n", version.Version, version.Commit, version.BuildDate)
		return 0
	}
	if *offlineAfter <= *staleAfter {
		fmt.Fprintln(os.Stderr, "sagaxd: --offline-after must be greater than --stale-after")
		return 2
	}
	if *staleAfter <= 0 || *sweepInterval <= 0 {
		fmt.Fprintln(os.Stderr, "sagaxd: --stale-after and --sweep-interval must be positive")
		return 2
	}
	if *sshRetention <= 0 {
		fmt.Fprintln(os.Stderr, "sagaxd: --ssh-target-retention must be positive")
		return 2
	}
	var k8sEnroll *identity.KubernetesConfig
	if *enroll {
		if *caKey == "" {
			fmt.Fprintln(os.Stderr, "sagaxd: --enroll requires --ca-key")
			return 2
		}
		if *enrollTTL <= 0 {
			fmt.Fprintln(os.Stderr, "sagaxd: --enroll-cert-ttl must be positive")
			return 2
		}
		if *enrollGrace < 0 {
			fmt.Fprintln(os.Stderr, "sagaxd: --enroll-renewal-grace must not be negative")
			return 2
		}
		if *enrollTokens == "" && !*enrollK8s {
			fmt.Fprintln(os.Stderr, "sagaxd: --enroll requires --enroll-token-file or --enroll-kubernetes")
			return 2
		}
		if *enrollK8s {
			k8sEnroll = &identity.KubernetesConfig{
				APIServer:           *enrollK8sAPI,
				CAFile:              *enrollK8sCA,
				TokenFile:           *enrollK8sTok,
				Audience:            *enrollK8sAud,
				ServiceAccount:      *enrollK8sSA,
				AgentServiceAccount: *enrollK8sAgentSA,
				AgentSubjectPattern: *enrollK8sAgentPattern,
			}
		}
	} else if *caKey != "" || *enrollTokens != "" || *enrollK8s {
		fmt.Fprintln(os.Stderr, "sagaxd: enrollment flags require --enroll")
		return 2
	}
	if *ssh {
		if *sshCAKey == "" {
			fmt.Fprintln(os.Stderr, "sagaxd: --ssh requires --ssh-user-ca-key")
			return 2
		}
		if *sshPolicy == "" {
			fmt.Fprintln(os.Stderr, "sagaxd: --ssh requires --ssh-policy-file")
			return 2
		}
		if *sshCertTTL < 0 {
			fmt.Fprintln(os.Stderr, "sagaxd: --ssh-cert-ttl must not be negative")
			return 2
		}
	} else if *sshCAKey != "" || *sshPolicy != "" {
		fmt.Fprintln(os.Stderr, "sagaxd: SSH flags require --ssh")
		return 2
	}
	srv, err := broker.New(broker.Config{
		Listen:             *listen,
		CAFile:             *caFile,
		CertFile:           *certFile,
		KeyFile:            *keyFile,
		StateFile:          *stateFile,
		StaleAfter:         *staleAfter,
		OfflineAfter:       *offlineAfter,
		SSHTargetRetention: *sshRetention,
		SweepInterval:      *sweepInterval,
		MaxBodyBytes:       *maxBodyBytes,
		Logger:             logger,

		Insecure:                 *insecure,
		InsecureAllowNonLoopback: *insecureAll,
		Enroll: broker.EnrollmentConfig{
			Enabled:      *enroll,
			CAKeyFile:    *caKey,
			CertTTL:      *enrollTTL,
			RenewalGrace: *enrollGrace,
			TokenFile:    *enrollTokens,
			StateFile:    *enrollState,
			Kubernetes:   k8sEnroll,
		},
		SSH: broker.SSHConfig{
			Enabled:       *ssh,
			UserCAKeyFile: *sshCAKey,
			CertTTL:       *sshCertTTL,
			PolicyFile:    *sshPolicy,
		},
	})
	if err != nil {
		logger.Printf("startup failed: %v", err)
		return 1
	}
	srv.StartSweeper()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	logger.Printf("sagaxd %s starting (stale=%s offline=%s sweep=%s ssh_target_retention=%s)", version.Version, *staleAfter, *offlineAfter, *sweepInterval, *sshRetention)
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Printf("server stopped: %v", err)
			return 1
		}
		return 0
	case <-ctx.Done():
		logger.Printf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Printf("shutdown: %v", err)
			return 1
		}
		return 0
	}
}

func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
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
