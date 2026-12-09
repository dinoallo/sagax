package cli

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

// statusIdentity is the local view of the client certificate. It is reported
// separately from the broker status so `sagax status` remains useful when the
// broker is unreachable.
type statusIdentity struct {
	Subject            string    `json:"subject"`
	ExpiresAt          time.Time `json:"expires_at"`
	SecondsUntilExpiry int64     `json:"seconds_until_expiry"`
	Valid              bool      `json:"valid"`
	Error              string    `json:"error,omitempty"`
}

// statusSummary counts clusters by heartbeat state. Unknown states are kept
// in Other instead of being silently dropped.
type statusSummary struct {
	Total   int `json:"total"`
	Healthy int `json:"healthy"`
	Stale   int `json:"stale"`
	Offline int `json:"offline"`
	Other   int `json:"other"`
}

// statusReport is the machine-readable result of `sagax status`.
type statusReport struct {
	BrokerURL  string          `json:"broker_url"`
	ConfigFile string          `json:"config_file,omitempty"`
	Identity   *statusIdentity `json:"identity"`
	Clusters   []api.Cluster   `json:"clusters"`
	Summary    statusSummary   `json:"summary"`
	CheckedAt  time.Time       `json:"checked_at"`
}

// runStatus shows the broker, local identity, and every cluster in one call.
// It is a discovery command: it never writes credentials or touches kubectl.
func runStatus(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("status", opts, stderr)
	jsonOut := fs.Bool("json", false, "emit compact JSON")
	fs.Usage = func() { printCommandUsage(stderr, "status", "sagax status [--json]") }
	if err := fs.Parse(args); err != nil {
		return ExitGeneral
	}
	if fs.NArg() != 0 {
		printCommandUsage(stderr, "status", "sagax status [--json]")
		return ExitGeneral
	}

	report := statusReport{
		BrokerURL:  strings.TrimSpace(opts.BrokerURL),
		ConfigFile: displayConfigPath(opts),
		Identity:   identityStatus(opts.CertFile),
		CheckedAt:  time.Now().UTC(),
	}
	c, code := dialBroker(ctx, opts, stderr)
	if c == nil {
		// Keep the local context visible even when the broker is unreachable.
		printStatusContext(stderr, report)
		return code
	}
	clusters, err := c.List(ctx)
	if err != nil {
		// dialBroker may have renewed the certificate, so refresh the local
		// identity view before reporting the failure.
		report.Identity = identityStatus(opts.CertFile)
		printStatusContext(stderr, report)
		printAPIError(stdout, stderr, err)
		return exitCodeFor(err)
	}
	report.Identity = identityStatus(opts.CertFile)
	report.Clusters = clusters
	report.Summary = summarizeClusters(clusters)
	report.CheckedAt = time.Now().UTC()

	if *jsonOut || !isTerminal(stdout) {
		writeCompactJSON(stdout, report)
		return ExitSuccess
	}
	printStatusReport(stdout, report)
	return ExitSuccess
}

// identityStatus reads the client certificate without contacting the broker.
// A missing or malformed certificate is reported as invalid, not as an error,
// so `sagax status` can still show the rest of the report.
func identityStatus(certPath string) *statusIdentity {
	if strings.TrimSpace(certPath) == "" {
		return &statusIdentity{Valid: false, Error: "client certificate not configured"}
	}
	data, err := os.ReadFile(certPath)
	if err != nil {
		return &statusIdentity{Valid: false, Error: fmt.Sprintf("read client certificate: %v", err)}
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return &statusIdentity{Valid: false, Error: "client certificate is not PEM encoded"}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return &statusIdentity{Valid: false, Error: fmt.Sprintf("parse client certificate: %v", err)}
	}
	now := time.Now()
	info := &statusIdentity{
		Subject:            cert.Subject.CommonName,
		ExpiresAt:          cert.NotAfter.UTC(),
		SecondsUntilExpiry: int64(cert.NotAfter.Sub(now).Seconds()),
		Valid:              now.Before(cert.NotAfter),
	}
	if !info.Valid {
		info.Error = "expired"
	}
	return info
}

// identitySummary renders the local identity for the human table and for the
// stderr context line used when the broker cannot be reached.
func identitySummary(id *statusIdentity) string {
	if id == nil {
		return "not configured"
	}
	subject := strings.TrimSpace(id.Subject)
	if subject == "" {
		if id.Error != "" && id.Error != "client certificate not configured" {
			return "unavailable (" + id.Error + ")"
		}
		return "not configured"
	}
	if id.Valid {
		return fmt.Sprintf("%s (expires in %s)", subject, time.Until(id.ExpiresAt).Truncate(time.Second))
	}
	switch {
	case id.Error == "expired":
		return fmt.Sprintf("%s (expired %s ago)", subject, time.Since(id.ExpiresAt).Truncate(time.Second))
	case id.Error != "":
		return fmt.Sprintf("%s (unavailable: %s)", subject, id.Error)
	default:
		return fmt.Sprintf("%s (invalid)", subject)
	}
}

func summarizeClusters(clusters []api.Cluster) statusSummary {
	summary := statusSummary{Total: len(clusters)}
	for _, cluster := range clusters {
		switch cluster.Status {
		case api.StatusHealthy:
			summary.Healthy++
		case api.StatusStale:
			summary.Stale++
		case api.StatusOffline:
			summary.Offline++
		default:
			summary.Other++
		}
	}
	return summary
}

func summaryText(summary statusSummary) string {
	parts := []string{
		fmt.Sprintf("healthy %d", summary.Healthy),
		fmt.Sprintf("stale %d", summary.Stale),
		fmt.Sprintf("offline %d", summary.Offline),
	}
	if summary.Other > 0 {
		parts = append(parts, fmt.Sprintf("other %d", summary.Other))
	}
	return fmt.Sprintf("%d (%s)", summary.Total, strings.Join(parts, ", "))
}

func printStatusContext(w io.Writer, report statusReport) {
	fmt.Fprintf(w, "sagax: broker=%s config=%s identity=%s\n",
		displayOrDash(report.BrokerURL),
		displayOrDash(report.ConfigFile),
		identitySummary(report.Identity))
}

func printStatusReport(w io.Writer, report statusReport) {
	fmt.Fprintf(w, "Broker:    %s\n", displayOrDash(report.BrokerURL))
	fmt.Fprintf(w, "Config:    %s\n", displayOrDash(report.ConfigFile))
	fmt.Fprintf(w, "Identity:  %s\n", identitySummary(report.Identity))
	fmt.Fprintf(w, "Clusters:  %s\n", summaryText(report.Summary))
	fmt.Fprintln(w)
	printClusterTable(w, report.Clusters)
}

func displayConfigPath(opts *Options) string {
	if opts.configPath != "" {
		return opts.configPath
	}
	path, err := defaultConfigPath()
	if err != nil {
		return ""
	}
	return path
}

func displayOrDash(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "-"
	}
	return value
}
