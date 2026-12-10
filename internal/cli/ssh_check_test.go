package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	brokerclient "github.com/dinoallo/sagax/internal/client"
)

func requireBin(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed", name)
	}
	return path
}

func writeFakeSSH(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runProbeWith(t *testing.T, shell []string, script string) (map[string]string, bool, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell[0], append(shell[1:], "-s")...)
	cmd.Stdin = strings.NewReader(script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	started := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("probe under %s: %v\n%s", strings.Join(shell, " "), err, out.String())
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("probe under %s took %s", strings.Join(shell, " "), elapsed)
	}
	raw, startedProbe, completed := parseSSHProbeOutput(out.String())
	if !startedProbe || !completed {
		t.Fatalf("probe under %s did not complete:\n%s", strings.Join(shell, " "), out.String())
	}
	return raw, startedProbe, completed
}

// The probe is real shell that runs on the node, so run it under every shell
// available here and make sure it completes and reports the core facts.
func TestSSHCheckScriptRunsUnderPOSIXShells(t *testing.T) {
	script := sshCheckScript(time.Second, time.Second)
	shells := []struct {
		name string
		args []string
	}{
		{"sh", []string{"sh"}},
		{"dash", []string{"dash"}},
		{"bash", []string{"bash", "--posix"}},
		{"busybox", []string{"busybox", "sh"}},
	}
	for _, shell := range shells {
		t.Run(shell.name, func(t *testing.T) {
			requireBin(t, shell.args[0])
			requireBin(t, "timeout")
			raw, _, _ := runProbeWith(t, shell.args, script)
			facts := newSSHCheckFacts(raw)
			if facts.Load1 == nil || facts.CPUs == nil || *facts.CPUs <= 0 {
				t.Fatalf("load or cpu count missing: %v", raw)
			}
			if facts.MemTotalKB == nil || facts.MemAvailKB == nil || facts.ProcsTotal == nil || facts.UptimeS == nil {
				t.Fatalf("memory, process, or uptime facts missing: %v", raw)
			}
			if facts.DState == nil || facts.Zombies == nil {
				t.Fatalf("process state counts missing: %v", raw)
			}
		})
	}
}

// A PID 1 that never answers systemctl must not hang the probe and must be
// reported as unresponsive.
func TestSSHCheckScriptDetectsUnresponsivePID1(t *testing.T) {
	requireBin(t, "sh")
	requireBin(t, "timeout")
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "systemctl"), []byte("#!/bin/sh\nexec sleep 1000\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	raw, _, _ := runProbeWith(t, []string{"sh"}, sshCheckScript(time.Second, time.Second))
	if got := systemdCheckState(raw); got != "unresponsive" {
		t.Fatalf("systemd state %q (rc=%q), want unresponsive", got, raw["systemd_rc"])
	}
	if rc := raw["systemd_rc"]; rc != "124" && rc != "137" {
		t.Fatalf("systemctl exit status %q, want a timeout status", rc)
	}
	if _, queried := raw["failed_units"]; queried {
		t.Fatal("failed units must not be queried when PID 1 is unresponsive")
	}
}

func TestSSHCheckScriptReportsDegradedSystemd(t *testing.T) {
	requireBin(t, "sh")
	requireBin(t, "timeout")
	fakeBin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--failed\" ]; then printf '%s\\n' a.service b.service c.service; exit 0; fi\n" +
		"echo degraded\nexit 1\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	raw, _, _ := runProbeWith(t, []string{"sh"}, sshCheckScript(time.Second, time.Second))
	facts := newSSHCheckFacts(raw)
	if facts.Systemd != "degraded" || facts.FailedUnits == nil || *facts.FailedUnits != 3 {
		t.Fatalf("unexpected facts: %+v (raw %v)", facts, raw)
	}
	if check := systemdSSHCheck(facts); check.Status != sshCheckWarning || check.Detail != "3 failed units" {
		t.Fatalf("unexpected systemd check: %+v", check)
	}
}

