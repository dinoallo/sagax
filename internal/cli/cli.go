// Package cli implements the AI-friendly sagax command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/version"
	"github.com/dinoallo/sagax/skills"
)

// Deterministic exit codes. Keep these stable; Codex and other agents rely on
// them for circuit-breaking.
const (
	ExitSuccess            = 0
	ExitGeneral            = 1
	ExitClusterNotFound    = 2
	ExitClusterUnavailable = 3
	// ExitNotAuthenticated means this machine has no usable client
	// identity: no certificate, an expired certificate, or a broker 401.
	// Agents should ask the operator for an enrollment token instead of
	// retrying the command.
	ExitNotAuthenticated = 4
	// ExitSSHForbidden means the caller is authenticated but the broker's SSH
	// policy denied the target or principal. Ask an operator for access
	// instead of retrying.
	ExitSSHForbidden = 5
	// ExitSSHCheckFailed means `sagax ssh <target> --check` ran and the node
	// is unreachable or a node-level check is critical. It is a health
	// verdict, not a circuit-break: read the JSON `checks` for the cause.
	ExitSSHCheckFailed = 6
)

// Options are the global connection options, configurable by flag or env.
type Options struct {
	BrokerURL   string
	CAFile      string
	CertFile    string
	KeyFile     string
	IdentityDir string
	ServerName  string
	Timeout     time.Duration
	// Insecure allows a plaintext http:// broker without client certificates.
	// Testing only. https:// brokers always use mTLS.
	Insecure   bool
	config     *resolvedConfig
	configPath string
}

// Run executes the CLI and returns a deterministic exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	configPath := configPathFromArgs(args)
	if configPath == "" {
		configPath = envString("SAGAX_CONFIG_FILE", "")
	}
	cfg, err := loadConfig(configPath)
	if err != nil {
		// `sagax login` creates the config file, so a missing explicit
		// --config path is not fatal for it.
		if commandFromArgs(args) != "login" || !errors.Is(err, errConfigNotFound) {
			printLocalError(stderr, err)
			return ExitGeneral
		}
		cfg = &resolvedConfig{Timeout: defaultTimeout}
	}
	if configPath == "" {
		if p, perr := defaultConfigPath(); perr == nil {
			configPath = p
		}
	}
	opts := &Options{config: cfg, configPath: configPath}
	root := flag.NewFlagSet("sagax", flag.ContinueOnError)
	root.SetOutput(stderr)
	root.Usage = func() { printUsage(stderr) }
	showVersion := root.Bool("version", false, "print version and exit")
	showVersionShort := root.Bool("v", false, "print version and exit")
	addGlobalFlags(root, opts)
	if err := root.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitSuccess
		}
		return ExitGeneral
	}
	if *showVersion || *showVersionShort {
		fmt.Fprintf(stdout, "sagax %s\n", version.Version)
		return ExitSuccess
	}
	if root.NArg() == 0 {
		printUsage(stderr)
		return ExitGeneral
	}
	cmd := root.Arg(0)
	rest := root.Args()[1:]
	switch cmd {
	case "ls", "discover":
		return runList(ctx, opts, rest, stdout, stderr)
	case "status":
		return runStatus(ctx, opts, rest, stdout, stderr)
	case "use":
		return runUse(ctx, opts, rest, stdout, stderr)
	case "exec":
		return runExec(ctx, opts, rest, stdout, stderr)
	case "login":
		return runLogin(ctx, opts, rest, stdout, stderr)
	case "logout":
		return runLogout(opts, stdout, stderr)
	case "token":
		return runToken(rest, stdout, stderr)
	case "skill":
		return runSkill(rest, stdout, stderr)
	case "instructions":
		return runInstructions(rest, stdout, stderr)
	case "ssh":
		return runSSH(ctx, opts, rest, stdout, stderr)
	case "rules":
		return runRules(rest, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "sagax %s\n", version.Version)
		return ExitSuccess
	case "help", "--help", "-h":
		printUsage(stdout)
		return ExitSuccess
	default:
		fmt.Fprintf(stderr, "sagax: unknown command %q\n", cmd)
		printUsage(stderr)
		return ExitGeneral
	}
}

