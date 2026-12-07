// Command sagax-agent reports cluster heartbeats and admin credentials to
// sagaxd over mTLS.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sagax/sagax/internal/agent"
	"github.com/sagax/sagax/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	logger := log.New(os.Stderr, "sagax-agent: ", log.LstdFlags|log.LUTC)
	var (
		brokerURL    = flag.String("broker-url", envString("BROKER_URL", ""), "sagaxd base URL")
		clusterName  = flag.String("cluster-name", envString("CLUSTER_NAME", ""), "human-readable cluster name")
		clusterUID   = flag.String("cluster-uid", envString("CLUSTER_UID", ""), "globally unique cluster UID")
		apiServer    = flag.String("api-server", envString("EXTERNAL_API_SERVER", ""), "externally reachable Kubernetes API server")
		namespace    = flag.String("namespace", envString("DEFAULT_NAMESPACE", "default"), "default namespace")
		kubeconfig   = flag.String("kubeconfig", envString("ADMIN_KUBECONFIG", ""), "path to a cluster-admin kubeconfig")
		caFile       = flag.String("ca", envString("CA_FILE", ""), "CA bundle")
		certFile     = flag.String("cert", envString("CERT_FILE", ""), "client certificate")
		keyFile      = flag.String("key", envString("KEY_FILE", ""), "client key")
		serverName   = flag.String("server-name", envString("TLS_SERVER_NAME", ""), "TLS server name override")
		interval     = flag.Duration("interval", envDuration("HEARTBEAT_INTERVAL", 15*time.Second), "heartbeat interval")
		timeout      = flag.Duration("timeout", envDuration("HEARTBEAT_TIMEOUT", 10*time.Second), "request timeout")
		labelsValue  = flag.String("labels", envString("LABELS", ""), "labels as JSON or key=value,key=value")
		summary      = flag.String("summary", envString("SUMMARY", ""), "cluster summary")
		capabilities = flag.String("capabilities", envString("CAPABILITIES", "k8s-admin"), "comma-separated capabilities")
		once         = flag.Bool("once", false, "send one heartbeat and exit")
		showVersion  = flag.Bool("version", false, "print version and exit")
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.Run(ctx, agent.Config{
		BrokerURL:    *brokerURL,
		ClusterName:  *clusterName,
		ClusterUID:   *clusterUID,
		APIServer:    *apiServer,
		Namespace:    *namespace,
		Kubeconfig:   *kubeconfig,
		CAFile:       *caFile,
		CertFile:     *certFile,
		KeyFile:      *keyFile,
		ServerName:   *serverName,
		Interval:     *interval,
		Timeout:      *timeout,
		Labels:       labels,
		Summary:      *summary,
		Capabilities: agent.ParseCapabilities(*capabilities),
		Once:         *once,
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
