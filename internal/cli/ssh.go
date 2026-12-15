package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/sshca"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const defaultSSHUser = "root"

type sshCacheMeta struct {
	Target        string    `json:"target"`
	Host          string    `json:"host"`
	Port          int       `json:"port"`
	User          string    `json:"user"`
	HostKeyHash   string    `json:"host_key_hash"`
	IdentityHash  string    `json:"identity_hash"`
	CertExpiresAt time.Time `json:"cert_expires_at"`
}

func runSSH(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printSSHUsage(stderr)
		return ExitGeneral
	}
	switch args[0] {
	case "ls", "list":
		return runSSHList(ctx, opts, args[1:], stdout, stderr)
	case "use":
		return runSSHUse(ctx, opts, args[1:], stdout, stderr)
	case "cp":
		return runSSHCp(ctx, opts, args[1:], stdout, stderr)
	case "help", "--help", "-h":
		printSSHUsage(stdout)
		return ExitSuccess
	default:
		return runSSHExec(ctx, opts, args, stdout, stderr)
	}
}

func printSSHUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: sagax ssh <command>

Commands:
  ls [--json]                     List SSH targets and live status
  use <target> [--user USER] [--allow-stale] [--mux]
                                  Write a session-scoped SSH config and print its path
  cp [--user USER] [--allow-stale] [--mux] [-r] [-O] <src> <dst>
                                  Copy files to or from a target (<target>:<remote-path>)
  <target> [--user USER] [--allow-stale] [--mux] [--stdin-file F] [--stdout-file F] [-- <cmd...>]
                                  SSH into a target with a short-lived certificate
  <target> --check [--json] [--check-timeout DUR]
                                  Run a read-only node health check instead of a shell

The private key is generated per session under /tmp/sagax-<session>-ssh-<target>/
and never leaves this machine. The broker only signs the public key.

--allow-stale reaches a target whose heartbeat is stale or offline (node
recovery). The host key pin and the broker's SSH policy still apply.

--check reports whether PID 1 answers, plus load, memory, and root filesystem
usage. It exits 0 when the node is reachable with no critical finding, and 6
when it is unreachable or a check is critical. The probe is read-only.

