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
	"syscall"
	"time"

	"github.com/dinoallo/sagax/internal/broker"
	"github.com/dinoallo/sagax/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	logger := log.New(os.Stderr, "sagaxd: ", log.LstdFlags|log.LUTC)
	var (
		listen        = flag.String("listen", ":8443", "listen address")
		caFile        = flag.String("ca", envString("SAGAX_CA_FILE", ""), "CA bundle used to verify client certificates")
		certFile      = flag.String("cert", envString("SAGAX_CERT_FILE", ""), "broker server certificate")
		keyFile       = flag.String("key", envString("SAGAX_KEY_FILE", ""), "broker server key")
		stateFile     = flag.String("state-file", envString("SAGAX_STATE_FILE", ""), "optional JSON state file (mode 0600)")
		staleAfter    = flag.Duration("stale-after", 60*time.Second, "heartbeat age after which a cluster is stale")
		offlineAfter  = flag.Duration("offline-after", 300*time.Second, "heartbeat age after which a cluster is offline")
		sweepInterval = flag.Duration("sweep-interval", 10*time.Second, "status sweeper interval")
		maxBodyBytes  = flag.Int64("max-body-bytes", 4<<20, "maximum heartbeat request body size")
		insecure      = flag.Bool("insecure", envBool("SAGAX_INSECURE", false), "INSECURE: serve plaintext HTTP without mTLS (testing only; needs a loopback --listen)")
		insecureAll   = flag.Bool("insecure-allow-non-loopback", envBool("SAGAX_INSECURE_ALLOW_NON_LOOPBACK", false), "INSECURE: allow --insecure on a non-loopback --listen address")
		showVersion   = flag.Bool("version", false, "print version and exit")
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
	srv, err := broker.New(broker.Config{
		Listen:        *listen,
		CAFile:        *caFile,
		CertFile:      *certFile,
		KeyFile:       *keyFile,
		StateFile:     *stateFile,
		StaleAfter:    *staleAfter,
		OfflineAfter:  *offlineAfter,
		SweepInterval: *sweepInterval,
		MaxBodyBytes:  *maxBodyBytes,
		Logger:        logger,

		Insecure:                 *insecure,
		InsecureAllowNonLoopback: *insecureAll,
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
	logger.Printf("sagaxd %s starting (stale=%s offline=%s sweep=%s)", version.Version, *staleAfter, *offlineAfter, *sweepInterval)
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

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
