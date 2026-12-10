package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Verdicts of `sagax ssh <target> --check`.
const (
	sshVerdictOK          = "ok"
	sshVerdictDegraded    = "degraded"
	sshVerdictCritical    = "critical"
	sshVerdictUnreachable = "unreachable"
	sshVerdictError       = "error"
)

// Statuses of one check inside a report.
const (
	sshCheckOK       = "ok"
	sshCheckWarning  = "warning"
	sshCheckCritical = "critical"
	sshCheckUnknown  = "unknown"
)

const (
	sshCheckBegin = "sagax-check begin"
	sshCheckEnd   = "sagax-check end"

	// defaultSSHCheckTimeout bounds the whole probe: TCP connect, login, and
	// the remote script. A node whose PID 1 is unresponsive can take tens of
	// seconds to open a session because pam_systemd waits for logind, so the
	// default is far above a normal sub-second login.
	defaultSSHCheckTimeout = 60 * time.Second
	// sshCheckSystemdTimeout bounds each systemctl call on the node. A PID 1
	// that does not answer within it is reported as unresponsive.
	sshCheckSystemdTimeout = 10 * time.Second
	// sshCheckDiskTimeout bounds df, which can block on a hung filesystem.
	sshCheckDiskTimeout = 5 * time.Second
	// sshCheckSlowLogin flags a session that took this long to open.
	sshCheckSlowLogin = 30 * time.Second

	// sshCheckMemCriticalKB mirrors the kubelet's default hard eviction
	// threshold (memory.available<100Mi).
	sshCheckMemCriticalKB = int64(100 * 1024)
	// sshCheckMemWarnPct is the MemAvailable share below which memory is a
	// warning.
	sshCheckMemWarnPct = 5.0
	// Root filesystem use at or above these percentages is a warning or
	// critical. 85% is the kubelet's default image GC high watermark.
	sshCheckDiskWarnPct = 85
	sshCheckDiskCritPct = 95

	// sshCheckExitStatus is what OpenSSH returns when it could not connect
	// or authenticate.
	sshCheckExitStatus = 255

	// sshProbeOutputLimit caps the output kept from the remote probe so a
	// misbehaving target cannot make the CLI buffer without bound.
	sshProbeOutputLimit = 256 * 1024
)

// sshCheckScriptTemplate is the probe `sagax ssh <target> --check` sends on
// stdin to `sh -s`. It is read-only POSIX sh: nothing is uploaded, and the
// parts that do not use systemd or procps tooling work without them. Facts
// are emitted as key=value lines between two markers, so the client ignores
// login banners and detects a probe that never finished. Every call that
// could block on a sick node runs under timeout.
const sshCheckScriptTemplate = `# Sent on stdin by: sagax ssh <target> --check
printf '%s\n' 'sagax-check begin'
sc_start=$(date +%s)
sc_v() { printf '%s=%s\n' "$1" "$2"; }
sc_v pid1_state "$(awk '/^State:/{print $2; exit}' /proc/1/status 2>/dev/null | tr -cd 'A-Za-z' | cut -c1-8)"
sc_v uptime_s "$(awk '{print int($1)}' /proc/uptime 2>/dev/null | tr -cd '0-9')"
set -- $(cat /proc/loadavg 2>/dev/null)
sc_v load1 "$(printf '%s' "$1" | tr -cd '0-9.' | cut -c1-16)"
sc_v procs_running "$(printf '%s' "${4%%/*}" | tr -cd '0-9')"
sc_v procs_total "$(printf '%s' "${4##*/}" | tr -cd '0-9')"
sc_cpus=$(getconf _NPROCESSORS_ONLN 2>/dev/null </dev/null | tr -cd '0-9' | cut -c1-8)
[ -n "$sc_cpus" ] || sc_cpus=$(grep -c '^processor' /proc/cpuinfo 2>/dev/null </dev/null | tr -cd '0-9' | cut -c1-8)
sc_v cpus "$sc_cpus"
awk '/^MemTotal:/{t=$2} /^MemAvailable:/{a=$2} END{printf "mem_total_kb=%d\nmem_avail_kb=%d\n", t+0, a+0}' /proc/meminfo 2>/dev/null
sc_v disk_root_pct "$(timeout -s KILL @DISK_TIMEOUT@ df -P / 2>/dev/null </dev/null | awk 'END{print $5}' | tr -cd '0-9' | cut -c1-8)"
awk '{s=substr($0,index($0,")")+2,1); if(s=="D")d++; else if(s=="Z")z++} END{printf "d_state=%d\nzombies=%d\n",d+0,z+0}' /proc/[0-9]*/stat 2>/dev/null
if command -v timeout >/dev/null 2>&1 && command -v systemctl >/dev/null 2>&1; then
	sc_state=$(timeout -s KILL @SYSTEMD_TIMEOUT@ systemctl is-system-running 2>/dev/null </dev/null)
	sc_v systemd_rc "$?"
	set -- $sc_state
	sc_systemd="$(printf '%s' "$1" | tr -cd 'a-z-' | cut -c1-32)"
	sc_v systemd "$sc_systemd"
	case "$sc_systemd" in
	degraded|starting|stopping|initializing|reloading)
		sc_v failed_units "$(timeout -s KILL @SYSTEMD_TIMEOUT@ systemctl --failed --no-legend --plain --no-pager 2>/dev/null </dev/null | wc -l | tr -cd '0-9' | cut -c1-8)" ;;
	esac
fi
sc_v probe_s "$(( $(date +%s) - sc_start ))"
printf '%s\n' 'sagax-check end'
exit 0
`