func TestParseSSHProbeOutput(t *testing.T) {
	out := "Welcome to node-1\n" + sshCheckBegin + "\n" +
		"systemd=running\r\nnot_a_fact=1\npid1_state=S\n evil=../../x\n" +
		"load1=\t0.5\x00\n" + sshCheckEnd + "\nlogout\n"
	raw, started, completed := parseSSHProbeOutput(out)
	if !started || !completed {
		t.Fatalf("started=%v completed=%v", started, completed)
	}
	if raw["systemd"] != "running" || raw["pid1_state"] != "S" {
		t.Fatalf("facts lost: %v", raw)
	}
	if _, ok := raw["not_a_fact"]; ok {
		t.Fatalf("unknown key was accepted: %v", raw)
	}
	if _, ok := raw["evil"]; ok {
		t.Fatalf("key with leading space was accepted: %v", raw)
	}
	if raw["load1"] != "0.5" {
		t.Fatalf("control characters were not stripped: %q", raw["load1"])
	}

	if _, s, c := parseSSHProbeOutput(sshCheckBegin + "\nload1=1\n"); s != true || c != false {
		t.Fatalf("an unfinished probe must not be complete: started=%v completed=%v", s, c)
	}
	if raw, s, c := parseSSHProbeOutput("banner only\n"); raw == nil || s || c {
		t.Fatalf("output without markers: %v %v %v", raw, s, c)
	}
}

func TestEvaluateSSHCheck(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	f64 := func(v float64) *float64 { return &v }
	healthy := sshCheckFacts{
		PID1State: "S", Systemd: "running", UptimeS: i64(100000), CPUs: i64(8), Load1: f64(0.5),
		ProcsRunning: i64(2), ProcsTotal: i64(412), MemTotalKB: i64(16000000), MemAvailKB: i64(9000000),
		DiskRootPct: i64(23), DState: i64(0), Zombies: i64(0), FailedUnits: i64(0), ProbeS: i64(1),
	}
	with := func(mutate func(*sshCheckFacts)) sshCheckFacts {
		f := healthy
		mutate(&f)
		return f
	}
	cases := []struct {
		name    string
		facts   sshCheckFacts
		verdict string
		want    map[string]string
	}{
		{name: "healthy", facts: healthy, verdict: sshVerdictOK,
			want: map[string]string{"systemd": sshCheckOK, "load": sshCheckOK, "memory": sshCheckOK, "disk": sshCheckOK}},
		{name: "degraded systemd is a warning", facts: with(func(f *sshCheckFacts) { f.Systemd = "degraded"; f.FailedUnits = i64(2) }),
			verdict: sshVerdictDegraded, want: map[string]string{"systemd": sshCheckWarning}},
		{name: "starting is a warning", facts: with(func(f *sshCheckFacts) { f.Systemd = "starting" }),
			verdict: sshVerdictDegraded, want: map[string]string{"systemd": sshCheckWarning}},
		{name: "unresponsive PID 1", facts: with(func(f *sshCheckFacts) { f.Systemd = "unresponsive" }),
			verdict: sshVerdictCritical, want: map[string]string{"systemd": sshCheckCritical}},
		{name: "maintenance", facts: with(func(f *sshCheckFacts) { f.Systemd = "maintenance" }),
			verdict: sshVerdictCritical, want: map[string]string{"systemd": sshCheckCritical}},
		{name: "offline", facts: with(func(f *sshCheckFacts) { f.Systemd = "offline" }),
			verdict: sshVerdictCritical, want: map[string]string{"systemd": sshCheckCritical}},
		{name: "no systemd", facts: with(func(f *sshCheckFacts) { f.Systemd = "" }),
			verdict: sshVerdictOK, want: map[string]string{"systemd": sshCheckUnknown}},
		{name: "unrecognized state", facts: with(func(f *sshCheckFacts) { f.Systemd = "weird" }),
			verdict: sshVerdictOK, want: map[string]string{"systemd": sshCheckUnknown}},
		{name: "load above cpu count", facts: with(func(f *sshCheckFacts) { f.Load1 = f64(9) }),
			verdict: sshVerdictDegraded, want: map[string]string{"load": sshCheckWarning}},
		{name: "memory nearly exhausted", facts: with(func(f *sshCheckFacts) { f.MemAvailKB = i64(50000) }),
			verdict: sshVerdictCritical, want: map[string]string{"memory": sshCheckCritical}},
		{name: "memory low", facts: with(func(f *sshCheckFacts) { f.MemAvailKB = i64(640000) }),
			verdict: sshVerdictDegraded, want: map[string]string{"memory": sshCheckWarning}},
		{name: "disk nearly full", facts: with(func(f *sshCheckFacts) { f.DiskRootPct = i64(95) }),
			verdict: sshVerdictCritical, want: map[string]string{"disk": sshCheckCritical}},
		{name: "disk above gc threshold", facts: with(func(f *sshCheckFacts) { f.DiskRootPct = i64(86) }),
			verdict: sshVerdictDegraded, want: map[string]string{"disk": sshCheckWarning}},
		{name: "no facts", facts: sshCheckFacts{}, verdict: sshVerdictOK,
			want: map[string]string{"systemd": sshCheckUnknown, "load": sshCheckUnknown, "memory": sshCheckUnknown, "disk": sshCheckUnknown}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checks := append([]sshCheck{{Name: "ssh", Status: sshCheckOK}}, evaluateSSHCheck(tc.facts)...)
			if got := verdictForChecks(checks); got != tc.verdict {
				t.Fatalf("verdict %q, want %q: %+v", got, tc.verdict, checks)
			}
			for _, c := range checks {
				want, ok := tc.want[c.Name]
				if !ok {
					continue
				}
				if c.Status != want {
					t.Fatalf("%s status %q, want %q: %+v", c.Name, c.Status, want, c)
				}
			}
		})
	}
}