func addGlobalFlags(fs *flag.FlagSet, opts *Options) {
	cfg := opts.config
	if cfg == nil {
		cfg = &resolvedConfig{Timeout: defaultTimeout}
	}
	fs.String("config", envString("SAGAX_CONFIG_FILE", ""), "config file (default: ~/.config/sagax/config.json)")
	fs.StringVar(&opts.BrokerURL, "broker-url", envString("SAGAX_BROKER_URL", cfg.BrokerURL), "sagaxd base URL (SAGAX_BROKER_URL)")
	fs.StringVar(&opts.CAFile, "ca", envString("SAGAX_CA_FILE", cfg.CAFile), "CA bundle (SAGAX_CA_FILE)")
	fs.StringVar(&opts.CertFile, "cert", envString("SAGAX_CERT_FILE", cfg.CertFile), "client certificate (SAGAX_CERT_FILE)")
	fs.StringVar(&opts.KeyFile, "key", envString("SAGAX_KEY_FILE", cfg.KeyFile), "client key (SAGAX_KEY_FILE)")
	fs.StringVar(&opts.ServerName, "server-name", envString("SAGAX_TLS_SERVER_NAME", cfg.ServerName), "TLS server name override (SAGAX_TLS_SERVER_NAME)")
	fs.StringVar(&opts.IdentityDir, "identity-dir", envString("SAGAX_IDENTITY_DIR", cfg.IdentityDir), "client identity directory (default: ~/.config/sagax/identity)")
	fs.DurationVar(&opts.Timeout, "timeout", envDuration("SAGAX_TIMEOUT", cfg.Timeout), "request timeout (SAGAX_TIMEOUT)")
	fs.BoolVar(&opts.Insecure, "insecure", envBool("SAGAX_INSECURE", cfg.Insecure), "INSECURE: allow a plaintext http:// broker without client certificates (SAGAX_INSECURE)")
}

func newFlagSet(name string, opts *Options, stderr io.Writer) *flag.FlagSet {
	// Registering a flag resets its destination to the default value. Preserve
	// values already parsed by the root command so global flags can appear
	// either before or after the subcommand.
	saved := *opts
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	addGlobalFlags(fs, opts)
	*opts = saved
	return fs
}

func runList(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("ls", opts, stderr)
	jsonOut := fs.Bool("json", false, "emit compact JSON")
	fs.Usage = func() { printCommandUsage(stderr, "ls", "sagax ls [--json]") }
	if err := fs.Parse(args); err != nil {
		return ExitGeneral
	}
	if fs.NArg() != 0 {
		printCommandUsage(stderr, "ls", "sagax ls [--json]")
		return ExitGeneral
	}
	c, code := dialBroker(ctx, opts, stderr)
	if c == nil {
		return code
	}
	clusters, err := c.List(ctx)
	if err != nil {
		printAPIError(stdout, stderr, err)
		return exitCodeFor(err)
	}
	if *jsonOut || !isTerminal(stdout) {
		writeCompactJSON(stdout, clusters)
		return ExitSuccess
	}
	printClusterTable(stdout, clusters)
	return ExitSuccess
}

func runUse(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("use", opts, stderr)
	printPath := fs.Bool("print-path", false, "print only the kubeconfig path")
	ttl := fs.Duration("ttl", envDuration("SAGAX_CACHE_TTL", 5*time.Minute), "reuse an unchanged cached kubeconfig for this long")
	fs.Usage = func() { printCommandUsage(stderr, "use", "sagax use <cluster> [--print-path]") }
	cluster, err := parseClusterCommand(fs, args)
	if err != nil {
		printCommandUsage(stderr, "use", "sagax use <cluster> [--print-path]")
		return ExitGeneral
	}
	c, code := dialBroker(ctx, opts, stderr)
	if c == nil {
		return code
	}
	creds, err := c.Credentials(ctx, cluster)
	if err != nil {
		printAPIError(stdout, stderr, err)
		return exitCodeFor(err)
	}
	path, err := writeSessionKubeconfig(cluster, creds, *ttl, stdout)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	fmt.Fprintln(stdout, path)
	if !*printPath {
		fmt.Fprintf(stderr, "sagax: cluster %q is healthy (uid=%s)\n", cluster, creds.ClusterUID)
		fmt.Fprintf(stderr, "sagax: KUBECONFIG=%s\n", path)
	}
	return ExitSuccess
}

