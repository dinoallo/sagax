package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

func TestParseSSHCpArgs(t *testing.T) {
	valid := []struct {
		name string
		src  string
		dst  string
		want sshCpSpec
	}{
		{
			name: "upload absolute local",
			src:  "/tmp/app.tar",
			dst:  "a/node-1:/tmp/app.tar",
			want: sshCpSpec{Target: "a/node-1", RemotePath: "/tmp/app.tar", LocalPath: "/tmp/app.tar", Upload: true},
		},
		{
			name: "download to local file",
			src:  "a/node-1:/var/log/syslog",
			dst:  "/tmp/syslog",
			want: sshCpSpec{Target: "a/node-1", RemotePath: "/var/log/syslog", LocalPath: "/tmp/syslog", Upload: false},
		},
		{
			name: "upload relative local with colon",
			src:  "./2026-12-14T10:00.log",
			dst:  "a/node-1:/tmp/log",
			want: sshCpSpec{Target: "a/node-1", RemotePath: "/tmp/log", LocalPath: "./2026-12-14T10:00.log", Upload: true},
		},
		{
			name: "download to absolute path with colon",
			src:  "a/node-1:/tmp/log",
			dst:  "/tmp/a:b.log",
			want: sshCpSpec{Target: "a/node-1", RemotePath: "/tmp/log", LocalPath: "/tmp/a:b.log", Upload: false},
		},
		{
			name: "upload parent-relative path with colon",
			src:  "../a:b.txt",
			dst:  "a/node-1:.",
			want: sshCpSpec{Target: "a/node-1", RemotePath: ".", LocalPath: "../a:b.txt", Upload: true},
		},
		{
			name: "upload windows drive path",
			src:  `C:\temp\image.tar`,
			dst:  "a/node-1:/tmp/image.tar",
			want: sshCpSpec{Target: "a/node-1", RemotePath: "/tmp/image.tar", LocalPath: `C:\temp\image.tar`, Upload: true},
		},
		{
			name: "download to windows slash drive path",
			src:  "a/node-1:/tmp/out.txt",
			dst:  "D:/downloads/out.txt",
			want: sshCpSpec{Target: "a/node-1", RemotePath: "/tmp/out.txt", LocalPath: "D:/downloads/out.txt", Upload: false},
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSSHCpArgs(tc.src, tc.dst)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		src  string
		dst  string
		want string
	}{
		{name: "both local", src: "/tmp/a", dst: "/tmp/b", want: "remote target"},
		{name: "both remote", src: "a/node-1:/a", dst: "a/node-2:/b", want: "remote-to-remote"},
		{name: "empty target", src: ":/tmp/a", dst: "/tmp/b", want: "missing target"},
		{name: "empty remote path", src: "/tmp/a", dst: "a/node-1:", want: "missing remote path"},
		{name: "empty arg", src: "", dst: "a/node-1:/tmp/a", want: "must not be empty"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSSHCpArgs(tc.src, tc.dst)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestSSHCpAgainstBroker(t *testing.T) {
	b := startSSHBroker(t)
	b.heartbeat(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "ssh-cp-test")

	realSSH, _ := exec.LookPath("ssh")
	fakeBin := t.TempDir()
	// Print each argument on its own line so tests can inspect exact argv.
	scpScript := "#!/bin/sh\nfor arg in \"$@\"; do printf '%s\\n' \"$arg\"; done\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "scp"), []byte(scpScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	work := t.TempDir()
	localFile := filepath.Join(work, "payload.tar")
	if err := os.WriteFile(localFile, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	localDir := filepath.Join(work, "bundle")
	if err := os.Mkdir(localDir, 0o700); err != nil {
		t.Fatal(err)
	}

	identity := b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile)

	// Upload with flags after positional operands.
	var stdout, stderr bytes.Buffer
	args := append(append([]string{}, identity...),
		"ssh", "cp", localFile, "a/node-1:/tmp/payload.tar", "--user", "root",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh cp upload exit %d: %s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 5 || lines[0] != "-F" || lines[2] != "--" || lines[3] != localFile || lines[4] != sshCPHostAlias+":/tmp/payload.tar" {
		t.Fatalf("unexpected scp argv: %q", lines)
	}
	configPath := lines[1]
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(configData), "Host a/node-1 "+sshCPHostAlias) {
		t.Fatalf("SSH config missing scp host alias:\n%s", configData)
	}
	// Verify real OpenSSH resolves the alias to the target host, port, and user.
	if realSSH != "" {
		out, err := exec.Command(realSSH, "-G", "-F", configPath, sshCPHostAlias).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G failed: %v (%s)", err, out)
		}
		resolved := string(out)
		for _, want := range []string{"hostname 192.0.2.10", "port 22", "user root", "stricthostkeychecking true"} {
			if !strings.Contains(resolved, want) {
				t.Fatalf("ssh -G for %s missing %q:\n%s", sshCPHostAlias, want, resolved)
			}
		}
	}

	// Download with -r, -O, and --mux.
	stdout.Reset()
	stderr.Reset()
	dlTarget := filepath.Join(work, "downloaded")
	args = append(append([]string{}, identity...),
		"ssh", "cp", "--user", "root", "--mux", "-r", "-O", "a/node-1:/var/log/app", dlTarget,
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ssh cp download exit %d: %s", code, stderr.String())
	}
	lines = strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 7 || lines[0] != "-F" || lines[2] != "-r" || lines[3] != "-O" ||
		lines[4] != "--" || lines[5] != sshCPHostAlias+":/var/log/app" || lines[6] != dlTarget {
		t.Fatalf("unexpected scp download argv: %q", lines)
	}

	// Directory upload fails without -r and succeeds with -r.
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, identity...),
		"ssh", "cp", localDir, "a/node-1:/tmp/bundle",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitGeneral {
		t.Fatalf("directory upload without -r exit %d, want %d", code, ExitGeneral)
	}
	if !strings.Contains(stderr.String(), "pass -r") {
		t.Fatalf("expected -r hint, got: %s", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, identity...),
		"ssh", "cp", "-r", localDir, "a/node-1:/tmp/bundle",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("directory upload with -r exit %d: %s", code, stderr.String())
	}

	// Missing local source fails locally before invoking scp.
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, identity...),
		"ssh", "cp", filepath.Join(work, "missing.tar"), "a/node-1:/tmp/missing.tar",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitGeneral {
		t.Fatalf("missing local file exit %d, want %d", code, ExitGeneral)
	}

	// Leading-dash local file works after "--".
	dashFile := filepath.Join(work, "-dash.txt")
	if err := os.WriteFile(dashFile, []byte("dash"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, identity...),
		"ssh", "cp", "--user", "root", "--", "-dash.txt", "a/node-1:/tmp/dash.txt",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("leading-dash local upload exit %d: %s", code, stderr.String())
	}
	lines = strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 5 || lines[2] != "--" || lines[3] != "-dash.txt" || lines[4] != sshCPHostAlias+":/tmp/dash.txt" {
		t.Fatalf("unexpected leading-dash scp argv: %q", lines)
	}

	// Policy denial returns ExitSSHForbidden and does not run scp.
	stdout.Reset()
	stderr.Reset()
	denied := append(b.args(b.bundle.ClientCertFile, b.bundle.ClientKeyFile),
		"ssh", "cp", localFile, "a/node-1:/tmp/payload.tar",
	)
	if code := Run(context.Background(), denied, &stdout, &stderr); code != ExitSSHForbidden {
		t.Fatalf("policy denial exit %d, want %d: %s", code, ExitSSHForbidden, stderr.String())
	}
	if !strings.Contains(stdout.String(), api.ErrorSSHForbidden) {
		t.Fatalf("expected ssh_forbidden JSON, got %q", stdout.String())
	}
}

func TestSSHCpAllowStaleAgainstBroker(t *testing.T) {
	b := startSSHBrokerWith(t, time.Second, 30*time.Second)
	b.heartbeat(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "ssh-cp-stale-test")

	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "scp"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx := context.Background()
	identity := b.args(b.bundle.EnrolledCertFile, b.bundle.EnrolledKeyFile)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var stdout, stderr bytes.Buffer
		args := append(append([]string{}, identity...), "ssh", "ls", "--json")
		if code := Run(ctx, args, &stdout, &stderr); code == ExitSuccess {
			var targets []api.SSHTarget
			if json.Unmarshal(stdout.Bytes(), &targets) == nil && len(targets) == 1 && targets[0].Status == api.StatusStale {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("target never became stale: %s", stderr.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	localOut := filepath.Join(t.TempDir(), "log.txt")
	var stdout, stderr bytes.Buffer
	args := append(append([]string{}, identity...), "ssh", "cp", "a/node-1:/var/log/syslog", localOut)
	if code := Run(ctx, args, &stdout, &stderr); code != ExitClusterUnavailable {
		t.Fatalf("stale ssh cp without --allow-stale exit %d, want %d: %s", code, ExitClusterUnavailable, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, identity...), "ssh", "cp", "--allow-stale", "a/node-1:/var/log/syslog", localOut)
	if code := Run(ctx, args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("stale ssh cp with --allow-stale exit %d: %s", code, stderr.String())
	}
}