// sshProbeFactKeys is the allowlist of facts the client accepts from the
// probe; unknown keys are dropped.
var sshProbeFactKeys = map[string]bool{
	"pid1_state": true, "uptime_s": true, "load1": true, "procs_running": true,
	"procs_total": true, "cpus": true, "mem_total_kb": true, "mem_avail_kb": true,
	"disk_root_pct": true, "d_state": true, "zombies": true, "systemd": true,
	"systemd_rc": true, "failed_units": true, "probe_s": true,
}

// sshCheckFacts are the raw values the probe read on the node. Nil pointers
// mean the probe could not read that value; they are omitted from the JSON.
type sshCheckFacts struct {
	PID1State    string   `json:"pid1_state,omitempty"`
	UptimeS      *int64   `json:"uptime_s,omitempty"`
	CPUs         *int64   `json:"cpus,omitempty"`
	Load1        *float64 `json:"load1,omitempty"`
	ProcsRunning *int64   `json:"procs_running,omitempty"`
	ProcsTotal   *int64   `json:"procs_total,omitempty"`
	MemTotalKB   *int64   `json:"mem_total_kb,omitempty"`
	MemAvailKB   *int64   `json:"mem_avail_kb,omitempty"`
	DiskRootPct  *int64   `json:"disk_root_pct,omitempty"`
	DState       *int64   `json:"d_state,omitempty"`
	Zombies      *int64   `json:"zombies,omitempty"`
	// Systemd is the state systemctl is-system-running reported, or
	// "unresponsive" when PID 1 did not answer in time.
	Systemd     string `json:"systemd,omitempty"`
	FailedUnits *int64 `json:"failed_units,omitempty"`
	// ProbeS is how long the remote part of the probe took.
	ProbeS *int64 `json:"probe_s,omitempty"`
}

type sshCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Value  string `json:"value,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// sshCheckReport is the JSON result of `sagax ssh <target> --check`.
type sshCheckReport struct {
	Target       string        `json:"target"`
	ClusterName  string        `json:"cluster_name,omitempty"`
	NodeName     string        `json:"node_name,omitempty"`
	Host         string        `json:"host"`
	Port         int           `json:"port,omitempty"`
	User         string        `json:"user"`
	TargetStatus string        `json:"target_status"`
	AllowStale   bool          `json:"allow_stale,omitempty"`
	Verdict      string        `json:"verdict"`
	Reachable    bool          `json:"reachable"`
	DurationMS   int64         `json:"duration_ms"`
	Error        string        `json:"error,omitempty"`
	CheckedAt    time.Time     `json:"checked_at"`
	Checks       []sshCheck    `json:"checks"`
	Facts        sshCheckFacts `json:"facts"`
}

// runSSHCheck runs the read-only node probe over SSH and reports a verdict.
// Broker-level failures keep their exit codes. A completed probe exits 0 for
// ok or degraded and ExitSSHCheckFailed for unreachable or critical.
func runSSHCheck(ctx context.Context, opts *Options, targetName, user string, allowStale bool, timeout time.Duration, jsonOut bool, stdout, stderr io.Writer) int {
	configPath, _, target, code := sshUsePath(ctx, opts, targetName, user, false, allowStale, sshMuxSettings{}, stdout, stderr)
	if code != ExitSuccess {
		return code
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		printLocalError(stderr, fmt.Errorf("ssh client not found in PATH: %w", err))
		return ExitGeneral
	}
	port := target.Port
	if port == 0 {
		port = 22
	}
	report := sshCheckReport{
		Target:       target.Name,
		ClusterName:  target.ClusterName,
		NodeName:     target.NodeName,
		Host:         target.Host,
		Port:         port,
		User:         user,
		TargetStatus: target.Status,
		AllowStale:   allowStale,
		Verdict:      sshVerdictOK,
		CheckedAt:    time.Now().UTC(),
		Checks:       []sshCheck{},
	}
	res := runSSHProbe(ctx, sshBin, configPath, target.Name,
		sshCheckScript(sshCheckSystemdTimeout, sshCheckDiskTimeout), timeout)
	report.DurationMS = res.Duration.Milliseconds()
	assessSSHProbe(&report, res, timeout)
	if jsonOut || !isTerminal(stdout) {
		writeCompactJSON(stdout, report)
	} else {
		printSSHCheckReport(stdout, &report)
	}
	switch report.Verdict {
	case sshVerdictCritical, sshVerdictUnreachable:
		return ExitSSHCheckFailed
	case sshVerdictError:
		return ExitGeneral
	}
	return ExitSuccess
}

// sshProbeResult is the outcome of one OpenSSH run.
type sshProbeResult struct {
	Stdout string
	Stderr string
	// ExitCode is -1 when ssh was killed by a signal, for example by the
	// deadline of the probe.
	ExitCode int
	// Err is set when ssh could not be run or waited for at all.
	Err      error
	TimedOut bool
	Duration time.Duration
}

// runSSHProbe feeds the probe to `sh -s` over SSH. Stdin carries the script,
// so it needs no quoting and uploads no file to the node.
func runSSHProbe(ctx context.Context, sshBin, configPath, targetName, script string, timeout time.Duration) sshProbeResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshBin, "-F", configPath, "-o", "BatchMode=yes", targetName, "sh", "-s")
	// Killing ssh on the deadline is not enough if something it spawned still
	// holds the output pipes; do not let that outlive the deadline for long.
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = filteredEnv()
	var out, errOut cappedBuffer
	out.limit = sshProbeOutputLimit
	errOut.limit = sshProbeOutputLimit
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	started := time.Now()
	err := cmd.Run()
	res := sshProbeResult{
		Stdout:   out.String(),
		Stderr:   errOut.String(),
		ExitCode: -1,
		TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
		Duration: time.Since(started),
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		res.ExitCode = 0
	case errors.As(err, &exitErr):
		res.ExitCode = exitErr.ExitCode()
	default:
		res.Err = err
	}
	return res
}

// cappedBuffer keeps at most limit bytes and reports the rest as written.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() >= b.limit {
		return len(p), nil
	}
	if remain := b.limit - b.buf.Len(); len(p) > remain {
		_, _ = b.buf.Write(p[:remain])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) String() string { return b.buf.String() }

// assessSSHProbe classifies the run and fills in the report's checks and
// verdict. A probe that started proves the session was opened; a probe that
// did not finish means the node is too sick to complete it.
func assessSSHProbe(report *sshCheckReport, res sshProbeResult, timeout time.Duration) {
	raw, started, completed := parseSSHProbeOutput(res.Stdout)
	failed := func(verdict, value, message string) {
		report.Verdict = verdict
		report.Error = message
		report.Checks = []sshCheck{{Name: "ssh", Status: sshCheckCritical, Value: value, Detail: message}}
	}
	switch {
	case started && completed:
		facts := newSSHCheckFacts(raw)
		login := res.Duration
		if facts.ProbeS != nil {
			if login -= time.Duration(*facts.ProbeS) * time.Second; login < 0 {
				login = 0
			}
		}
		conn := sshCheck{Name: "ssh", Status: sshCheckOK, Value: fmt.Sprintf("connected in %s", roundSSHDuration(login))}
		if login >= sshCheckSlowLogin {
			conn.Detail = "slow login: PAM or logind may be stalled"
		}
		report.Reachable = true
		report.Facts = facts
		report.Checks = append(report.Checks, conn)
		report.Checks = append(report.Checks, evaluateSSHCheck(facts)...)
		report.Verdict = verdictForChecks(report.Checks)
	case started:
		if res.TimedOut {
			report.Error = fmt.Sprintf("the probe did not finish within %s", timeout)
		} else {
			report.Error = fmt.Sprintf("the probe stopped early (ssh exit status %s)", sshExitStatusText(res.ExitCode))
		}
		report.Reachable = true
		report.Verdict = sshVerdictCritical
		report.Checks = []sshCheck{{Name: "ssh", Status: sshCheckCritical, Value: "connected", Detail: report.Error}}
	case res.TimedOut:
		failed(sshVerdictUnreachable, "unreachable", fmt.Sprintf("no response within %s", timeout))
	case res.Err != nil:
		failed(sshVerdictError, "failed", fmt.Sprintf("could not run ssh: %v", res.Err))
	case res.ExitCode == sshCheckExitStatus:
		failed(sshVerdictUnreachable, "unreachable", sshErrorLine(res.Stderr))
	default:
		failed(sshVerdictError, "failed",
			fmt.Sprintf("the target did not run the check probe (ssh exit status %s)", sshExitStatusText(res.ExitCode)))
	}
}

// parseSSHProbeOutput returns the facts between the markers, and whether the
// probe started and completed. Output outside the markers, such as login
// banners, is ignored.
func parseSSHProbeOutput(out string) (facts map[string]string, started, completed bool) {
	facts = make(map[string]string)
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 4096), 64*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case !started && line == sshCheckBegin:
			started = true
		case !started:
			// Login banners and other output before the probe are dropped.
		case line == sshCheckEnd:
			return facts, started, true
		default:
			if key, value, ok := strings.Cut(line, "="); ok && sshProbeFactKeys[key] {
				facts[key] = cleanProbeValue(value, 64)
			}
		}
	}
	return facts, started, false
}

// sshCheckScript renders the probe with the given per-command timeouts.
func sshCheckScript(systemdTimeout, diskTimeout time.Duration) string {
	return strings.NewReplacer(
		"@SYSTEMD_TIMEOUT@", strconv.Itoa(wholeSeconds(systemdTimeout)),
		"@DISK_TIMEOUT@", strconv.Itoa(wholeSeconds(diskTimeout)),
	).Replace(sshCheckScriptTemplate)
}

// wholeSeconds never returns zero because `timeout 0` means no timeout.
func wholeSeconds(d time.Duration) int {
	if d < time.Second {
		return 1
	}
	return int(d / time.Second)
}

// cleanProbeValue drops control characters and bounds the length of a value
// that came from the node.
func cleanProbeValue(value string, maxRunes int) string {
	value = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(value))
	if runes := []rune(value); len(runes) > maxRunes {
		value = string(runes[:maxRunes])
	}
	return value
}

func newSSHCheckFacts(raw map[string]string) sshCheckFacts {
	return sshCheckFacts{
		PID1State:    raw["pid1_state"],
		UptimeS:      probeInt(raw, "uptime_s"),
		CPUs:         probeInt(raw, "cpus"),
		Load1:        probeFloat(raw, "load1"),
		ProcsRunning: probeInt(raw, "procs_running"),
		ProcsTotal:   probeInt(raw, "procs_total"),
		MemTotalKB:   probeInt(raw, "mem_total_kb"),
		MemAvailKB:   probeInt(raw, "mem_avail_kb"),
		DiskRootPct:  probeInt(raw, "disk_root_pct"),
		DState:       probeInt(raw, "d_state"),
		Zombies:      probeInt(raw, "zombies"),
		Systemd:      systemdCheckState(raw),
		FailedUnits:  probeInt(raw, "failed_units"),
		ProbeS:       probeInt(raw, "probe_s"),
	}
}

func probeInt(raw map[string]string, key string) *int64 {
	n, err := strconv.ParseInt(raw[key], 10, 64)
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

func probeFloat(raw map[string]string, key string) *float64 {
	f, err := strconv.ParseFloat(raw[key], 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return nil
	}
	return &f
}

// systemdCheckState maps the raw systemctl output to a state. 124 means
// timeout expired and 137 means it had to use SIGKILL.
func systemdCheckState(raw map[string]string) string {
	if state := raw["systemd"]; state != "" {
		return state
	}
	if rc, _ := strconv.Atoi(raw["systemd_rc"]); rc == 124 || rc == 137 {
		return "unresponsive"
	}
	return ""
}

// evaluateSSHCheck turns facts into checks. Only findings that make a node
// hard to reason about or to recover are critical; states an operator should
// look at but can work with are warnings.
func evaluateSSHCheck(f sshCheckFacts) []sshCheck {
	return []sshCheck{systemdSSHCheck(f), loadSSHCheck(f), memorySSHCheck(f), diskSSHCheck(f)}
}

func systemdSSHCheck(f sshCheckFacts) sshCheck {
	c := sshCheck{Name: "systemd", Status: sshCheckUnknown, Value: f.Systemd}
	switch f.Systemd {
	case "running":
		c.Status = sshCheckOK
	case "degraded":
		c.Status = sshCheckWarning
		c.Detail = "failed units present"
		if f.FailedUnits != nil {
			c.Detail = fmt.Sprintf("%d failed units", *f.FailedUnits)
		}
	case "starting", "stopping", "initializing", "reloading":
		c.Status = sshCheckWarning
		c.Detail = "transient state"
	case "maintenance":
		c.Status = sshCheckCritical
		c.Detail = "a failed unit needs systemctl reset-failed"
	case "offline":
		c.Status = sshCheckCritical
		c.Detail = "the manager reports offline"
	case "unresponsive":
		c.Status = sshCheckCritical
		c.Value = ""
		c.Detail = fmt.Sprintf("PID 1 did not answer systemctl is-system-running within %s", sshCheckSystemdTimeout)
	case "":
		c.Detail = "systemctl or timeout is not available on the target"
	default:
		c.Detail = "unrecognized state"
	}
	return c
}

func loadSSHCheck(f sshCheckFacts) sshCheck {
	c := sshCheck{Name: "load", Status: sshCheckUnknown}
	if f.Load1 == nil || f.CPUs == nil || *f.CPUs <= 0 {
		return c
	}
	perCPU := *f.Load1 / float64(*f.CPUs)
	c.Value = fmt.Sprintf("%.2f", *f.Load1)
	c.Detail = fmt.Sprintf("%.2f per CPU, %d CPUs", perCPU, *f.CPUs)
	c.Status = sshCheckOK
	if perCPU > 1 {
		c.Status = sshCheckWarning
		c.Detail += "; load exceeds the CPU count"
	}
	return c
}

func memorySSHCheck(f sshCheckFacts) sshCheck {
	c := sshCheck{Name: "memory", Status: sshCheckUnknown}
	if f.MemAvailKB == nil || f.MemTotalKB == nil || *f.MemTotalKB <= 0 {
		return c
	}
	pct := float64(*f.MemAvailKB) * 100 / float64(*f.MemTotalKB)
	c.Value = fmt.Sprintf("%.0f%% available", pct)
	c.Detail = fmt.Sprintf("%s of %s", humanKB(*f.MemAvailKB), humanKB(*f.MemTotalKB))
	switch {
	case *f.MemAvailKB < sshCheckMemCriticalKB:
		c.Status = sshCheckCritical
		c.Detail += ", below the kubelet's 100 MiB eviction threshold"
	case pct < sshCheckMemWarnPct:
		c.Status = sshCheckWarning
	default:
		c.Status = sshCheckOK
	}
	return c
}

func diskSSHCheck(f sshCheckFacts) sshCheck {
	c := sshCheck{Name: "disk", Status: sshCheckUnknown}
	if f.DiskRootPct == nil {
		return c
	}
	c.Value = fmt.Sprintf("/ %d%% used", *f.DiskRootPct)
	c.Status = sshCheckOK
	switch {
	case *f.DiskRootPct >= sshCheckDiskCritPct:
		c.Status = sshCheckCritical
		c.Detail = "the root filesystem is nearly full"
	case *f.DiskRootPct >= sshCheckDiskWarnPct:
		c.Status = sshCheckWarning
		c.Detail = "at or above the kubelet's default image GC threshold (85%)"
	}
	return c
}

// verdictForChecks maps the worst check to a verdict for a node that was
// reached. Unknown checks do not change the verdict.
func verdictForChecks(checks []sshCheck) string {
	switch worstSSHCheckStatus(checks) {
	case sshCheckCritical:
		return sshVerdictCritical
	case sshCheckWarning:
		return sshVerdictDegraded
	default:
		return sshVerdictOK
	}
}

func worstSSHCheckStatus(checks []sshCheck) string {
	worst := sshCheckOK
	for _, c := range checks {
		switch c.Status {
		case sshCheckCritical:
			return sshCheckCritical
		case sshCheckWarning:
			worst = sshCheckWarning
		}
	}
	return worst
}

func sshExitStatusText(code int) string {
	if code < 0 {
		return "killed by a signal"
	}
	return strconv.Itoa(code)
}

// sshErrorLine picks the line of ssh's stderr that best explains a failure.
func sshErrorLine(stderr string) string {
	known := []string{"ssh: ", "Permission denied", "verification failed", "Connection closed", "timed out", "refused", "No route to host"}
	last := ""
	for _, line := range strings.Split(stderr, "\n") {
		line = cleanProbeValue(line, 200)
		if line == "" {
			continue
		}
		last = line
		for _, marker := range known {
			if strings.Contains(line, marker) {
				return line
			}
		}
	}
	if last != "" {
		return last
	}
	return fmt.Sprintf("ssh exited with status %d", sshCheckExitStatus)
}

func printSSHCheckReport(w io.Writer, r *sshCheckReport) {
	fmt.Fprintf(w, "%s: verdict=%s target=%s ssh=%s\n",
		r.Target, r.Verdict, r.TargetStatus, roundSSHDuration(time.Duration(r.DurationMS)*time.Millisecond))
	for _, c := range r.Checks {
		line := fmt.Sprintf("  %-8s %-9s", c.Name, c.Status)
		switch {
		case c.Value != "":
			line += c.Value
			if c.Detail != "" {
				line += " (" + c.Detail + ")"
			}
		case c.Detail != "":
			line = strings.TrimRight(line, " ") + " (" + c.Detail + ")"
		}
		fmt.Fprintln(w, line)
	}
	f := r.Facts
	fmt.Fprintf(w, "  facts: pid1=%s uptime=%s cpus=%s procs=%s/%s d_state=%s zombies=%s failed_units=%s\n",
		orUnknown(f.PID1State), uptimeOrUnknown(f.UptimeS), intOrUnknown(f.CPUs),
		intOrUnknown(f.ProcsRunning), intOrUnknown(f.ProcsTotal),
		intOrUnknown(f.DState), intOrUnknown(f.Zombies), intOrUnknown(f.FailedUnits))
}

// roundSSHDuration keeps durations readable: milliseconds below one second,
// then tenths, then whole seconds.
func roundSSHDuration(d time.Duration) time.Duration {
	switch {
	case d < time.Second:
		return d.Round(time.Millisecond)
	case d < 10*time.Second:
		return d.Round(100 * time.Millisecond)
	default:
		return d.Round(time.Second)
	}
}

func humanKB(kb int64) string {
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	value := float64(kb)
	unit := 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%.0f %s", value, units[unit])
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

func humanUptime(secs int64) string {
	switch {
	case secs >= 86400:
		return fmt.Sprintf("%dd%dh", secs/86400, secs%86400/3600)
	case secs >= 3600:
		return fmt.Sprintf("%dh%dm", secs/3600, secs%3600/60)
	default:
		return fmt.Sprintf("%dm", secs/60)
	}
}

func orUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func intOrUnknown(v *int64) string {
	if v == nil {
		return "unknown"
	}
	return strconv.FormatInt(*v, 10)
}

func uptimeOrUnknown(v *int64) string {
	if v == nil {
		return "unknown"
	}
	return humanUptime(*v)
}