func TestAssessSSHProbe(t *testing.T) {
	complete := sshCheckBegin + "\nsystemd=running\nload1=0.5\ncpus=8\n" + sshCheckEnd + "\n"
	cases := []struct {
		name      string
		res       sshProbeResult
		verdict   string
		reachable bool
		wantError string
	}{
		{name: "complete", res: sshProbeResult{Stdout: complete, ExitCode: 0}, verdict: sshVerdictOK, reachable: true},
		{name: "ssh connection error", res: sshProbeResult{Stderr: "ssh: connect to host 192.0.2.10 port 22: Connection timed out\n", ExitCode: sshCheckExitStatus},
			verdict: sshVerdictUnreachable, wantError: "Connection timed out"},
		{name: "host key mismatch", res: sshProbeResult{Stderr: "@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!   @\nHost key verification failed.\n", ExitCode: sshCheckExitStatus},
			verdict: sshVerdictUnreachable, wantError: "Host key verification failed"},
		{name: "deadline before a session", res: sshProbeResult{ExitCode: -1, TimedOut: true},
			verdict: sshVerdictUnreachable, wantError: "no response within 2s"},
		{name: "deadline during the probe", res: sshProbeResult{Stdout: sshCheckBegin + "\nload1=1\n", ExitCode: -1, TimedOut: true},
			verdict: sshVerdictCritical, reachable: true, wantError: "did not finish within 2s"},
		{name: "probe cut off", res: sshProbeResult{Stdout: sshCheckBegin + "\n", ExitCode: 137},
			verdict: sshVerdictCritical, reachable: true, wantError: "stopped early"},
		{name: "no probe output", res: sshProbeResult{Stdout: "welcome\n", ExitCode: 0},
			verdict: sshVerdictError, wantError: "did not run the check probe"},
		{name: "ssh could not run", res: sshProbeResult{ExitCode: -1, Err: errors.New("execution error")},
			verdict: sshVerdictError, wantError: "execution error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := sshCheckReport{Verdict: sshVerdictOK, Checks: []sshCheck{}}
			assessSSHProbe(&report, tc.res, 2*time.Second)
			if report.Verdict != tc.verdict || report.Reachable != tc.reachable {
				t.Fatalf("verdict=%q reachable=%v, want %q/%v: %+v", report.Verdict, report.Reachable, tc.verdict, tc.reachable, report)
			}
			if !strings.Contains(report.Error, tc.wantError) {
				t.Fatalf("error %q does not contain %q", report.Error, tc.wantError)
			}
			if len(report.Checks) == 0 || report.Checks[0].Name != "ssh" {
				t.Fatalf("the ssh check is missing: %+v", report.Checks)
			}
			if tc.verdict == sshVerdictUnreachable && report.Checks[0].Status != sshCheckCritical {
				t.Fatalf("an unreachable node must fail the ssh check: %+v", report.Checks[0])
			}
		})
	}
}