// parseClusterCommand accepts both "use a --print-path" and
// "use --print-path a". Go's flag package stops at the first non-flag, so the
// positional-first form needs explicit handling.
func parseClusterCommand(fs *flag.FlagSet, args []string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("cluster is required")
	}
	if !strings.HasPrefix(args[0], "-") {
		cluster := args[0]
		if err := fs.Parse(args[1:]); err != nil {
			return "", err
		}
		if fs.NArg() != 0 {
			return "", fmt.Errorf("unexpected arguments: %v", fs.Args())
		}
		return cluster, nil
	}
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("exactly one cluster is required")
	}
	return fs.Arg(0), nil
}

func runExec(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	usage := "sagax exec <cluster> [--stdin-file FILE] [--stdout-file FILE] -- <command> [args...]"
	fs := newFlagSet("exec", opts, stderr)
	var ioOpts childIOOptions
	addChildIOFlags(fs, &ioOpts)
	fs.Usage = func() { printCommandUsage(stderr, "exec", usage) }

	sep := indexOf(args, "--")
	if sep < 0 {
		_, err := parseInterleavedArgs(fs, args)
		if errors.Is(err, flag.ErrHelp) {
			return ExitSuccess
		}
		if err == nil {
			printCommandUsage(stderr, "exec", usage)
		}
		return ExitGeneral
	}
	pos, err := parseInterleavedArgs(fs, args[:sep])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitSuccess
		}
		return ExitGeneral
	}
	cmdArgs := args[sep+1:]
	if len(pos) != 1 || len(cmdArgs) == 0 {
		printCommandUsage(stderr, "exec", usage)
		return ExitGeneral
	}
	if err := validateChildIOFlags(fs, ioOpts); err != nil {
		printLocalError(stderr, err)
		printCommandUsage(stderr, "exec", usage)
		return ExitGeneral
	}
	stdinFile, err := openChildStdin(ioOpts)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if stdinFile != nil {
		defer func() { _ = stdinFile.Close() }()
	}
	cluster := pos[0]
	c, code := dialBroker(ctx, opts, stderr)
	if c == nil {
		return code
	}
	creds, err := c.Credentials(ctx, cluster)
	if err != nil {
		printAPIError(stdout, stderr, err)
		return exitCodeFor(err)
	}
	path, err := writeSessionKubeconfig(cluster, creds, envDuration("SAGAX_CACHE_TTL", 5*time.Minute), stdout)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	stdoutFile, err := openChildStdout(ioOpts, stdinFile)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Env = append(filteredEnv(), "KUBECONFIG="+path, "SAGAX_CLUSTER="+cluster)
	if stdinFile != nil {
		cmd.Stdin = stdinFile
	} else {
		cmd.Stdin = os.Stdin
	}
	if stdoutFile != nil {
		cmd.Stdout = stdoutFile
	} else {
		cmd.Stdout = stdout
	}
	cmd.Stderr = stderr
	runErr := cmd.Run()
	if stdoutFile != nil {
		if closeErr := stdoutFile.Close(); closeErr != nil {
			printLocalError(stderr, fmt.Errorf("close --stdout-file: %w", closeErr))
			if runErr == nil {
				return ExitGeneral
			}
		}
	}
	return childExitCode(runErr, stderr, cmdArgs[0])
}

func runSkill(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printCommandUsage(stderr, "skill", "sagax skill install [--scope user|project] | sagax skill print")
		return ExitGeneral
	}
	switch args[0] {
	case "install":
		fs := flag.NewFlagSet("skill install", flag.ContinueOnError)
		fs.SetOutput(stderr)
		scope := fs.String("scope", "project", "install into the current project or the user's ~/.codex")
		fs.Usage = func() { printCommandUsage(stderr, "skill install", "sagax skill install [--scope user|project]") }
		if err := fs.Parse(args[1:]); err != nil {
			return ExitGeneral
		}
		if fs.NArg() != 0 {
			printCommandUsage(stderr, "skill install", "sagax skill install [--scope user|project]")
			return ExitGeneral
		}
		path, err := installSkill(*scope)
		if err != nil {
			printLocalError(stderr, err)
			return ExitGeneral
		}
		fmt.Fprintln(stdout, path)
		return ExitSuccess
	case "print":
		if len(args) != 1 {
			printCommandUsage(stderr, "skill print", "sagax skill print")
			return ExitGeneral
		}
		_, _ = io.WriteString(stdout, skills.SkillMD)
		return ExitSuccess
	default:
		fmt.Fprintf(stderr, "sagax: unknown skill command %q\n", args[0])
		printCommandUsage(stderr, "skill", "sagax skill install [--scope user|project] | sagax skill print")
		return ExitGeneral
	}
}

