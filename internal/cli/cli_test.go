package cli

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/broker"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/testutil"
	"github.com/dinoallo/sagax/skills"
)

func TestWriteSessionKubeconfigIsolation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	creds := &api.Credentials{
		ClusterName: "a",
		ClusterUID:  "uid-a",
		APIServer:   "https://192.0.2.10:6443",
		Kubeconfig:  "apiVersion: v1\nkind: Config\n",
	}
	t.Setenv("SAGAX_SESSION_ID", "session-one")
	p1, err := writeSessionKubeconfig("a", creds, 0, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAGAX_SESSION_ID", "session-two")
	p2, err := writeSessionKubeconfig("a", creds, 0, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if p1 == p2 {
		t.Fatalf("sessions must have independent paths, both %s", p1)
	}
	if filepath.Dir(p1) == filepath.Dir(p2) {
		t.Fatalf("sessions must have independent directories")
	}
	info, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("kubeconfig mode is %o, want 600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(p1))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("session dir mode is %o, want 700", dirInfo.Mode().Perm())
	}
	if strings.Contains(p1, ".kube") {
		t.Fatalf("session path must not touch ~/.kube: %s", p1)
	}
}

func TestSkillAndInstructionsCommands(t *testing.T) {
	project := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(project); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWD) }()

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"skill", "print"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("skill print exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Sagax Kubernetes and SSH Environment Skill") {
		t.Fatalf("skill print did not include skill content")
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"skill", "install", "--scope", "project"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("skill install exit %d: %s", code, stderr.String())
	}
	path := strings.TrimSpace(stdout.String())
	if path != filepath.Join(project, ".agents", "skills", "sagax", "SKILL.md") {
		t.Fatalf("unexpected skill path %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != skills.SkillMD {
		t.Fatalf("installed skill does not match embedded content")
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"instructions", "--scope", "project"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("instructions exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Never depend on global configuration") {
		t.Fatalf("instructions did not print the contract")
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"instructions", "--scope", "project", "--write"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("instructions write exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(project, "AGENTS.md")); err != nil {
		t.Fatalf("AGENTS.md not written: %v", err)
	}
}

func TestUseAgainstBroker(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := broker.New(broker.Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Second,
		OfflineAfter:  2 * time.Second,
		SweepInterval: 100 * time.Millisecond,
		Logger:        log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:  "https://" + ln.Addr().String(),
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Heartbeat(context.Background(), api.HeartbeatRequest{
		ClusterName: "a", ClusterUID: "uid-a", APIServer: "https://192.0.2.10:6443", Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}); err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("SAGAX_SESSION_ID", "cli-test")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--broker-url", "https://" + ln.Addr().String(),
		"--ca", bundle.CAFile,
		"--cert", bundle.ClientCertFile,
		"--key", bundle.ClientKeyFile,
		"use", "a", "--print-path", "--ttl", "0",
	}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("use exit %d: %s", code, stderr.String())
	}
	path := strings.TrimSpace(stdout.String())
	if path == "" {
		t.Fatalf("use printed no path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "kind: Config") {
		t.Fatalf("unexpected kubeconfig: %s", data)
	}

	// A second call with the same session and a valid TTL reuses the file.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	stdout.Reset()
	code = Run(context.Background(), []string{
		"--broker-url", "https://" + ln.Addr().String(),
		"--ca", bundle.CAFile,
		"--cert", bundle.ClientCertFile,
		"--key", bundle.ClientKeyFile,
		"use", "a", "--print-path",
	}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("use exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != path {
		t.Fatalf("expected cache path %s, got %s", path, stdout.String())
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("cached kubeconfig was rewritten")
	}
}

func TestExecUsesInjectedKubeconfig(t *testing.T) {
	// Build a fake kubeconfig and exercise exec without a broker by calling the
	// command through a real broker instance.
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := broker.New(broker.Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Second,
		OfflineAfter:  2 * time.Second,
		SweepInterval: 100 * time.Millisecond,
		Logger:        log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:  "https://" + ln.Addr().String(),
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Heartbeat(context.Background(), api.HeartbeatRequest{
		ClusterName: "a", ClusterUID: "uid-a", Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "exec-test")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--broker-url", "https://" + ln.Addr().String(),
		"--ca", bundle.CAFile,
		"--cert", bundle.ClientCertFile,
		"--key", bundle.ClientKeyFile,
		"exec", "a", "--", "/bin/sh", "-c", `printf '%s' "$KUBECONFIG"`,
	}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("exec exit %d: %s", code, stderr.String())
	}
	path := stdout.String()
	if path == "" || !strings.Contains(path, "/sagax-exec-test-a/kubeconfig") {
		t.Fatalf("child did not receive session KUBECONFIG: %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("kubeconfig not found: %v", err)
	}
}

func TestExitCodeMapping(t *testing.T) {
	if got := exitCodeFor(&brokerclient.APIError{StatusCode: 404}); got != ExitClusterNotFound {
		t.Fatalf("404 exit = %d", got)
	}
	if got := exitCodeFor(&brokerclient.APIError{StatusCode: 409}); got != ExitClusterUnavailable {
		t.Fatalf("409 exit = %d", got)
	}
	if got := exitCodeFor(io.EOF); got != ExitGeneral {
		t.Fatalf("network exit = %d", got)
	}
}

func TestSessionIDFallsBackToCodexSession(t *testing.T) {
	t.Setenv("SAGAX_SESSION_ID", "")
	t.Setenv("CODEX_SESSION_ID", "codex-thread-1")
	t.Setenv("CODEX_THREAD_ID", "codex-thread-ignored")
	sid, err := sessionID(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if sid != "codex-thread-1" {
		t.Fatalf("session id %q, want codex-thread-1", sid)
	}

	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "codex-thread-2")
	sid, err = sessionID(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if sid != "codex-thread-2" {
		t.Fatalf("session id %q, want codex-thread-2", sid)
	}

	t.Setenv("SAGAX_SESSION_ID", "explicit")
	t.Setenv("CODEX_SESSION_ID", "codex-thread-3")
	sid, err = sessionID(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if sid != "explicit" {
		t.Fatalf("session id %q, want explicit", sid)
	}
}

func TestExecStdinAndStdoutFiles(t *testing.T) {
	dir := t.TempDir()
	bundle, err := testutil.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := broker.New(broker.Config{
		CAFile:        bundle.CAFile,
		CertFile:      bundle.BrokerCertFile,
		KeyFile:       bundle.BrokerKeyFile,
		StaleAfter:    time.Second,
		OfflineAfter:  2 * time.Second,
		SweepInterval: 100 * time.Millisecond,
		Logger:        log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:  "https://" + ln.Addr().String(),
		CAFile:   bundle.CAFile,
		CertFile: bundle.ClientCertFile,
		KeyFile:  bundle.ClientKeyFile,
		Timeout:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Heartbeat(context.Background(), api.HeartbeatRequest{
		ClusterName: "a", ClusterUID: "uid-a", Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SAGAX_SESSION_ID", "exec-io-test")
	base := []string{
		"--broker-url", "https://" + ln.Addr().String(),
		"--ca", bundle.CAFile,
		"--cert", bundle.ClientCertFile,
		"--key", bundle.ClientKeyFile,
	}

	work := t.TempDir()
	inPath := filepath.Join(work, "in.txt")
	if err := os.WriteFile(inPath, []byte("hello from stdin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Flags after <cluster>.
	outAfter := filepath.Join(work, "out-after.txt")
	var stdout, stderr bytes.Buffer
	args := append(append([]string{}, base...),
		"exec", "a", "--stdin-file", inPath, "--stdout-file", outAfter,
		"--", "/bin/sh", "-c", "cat",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("exec after-cluster flags exit %d: %s", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("real stdout should be empty when --stdout-file is set, got %q", stdout.String())
	}
	got, err := os.ReadFile(outAfter)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello from stdin\n" {
		t.Fatalf("stdout file = %q, want %q", string(got), "hello from stdin\n")
	}

	// Flags before <cluster>, plus non-zero exit code pass-through.
	outBefore := filepath.Join(work, "out-before.txt")
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, base...),
		"exec", "--stdin-file", inPath, "--stdout-file", outBefore, "a",
		"--", "/bin/sh", "-c", "cat; exit 7",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != 7 {
		t.Fatalf("exec before-cluster flags exit %d, want 7: %s", code, stderr.String())
	}
	got, err = os.ReadFile(outBefore)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello from stdin\n" {
		t.Fatalf("stdout file = %q, want %q", string(got), "hello from stdin\n")
	}

	// Broker failure keeps JSON error on real stdout and must not create --stdout-file.
	outMissing := filepath.Join(work, "should-not-exist.txt")
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, base...),
		"exec", "missing", "--stdout-file", outMissing, "--", "/bin/sh", "-c", "echo hi",
	)
	if code := Run(context.Background(), args, &stdout, &stderr); code != ExitClusterNotFound {
		t.Fatalf("missing cluster exit %d, want %d: %s", code, ExitClusterNotFound, stderr.String())
	}
	if !strings.Contains(stdout.String(), "cluster_not_found") {
		t.Fatalf("expected error JSON on real stdout, got %q", stdout.String())
	}
	if _, err := os.Stat(outMissing); !os.IsNotExist(err) {
		t.Fatalf("--stdout-file should not be created on broker error, stat err=%v", err)
	}

	// Invalid local paths fail cleanly.
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing stdin",
			args: []string{"exec", "a", "--stdin-file", filepath.Join(work, "nope"), "--", "true"},
			want: "open --stdin-file",
		},
		{
			name: "directory stdin",
			args: []string{"exec", "a", "--stdin-file", work, "--", "true"},
			want: "is a directory",
		},
		{
			name: "same stdin and stdout",
			args: []string{"exec", "a", "--stdin-file", inPath, "--stdout-file", inPath, "--", "true"},
			want: "same file",
		},
		{
			name: "empty stdin flag",
			args: []string{"exec", "a", "--stdin-file=", "--", "true"},
			want: "non-empty path",
		},
		{
			name: "empty stdout flag",
			args: []string{"exec", "a", "--stdout-file=", "--", "true"},
			want: "non-empty path",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			full := append(append([]string{}, base...), tc.args...)
			if code := Run(context.Background(), full, &out, &errBuf); code != ExitGeneral {
				t.Fatalf("exit %d, want %d (stderr=%s)", code, ExitGeneral, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.want) {
				t.Fatalf("stderr %q does not contain %q", errBuf.String(), tc.want)
			}
		})
	}
}