func TestSSHCheckLoginLatency(t *testing.T) {
	complete := sshCheckBegin + "\nsystemd=running\nprobe_s=2\n" + sshCheckEnd + "\n"
	report := sshCheckReport{Checks: []sshCheck{}}
	assessSSHProbe(&report, sshProbeResult{Stdout: complete, ExitCode: 0, Duration: 35 * time.Second}, time.Minute)
	if len(report.Checks) == 0 || report.Checks[0].Detail == "" {
		t.Fatalf("a 33s login must be flagged as slow: %+v", report.Checks)
	}
	if !strings.Contains(report.Checks[0].Value, "33s") {
		t.Fatalf("login time must exclude the probe time: %q", report.Checks[0].Value)
	}
}

func TestSSHCheckFlagValidation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"ssh", "a/node-1", "--check", "--", "echo"}, "--check cannot be combined with a command"},
		{[]string{"ssh", "a/node-1", "--check", "--mux"}, "--check cannot be combined with --mux"},
		{[]string{"ssh", "a/node-1", "--json"}, "--json requires --check"},
		{[]string{"ssh", "a/node-1", "--check-timeout", "5s"}, "--check-timeout requires --check"},
		{[]string{"ssh", "a/node-1", "--check", "--check-timeout", "0s"}, "--check-timeout must be positive"},
	}
	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), tc.args, &stdout, &stderr); code != ExitGeneral {
			t.Fatalf("%v exit %d, want %d: %s", tc.args, code, ExitGeneral, stderr.String())
		}
		if !strings.Contains(stderr.String(), tc.want) {
			t.Fatalf("%v: stderr %q does not contain %q", tc.args, stderr.String(), tc.want)
		}
	}
}

func TestPrintSSHCheckReport(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	report := sshCheckReport{
		Target: "a/node-1", TargetStatus: "healthy", Verdict: sshVerdictCritical, Reachable: true, DurationMS: 31240,
		Checks: []sshCheck{
			{Name: "ssh", Status: sshCheckOK, Value: "connected in 31s"},
			{Name: "systemd", Status: sshCheckCritical, Detail: "PID 1 did not answer systemctl is-system-running within 10s"},
			{Name: "disk", Status: sshCheckUnknown},
		},
		Facts: sshCheckFacts{PID1State: "S", UptimeS: i64(90061), CPUs: i64(8), DState: i64(0)},
	}
	var out bytes.Buffer
	printSSHCheckReport(&out, &report)
	text := out.String()
	for _, want := range []string{"a/node-1: verdict=critical target=healthy ssh=31s", "ssh      ok", "systemd  critical", "PID 1 did not answer", "disk     unknown", "pid1=S uptime=1d1h cpus=8 procs=unknown/unknown d_state=0 zombies=unknown failed_units=unknown"} {
		if !strings.Contains(text, want) {
			t.Fatalf("report missing %q:\n%s", want, text)
		}
	}
}

func TestAllowStaleHint(t *testing.T) {
	var out bytes.Buffer
	printAllowStaleHint(&out, &brokerclient.APIError{
		StatusCode: 400, Code: api.ErrorInvalidRequest, Message: `invalid JSON: json: unknown field "allow_stale"`,
	})
	if !strings.Contains(out.String(), "does not support --allow-stale") {
		t.Fatalf("missing hint for an old broker: %q", out.String())
	}
	out.Reset()
	printAllowStaleHint(&out, &brokerclient.APIError{StatusCode: 409, Code: api.ErrorSSHTargetUnavailable, Message: "stale"})
	if out.String() != "" {
		t.Fatalf("unrelated errors must not print the hint: %q", out.String())
	}
}

func TestSSHCheckReportJSONShape(t *testing.T) {
	raw := map[string]string{"systemd": "unresponsive", "systemd_rc": "137", "load1": "0.5", "cpus": "8", "probe_s": "1"}
	data, err := json.Marshal(sshCheckReport{
		Target: "a/node-1", Host: "192.0.2.10", Port: 22, User: "root", TargetStatus: "stale", AllowStale: true,
		Verdict: sshVerdictCritical, Reachable: true, Checks: evaluateSSHCheck(newSSHCheckFacts(raw)), Facts: newSSHCheckFacts(raw),
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"target", "host", "port", "user", "target_status", "allow_stale", "verdict", "reachable", "duration_ms", "checked_at", "checks", "facts"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("JSON is missing %q: %s", key, data)
		}
	}
	facts := decoded["facts"].(map[string]any)
	if facts["systemd"] != "unresponsive" || facts["systemd_rc"] != nil {
		t.Fatalf("systemd_rc is an internal detail and must stay out of the JSON: %v", facts)
	}
}