func runInstructions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("instructions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	scope := fs.String("scope", "project", "write target: project or user")
	write := fs.Bool("write", false, "write the contract to AGENTS.md instead of printing it")
	fs.Usage = func() {
		printCommandUsage(stderr, "instructions", "sagax instructions [--scope user|project] [--write]")
	}
	if err := fs.Parse(args); err != nil {
		return ExitGeneral
	}
	if fs.NArg() != 0 {
		printCommandUsage(stderr, "instructions", "sagax instructions [--scope user|project] [--write]")
		return ExitGeneral
	}
	if !*write {
		_, _ = io.WriteString(stdout, skills.AgentsMD)
		return ExitSuccess
	}
	path, err := writeInstructions(*scope)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	fmt.Fprintln(stdout, path)
	return ExitSuccess
}

// dialBroker builds the broker client, renewing a near-expiry or expired
// certificate first. A nil client means the returned exit code should be used.
func dialBroker(ctx context.Context, opts *Options, stderr io.Writer) (*brokerclient.Client, int) {
	// An expired certificate is still worth renewing: the broker accepts a
	// proof-of-key-possession renewal for a grace period after expiry. Keep
	// the error so we can fall back to the actionable login hint if the
	// renewal is rejected.
	var expiredErr *localAuthError
	if opts.CertFile != "" {
		if err := checkIdentityValid(opts.CertFile); err != nil {
			if !errors.As(err, &expiredErr) || !expiredErr.expired {
				printLocalError(stderr, err)
				if isAuthError(err) {
					printNotAuthenticatedHint(stderr, opts)
					return nil, ExitNotAuthenticated
				}
				return nil, ExitGeneral
			}
		}
	}
	if opts.CAFile != "" {
		if _, err := os.Stat(opts.CAFile); err != nil {
			printLocalError(stderr, &localAuthError{message: fmt.Sprintf("read CA file: %v", err)})
			printNotAuthenticatedHint(stderr, opts)
			return nil, ExitNotAuthenticated
		}
	}
	ensureFreshIdentity(ctx, opts, stderr)
	if expiredErr != nil {
		if err := checkIdentityValid(opts.CertFile); err != nil {
			printLocalError(stderr, expiredErr)
			printNotAuthenticatedHint(stderr, opts)
			return nil, ExitNotAuthenticated
		}
	}
	c, err := brokerclient.New(brokerclient.Config{
		BaseURL:    opts.BrokerURL,
		CAFile:     opts.CAFile,
		CertFile:   opts.CertFile,
		KeyFile:    opts.KeyFile,
		ServerName: opts.ServerName,
		Timeout:    opts.Timeout,
		Insecure:   opts.Insecure,
	})
	if err != nil {
		printLocalError(stderr, err)
		if isAuthError(err) {
			printNotAuthenticatedHint(stderr, opts)
			return nil, ExitNotAuthenticated
		}
		return nil, ExitGeneral
	}
	return c, ExitSuccess
}

func isAuthError(err error) bool {
	var la *localAuthError
	return errors.As(err, &la) || errors.Is(err, brokerclient.ErrCredentialsRequired)
}

func printClusterTable(w io.Writer, clusters []api.Cluster) {
	if len(clusters) == 0 {
		fmt.Fprintln(w, "No clusters registered.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tUID\tSTATUS\tLAST_SEEN\tAPI_SERVER\tNAMESPACE\tLABELS\tSUMMARY")
	for _, c := range clusters {
		labels := make([]string, 0, len(c.Labels))
		for k, v := range c.Labels {
			labels = append(labels, k+"="+v)
		}
		sort.Strings(labels)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			c.ClusterName, c.ClusterUID, c.Status, age(c.LastSeenAt), c.APIServer, c.Namespace, strings.Join(labels, ","), c.Summary)
	}
	_ = tw.Flush()
}