--mux is opt-in and reuses one SSH connection for repeated commands to the same
target. While the master is alive (--mux-persist, default 60s, max 5m), the
short-lived certificate's expiry does not affect new channels over it.
`)
}

func runSSHList(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("ssh ls", opts, stderr)
	jsonOut := fs.Bool("json", false, "emit compact JSON")
	fs.Usage = func() { printCommandUsage(stderr, "ssh ls", "sagax ssh ls [--json]") }
	if err := fs.Parse(args); err != nil {
		return ExitGeneral
	}
	if fs.NArg() != 0 {
		printCommandUsage(stderr, "ssh ls", "sagax ssh ls [--json]")
		return ExitGeneral
	}
	c, code := dialBroker(ctx, opts, stderr)
	if c == nil {
		return code
	}
	targets, err := c.SSHTargets(ctx)
	if err != nil {
		printAPIError(stdout, stderr, err)
		return exitCodeFor(err)
	}
	if *jsonOut || !isTerminal(stdout) {
		writeCompactJSON(stdout, targets)
		return ExitSuccess
	}
	printSSHTargetTable(stdout, targets)
	return ExitSuccess
}

func runSSHUse(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("ssh use", opts, stderr)
	user := fs.String("user", defaultSSHUser, "SSH login user (must be offered by the target and allowed by policy)")
	force := fs.Bool("force", false, "request a new certificate even if the cached one is still valid")
	allowStale := fs.Bool("allow-stale", false, "use the target even if its heartbeat is stale or offline (node recovery)")
	mux, muxPersist := addSSHMuxFlags(fs)
	usage := "sagax ssh use <target> [--user USER] [--force] [--allow-stale] [--mux [--mux-persist DUR]]"
	fs.Usage = func() { printCommandUsage(stderr, "ssh use", usage) }
	targetName, err := parseSSHCommand(fs, args)
	if err != nil {
		printCommandUsage(stderr, "ssh use", usage)
		return ExitGeneral
	}
	muxSettings, err := resolveSSHMux(*mux, *muxPersist)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	configPath, _, target, code := sshUsePath(ctx, opts, targetName, *user, *force, *allowStale, muxSettings, stdout, stderr)
	if code != ExitSuccess {
		return code
	}
	fmt.Fprintln(stdout, configPath)
	fmt.Fprintf(stderr, "sagax: SSH target %q is %s; user=%s\n", targetName, target.Status, *user)
	if muxSettings.Enabled {
		fmt.Fprintf(stderr, "sagax: SSH mux enabled; idle master persists for %s\n", muxSettings.Persist)
	}
	fmt.Fprintf(stderr, "sagax: SSH_CONFIG=%s\n", configPath)
	return ExitSuccess
}

func runSSHExec(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		printSSHUsage(stderr)
		return ExitGeneral
	}
	targetName := args[0]
	rest := args[1:]
	var cmdArgs []string
	if idx := indexOf(rest, "--"); idx >= 0 {
		cmdArgs = rest[idx+1:]
		rest = rest[:idx]
	}
	fs := newFlagSet("ssh", opts, stderr)
	user := fs.String("user", defaultSSHUser, "SSH login user")
	force := fs.Bool("force", false, "request a new certificate even if the cached one is still valid")
	allowStale := fs.Bool("allow-stale", false, "use the target even if its heartbeat is stale or offline (node recovery)")
	mux, muxPersist := addSSHMuxFlags(fs)
	var ioOpts childIOOptions
	addChildIOFlags(fs, &ioOpts)
	check := fs.Bool("check", false, "run a read-only node health check instead of a shell or command")
	checkTimeout := fs.Duration("check-timeout", defaultSSHCheckTimeout, "overall deadline for --check")
	jsonOut := fs.Bool("json", false, "emit compact JSON for --check (default when stdout is not a TTY)")
	usage := "sagax ssh <target> [--user USER] [--allow-stale] [--mux [--mux-persist DUR]] [--stdin-file FILE] [--stdout-file FILE] [--check [--check-timeout DUR] [--json]] [-- <command...>]"
	fs.Usage = func() { printCommandUsage(stderr, "ssh", usage) }
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitSuccess
		}
		return ExitGeneral
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "sagax: unexpected arguments: %v\n", fs.Args())
		return ExitGeneral
	}
	if err := validateChildIOFlags(fs, ioOpts); err != nil {
		printLocalError(stderr, err)
		printCommandUsage(stderr, "ssh", usage)
		return ExitGeneral
	}
	if err := validateSSHExecFlags(fs, *check, *mux, *checkTimeout, ioOpts, cmdArgs); err != nil {
		printLocalError(stderr, err)
		printCommandUsage(stderr, "ssh", usage)
		return ExitGeneral
	}
	muxSettings, err := resolveSSHMux(*mux, *muxPersist)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if *check {
		return runSSHCheck(ctx, opts, targetName, *user, *allowStale, *checkTimeout, *jsonOut || !isTerminal(stdout), stdout, stderr)
	}
	stdinFile, err := openChildStdin(ioOpts)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if stdinFile != nil {
		defer func() { _ = stdinFile.Close() }()
	}
	configPath, socketPath, _, code := sshUsePath(ctx, opts, targetName, *user, *force, *allowStale, muxSettings, stdout, stderr)
	if code != ExitSuccess {
		return code
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		printLocalError(stderr, fmt.Errorf("ssh client not found in PATH: %w", err))
		return ExitGeneral
	}
	if muxSettings.Enabled {
		cleanStaleMuxSocket(sshBin, configPath, targetName, socketPath)
	}
	stdoutFile, err := openChildStdout(ioOpts, stdinFile)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	cmd := exec.Command(sshBin, "-F", configPath, targetName)
	cmd.Args = append(cmd.Args, cmdArgs...)
	cmd.Env = filteredEnv()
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
	return childExitCode(runErr, stderr, "ssh")
}

// validateSSHExecFlags rejects the combinations --check cannot use.
func validateSSHExecFlags(fs *flag.FlagSet, check, mux bool, checkTimeout time.Duration, ioOpts childIOOptions, cmdArgs []string) error {
	if !check {
		var requires []string
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "json" || f.Name == "check-timeout" {
				requires = append(requires, "--"+f.Name)
			}
		})
		if len(requires) == 1 {
			return fmt.Errorf("%s requires --check", requires[0])
		}
		if len(requires) > 1 {
			return fmt.Errorf("%s require --check", strings.Join(requires, " and "))
		}
		return nil
	}
	if len(cmdArgs) > 0 {
		return errors.New("--check cannot be combined with a command")
	}
	if mux {
		return errors.New("--check cannot be combined with --mux")
	}
	if ioOpts.StdinFile != "" {
		return errors.New("--check cannot be combined with --stdin-file")
	}
	if ioOpts.StdoutFile != "" {
		return errors.New("--check cannot be combined with --stdout-file")
	}
	if checkTimeout <= 0 {
		return errors.New("--check-timeout must be positive")
	}
	return nil
}

func parseSSHCommand(fs *flag.FlagSet, args []string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("target is required")
	}
	if !strings.HasPrefix(args[0], "-") {
		target := args[0]
		if err := fs.Parse(args[1:]); err != nil {
			return "", err
		}
		if fs.NArg() != 0 {
			return "", fmt.Errorf("unexpected arguments: %v", fs.Args())
		}
		return target, nil
	}
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("exactly one target is required")
	}
	return fs.Arg(0), nil
}

// sshUsePath materializes a session-scoped SSH config, reusing a cached
// certificate while it has more than five minutes left and the target's host
// key has not changed. With allowStale the heartbeat circuit-breaker is
// skipped for stale and offline targets.
func sshUsePath(ctx context.Context, opts *Options, targetName, user string, force, allowStale bool, mux sshMuxSettings, stdout, stderr io.Writer) (string, string, api.SSHTarget, int) {
	c, code := dialBroker(ctx, opts, stderr)
	if c == nil {
		return "", "", api.SSHTarget{}, code
	}
	targets, err := c.SSHTargets(ctx)
	if err != nil {
		printAPIError(stdout, stderr, err)
		return "", "", api.SSHTarget{}, exitCodeFor(err)
	}
	var target api.SSHTarget
	found := false
	for _, candidate := range targets {
		if candidate.Name == targetName {
			target = candidate
			found = true
			break
		}
	}
	if !found {
		e := api.Error{
			Error:          api.ErrorSSHTargetNotFound,
			Message:        fmt.Sprintf("SSH target '%s' is not registered in sagaxd", targetName),
			HealthyTargets: healthySSHTargetNames(targets),
		}
		printSSHError(stdout, stderr, e)
		return "", "", api.SSHTarget{}, ExitClusterNotFound
	}
	if target.Status != api.StatusHealthy && !allowStale {
		lastSeen := target.LastSeenAt
		e := api.Error{
			Error:          api.ErrorSSHTargetUnavailable,
			Status:         target.Status,
			LastSeenAt:     &lastSeen,
			Message:        fmt.Sprintf("SSH target '%s' is %s; it may be destroyed or network-isolated", target.Name, target.Status),
			HealthyTargets: healthySSHTargetNames(targets),
		}
		printSSHError(stdout, stderr, e)
		return "", "", api.SSHTarget{}, ExitClusterUnavailable
	}
	if strings.TrimSpace(target.HostKey) == "" {
		lastSeen := target.LastSeenAt
		e := api.Error{
			Error:          api.ErrorSSHHostKeyUnavailable,
			Status:         target.Status,
			LastSeenAt:     &lastSeen,
			Message:        fmt.Sprintf("SSH target '%s' has not reported a host key", target.Name),
			HealthyTargets: healthySSHTargetNames(targets),
		}
		printSSHError(stdout, stderr, e)
		return "", "", api.SSHTarget{}, ExitClusterUnavailable
	}
	if target.Status != api.StatusHealthy {
		fmt.Fprintf(stderr, "sagax: warning: SSH target %q is %s (last seen %s); continuing because --allow-stale was given\n",
			target.Name, target.Status, age(target.LastSeenAt))
	}
	dir, err := sshSessionDir(target.Name, stdout)
	if err != nil {
		printLocalError(stderr, err)
		return "", "", api.SSHTarget{}, ExitGeneral
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		printLocalError(stderr, fmt.Errorf("create SSH session directory: %w", err))
		return "", "", api.SSHTarget{}, ExitGeneral
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		printLocalError(stderr, fmt.Errorf("chmod SSH session directory: %w", err))
		return "", "", api.SSHTarget{}, ExitGeneral
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	certPath := keyPath + "-cert.pub"
	configPath := filepath.Join(dir, "config")
	knownHostsPath := filepath.Join(dir, "known_hosts")
	metaPath := filepath.Join(dir, "meta.json")
	idHash := identityHash(opts.CertFile)
	socketPath := ""
	if mux.Enabled {
		var err error
		socketPath, err = sshMuxSocketPath(opts.BrokerURL, target, user, idHash, stdout)
		if err != nil {
			printLocalError(stderr, err)
			return "", "", api.SSHTarget{}, ExitGeneral
		}
		if err := prepareSSHMuxDir(socketPath); err != nil {
			printLocalError(stderr, err)
			return "", "", api.SSHTarget{}, ExitGeneral
		}
	}
	if !force && sshCacheValid(metaPath, certPath, knownHostsPath, target, user, idHash) {
		if _, err := os.Stat(keyPath); err == nil {
			// Reuse the certificate; the config is rewritten because the mux
			// settings are chosen per invocation.
			if err := writeSSHConfigFile(configPath, keyPath, certPath, knownHostsPath, target, user, mux, socketPath); err != nil {
				printLocalError(stderr, err)
				return "", "", api.SSHTarget{}, ExitGeneral
			}
			return configPath, socketPath, target, ExitSuccess
		}
	}
	publicLine, err := ensureSSHKey(keyPath)
	if err != nil {
		printLocalError(stderr, err)
		return "", "", api.SSHTarget{}, ExitGeneral
	}
	resp, err := c.SignSSH(ctx, api.SSHSignRequest{
		Target:     target.Name,
		PublicKey:  publicLine,
		Principals: []string{user},
		AllowStale: allowStale,
	})
	if err != nil {
		printAPIError(stdout, stderr, err)
		if allowStale {
			printAllowStaleHint(stderr, err)
		}
		return "", "", api.SSHTarget{}, exitCodeFor(err)
	}
	if err := writeSSHSessionFiles(configPath, knownHostsPath, metaPath, certPath, target, user, idHash, mux, socketPath, resp); err != nil {
		printLocalError(stderr, err)
		return "", "", api.SSHTarget{}, ExitGeneral
	}
	if force && mux.Enabled {
		if sshBin, lookErr := exec.LookPath("ssh"); lookErr == nil {
			stopMuxMaster(sshBin, configPath, target.Name)
		}
	}
	return configPath, socketPath, target, ExitSuccess
}

// printAllowStaleHint explains the one failure --allow-stale can add: a broker
// that predates the allow_stale request field rejects it as unknown input.
func printAllowStaleHint(w io.Writer, err error) {
	var ae *brokerclient.APIError
	if errors.As(err, &ae) && ae.Code == api.ErrorInvalidRequest && strings.Contains(ae.Message, "allow_stale") {
		fmt.Fprintln(w, "sagax: this broker is older than the CLI and does not support --allow-stale; upgrade sagaxd")
	}
}

func writeSSHSessionFiles(configPath, knownHostsPath, metaPath, certPath string, target api.SSHTarget, user, idHash string, mux sshMuxSettings, socketPath string, resp *api.SSHSignResponse) error {
	hostPub, _, err := sshca.ParseHostKey(target.HostKey)
	if err != nil {
		return fmt.Errorf("parse host key for %s: %w", target.Name, err)
	}
	port := target.Port
	if port == 0 {
		port = 22
	}
	address := knownhosts.Normalize(net.JoinHostPort(target.Host, strconv.Itoa(port)))
	knownHosts := knownhosts.Line([]string{address}, hostPub) + "\n"
	if err := atomicWriteFile(knownHostsPath, []byte(knownHosts), 0o600); err != nil {
		return err
	}
	if err := atomicWriteFile(certPath, []byte(strings.TrimSpace(resp.Certificate)+"\n"), 0o600); err != nil {
		return err
	}
	if err := writeSSHConfigFile(configPath, keyPathForConfig(certPath), certPath, knownHostsPath, target, user, mux, socketPath); err != nil {
		return err
	}
	meta := sshCacheMeta{
		Target:        target.Name,
		Host:          target.Host,
		Port:          port,
		User:          user,
		HostKeyHash:   hostKeyHash(target.HostKey),
		IdentityHash:  idHash,
		CertExpiresAt: resp.ExpiresAt,
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(metaPath, data, 0o600)
}

// writeSSHConfigFile renders the per-invocation SSH client config. It is
// rewritten even when the cached certificate is reused, so toggling --mux
// takes effect without re-signing the public key.
func writeSSHConfigFile(configPath, keyPath, certPath, knownHostsPath string, target api.SSHTarget, user string, mux sshMuxSettings, socketPath string) error {
	port := target.Port
	if port == 0 {
		port = 22
	}
	var b strings.Builder
	hostPatterns := target.Name
	if target.Name != sshCPHostAlias {
		hostPatterns += " " + sshCPHostAlias
	}
	fmt.Fprintf(&b, "Host %s\n", hostPatterns)
	fmt.Fprintf(&b, "  HostName %s\n", target.Host)
	fmt.Fprintf(&b, "  Port %d\n", port)
	fmt.Fprintf(&b, "  User %s\n", user)
	fmt.Fprintf(&b, "  IdentityFile %s\n", keyPath)
	fmt.Fprintf(&b, "  CertificateFile %s\n", certPath)
	b.WriteString("  IdentitiesOnly yes\n")
	fmt.Fprintf(&b, "  UserKnownHostsFile %s\n", knownHostsPath)
	b.WriteString("  GlobalKnownHostsFile /dev/null\n")
	b.WriteString("  StrictHostKeyChecking yes\n")
	b.WriteString("  UpdateHostKeys no\n")
	b.WriteString("  PreferredAuthentications publickey\n")
	b.WriteString("  PasswordAuthentication no\n")
	b.WriteString("  KbdInteractiveAuthentication no\n")
	b.WriteString("  ConnectTimeout 10\n")
	if mux.Enabled {
		fmt.Fprintf(&b, "  ControlMaster auto\n")
		fmt.Fprintf(&b, "  ControlPath %s\n", socketPath)
		fmt.Fprintf(&b, "  ControlPersist %d\n", muxControlSeconds(mux.Persist))
		b.WriteString("  ServerAliveInterval 15\n")
		b.WriteString("  ServerAliveCountMax 3\n")
		b.WriteString("  TCPKeepAlive yes\n")
	} else {
		b.WriteString("  ControlMaster no\n")
	}
	return atomicWriteFile(configPath, []byte(b.String()), 0o600)
}

func keyPathForConfig(certPath string) string {
	return strings.TrimSuffix(certPath, "-cert.pub")
}

func ensureSSHKey(keyPath string) (string, error) {
	pubPath := keyPath + ".pub"
	if data, err := os.ReadFile(keyPath); err == nil && len(data) > 0 {
		if pubData, err := os.ReadFile(pubPath); err == nil {
			if line := strings.TrimSpace(string(pubData)); line != "" {
				return line, nil
			}
		}
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			return "", fmt.Errorf("parse existing SSH session key: %w", err)
		}
		line := sshca.PublicKeyLine(signer.PublicKey())
		if err := atomicWriteFile(pubPath, []byte(line+"\n"), 0o644); err != nil {
			return "", err
		}
		return line, nil
	}
	privatePEM, publicLine, err := sshca.GenerateKey()
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(keyPath, privatePEM, 0o600); err != nil {
		return "", err
	}
	if err := atomicWriteFile(pubPath, []byte(publicLine+"\n"), 0o644); err != nil {
		return "", err
	}
	return publicLine, nil
}

func sshCacheValid(metaPath, certPath, knownHostsPath string, target api.SSHTarget, user, idHash string) bool {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var meta sshCacheMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return false
	}
	if meta.Target != target.Name || meta.Host != target.Host || meta.Port != target.Port || meta.User != user {
		return false
	}
	if meta.HostKeyHash != hostKeyHash(target.HostKey) {
		return false
	}
	if meta.IdentityHash != idHash {
		return false
	}
	if time.Until(meta.CertExpiresAt) <= 5*time.Minute {
		return false
	}
	for _, path := range []string{certPath, knownHostsPath} {
		if _, err := os.Stat(path); err != nil {
			return false
		}
	}
	return true
}

func sshSessionDir(target string, stdout io.Writer) (string, error) {
	sid, err := sessionID(stdout)
	if err != nil {
		return "", err
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("sagax-%s-ssh-%s", sanitize(sid), sanitize(target))), nil
}

func identityHash(certFile string) string {
	if certFile == "" {
		return ""
	}
	data, err := os.ReadFile(certFile)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hostKeyHash(hostKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(hostKey)))
	return hex.EncodeToString(sum[:])
}

func healthySSHTargetNames(targets []api.SSHTarget) []string {
	out := make([]string, 0, len(targets))
	for _, target := range targets {
		if target.Status == api.StatusHealthy {
			out = append(out, target.Name)
		}
	}
	return out
}

func printSSHTargetTable(w io.Writer, targets []api.SSHTarget) {
	if len(targets) == 0 {
		fmt.Fprintln(w, "No SSH targets registered.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tCLUSTER/GROUP\tNODE\tSTATUS\tLAST_SEEN\tHOST\tPORT\tUSERS\tHOST_KEY\tLABELS")
	for _, target := range targets {
		labels := make([]string, 0, len(target.Labels))
		for k, v := range target.Labels {
			labels = append(labels, k+"="+v)
		}
		sort.Strings(labels)
		scope := target.ClusterName
		if scope == "" {
			scope = target.Group
		}
		if scope == "" {
			scope = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
			target.Name, scope, target.NodeName, target.Status, age(target.LastSeenAt),
			target.Host, target.Port, strings.Join(target.Users, ","), sshFingerprint(target.HostKey), strings.Join(labels, ","))
	}
	_ = tw.Flush()
}

func sshFingerprint(hostKey string) string {
	if strings.TrimSpace(hostKey) == "" {
		return "-"
	}
	pub, _, err := sshca.ParseHostKey(hostKey)
	if err != nil {
		return "invalid"
	}
	return ssh.FingerprintSHA256(pub)
}

func printSSHError(stdout, stderr io.Writer, e api.Error) {
	if e.HealthyTargets == nil {
		e.HealthyTargets = []string{}
	}
	writeCompactJSON(stdout, e)
	fmt.Fprintf(stderr, "sagax: %s\n", e.Message)
	if e.LastSeenAt != nil {
		fmt.Fprintf(stderr, "sagax: last_seen_at=%s\n", e.LastSeenAt.Format(time.RFC3339))
	}
	if len(e.HealthyTargets) > 0 {
		fmt.Fprintf(stderr, "sagax: healthy SSH targets: %s\n", strings.Join(e.HealthyTargets, ", "))
	}
}

func indexOf(values []string, want string) int {
	for i, v := range values {
		if v == want {
			return i
		}
	}
	return -1
}