func age(t time.Time) string {
	d := time.Since(t)
	if d < time.Second {
		return "now"
	}
	return d.Truncate(time.Second).String() + " ago"
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func writeCompactJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func printAPIError(stdout, stderr io.Writer, err error) {
	e := api.Error{Error: "broker_unreachable", Message: err.Error(), HealthyClusters: []string{}, HealthyTargets: []string{}}
	var ae *brokerclient.APIError
	if errors.As(err, &ae) {
		e = api.Error{
			Error:           ae.Code,
			ClusterName:     ae.ClusterName,
			Status:          ae.Status,
			LastSeenAt:      ae.LastSeenAt,
			Message:         ae.Message,
			HealthyClusters: ae.HealthyClusters,
		}
		if e.Error == "" {
			e.Error = "broker_error"
		}
	}
	if e.HealthyClusters == nil {
		e.HealthyClusters = []string{}
	}
	writeCompactJSON(stdout, e)
	fmt.Fprintf(stderr, "sagax: %s\n", e.Message)
	if e.LastSeenAt != nil {
		fmt.Fprintf(stderr, "sagax: last_seen_at=%s\n", e.LastSeenAt.Format(time.RFC3339))
	}
	if len(e.HealthyClusters) > 0 {
		fmt.Fprintf(stderr, "sagax: healthy clusters: %s\n", strings.Join(e.HealthyClusters, ", "))
	}
	if len(e.HealthyTargets) > 0 {
		fmt.Fprintf(stderr, "sagax: healthy SSH targets: %s\n", strings.Join(e.HealthyTargets, ", "))
	}
}

func printLocalError(stderr io.Writer, err error) {
	fmt.Fprintf(stderr, "sagax: %v\n", err)
}

func exitCodeFor(err error) int {
	var ae *brokerclient.APIError
	if errors.As(err, &ae) {
		switch ae.StatusCode {
		case http.StatusNotFound:
			return ExitClusterNotFound
		case http.StatusConflict:
			return ExitClusterUnavailable
		case http.StatusUnauthorized:
			return ExitNotAuthenticated
		case http.StatusForbidden:
			return ExitSSHForbidden
		default:
			return ExitGeneral
		}
	}
	if isAuthError(err) {
		return ExitNotAuthenticated
	}
	return ExitGeneral
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: sagax <command> [flags]

Commands:
  login [broker-url] [--token T]  Enroll this machine and store a client identity
  logout                          Delete the stored client identity
  token new [--ttl T] [--ca F]    Mint a one-time enrollment token
  ls [--json]                     List registered clusters and live status
  discover [--json]               Alias for ls
  status [--json]                 Show broker, identity, and cluster status
  use <cluster> [--print-path]    Write a session-scoped kubeconfig
  exec <cluster> [--stdin-file F] [--stdout-file F] -- <cmd...>
                                  Run a command with KUBECONFIG injected
  ssh ls [--json]                 List SSH targets and live status
  ssh use <target> [--user USER] [--allow-stale] [--mux]
                                  Write a session-scoped SSH config
  ssh cp [--user USER] [--allow-stale] [--mux] [-r] [-O] <src> <dst>
                                  Copy files between local machine and an SSH target
  ssh <target> [--user USER] [--allow-stale] [--mux] [--stdin-file F] [--stdout-file F] [-- <cmd...>]
                                  SSH into a target with a short-lived certificate
  ssh <target> --check [--json]   Probe node health over SSH (exit 6 when unhealthy)
  skill install [--scope user|project]
                                  Install the embedded SKILL.md
  skill print                     Print the embedded SKILL.md
  instructions [--scope user|project] [--write]
                                  Print or write the AGENTS.md contract
  rules print                     Print the bundled Codex approval rule
  rules install [--scope user|project]
                                  Write the rule under $CODEX_HOME/rules or .codex/rules
  version                         Print the version

Global flags (also available as SAGAX_* environment variables):
  --config        SAGAX_CONFIG_FILE
  --identity-dir  SAGAX_IDENTITY_DIR
  --broker-url    SAGAX_BROKER_URL
  --ca            SAGAX_CA_FILE
  --cert          SAGAX_CERT_FILE
  --key           SAGAX_KEY_FILE
  --server-name   SAGAX_TLS_SERVER_NAME
  --timeout       SAGAX_TIMEOUT
  --insecure      SAGAX_INSECURE   (allow a plaintext http:// broker; testing only)

Enrollment (first run only):
  SAGAX_ENROLL_TOKEN=<token> sagax login https://broker:8443
  The token is read from the environment so it never reaches argv. The broker
  returns a short-lived client certificate that is stored under
  ~/.config/sagax/identity and renewed automatically.

Configuration file: ~/.config/sagax/config.json (or $XDG_CONFIG_HOME/sagax/config.json).
Flags override environment variables, which override the config file, which
overrides built-in defaults.
`)
}

func printCommandUsage(w io.Writer, name, line string) {
	fmt.Fprintf(w, "Usage: %s\n", line)
	_ = name
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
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
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
