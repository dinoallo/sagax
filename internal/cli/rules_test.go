package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRulesPrintAndInstallUserScope(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", t.TempDir())

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"rules", "print"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules print exit %d: %s", code, stderr.String())
	}
	want := `prefix_rule(
    pattern = ["sagax", ["discover", "exec", "ls", "ssh", "status", "use"]],
    decision = "allow",
    justification = "Allow sagax commands outside the sandbox without prompting: discover, exec, ls, ssh, status, use",
)`
	if got := strings.TrimSpace(stdout.String()); got != want {
		t.Fatalf("rules print mismatch\n got: %s\nwant: %s", got, want)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"rules", "install", "--scope", "user"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules install exit %d: %s", code, stderr.String())
	}
	path := strings.TrimSpace(stdout.String())
	if path != filepath.Join(codexHome, "rules", "sagax.rules") {
		t.Fatalf("unexpected rules path %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, want := range []string{rulesBegin, rulesEnd, `pattern = ["sagax", ["discover", "exec", "ls", "ssh", "status", "use"]]`, `decision = "allow"`} {
		if !strings.Contains(content, want) {
			t.Fatalf("installed rules missing %q:\n%s", want, content)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("rules mode is %o, want 644", info.Mode().Perm())
	}
	if !strings.Contains(stderr.String(), "restart Codex") {
		t.Fatalf("install did not mention restart: %s", stderr.String())
	}

	// Re-running is idempotent and does not duplicate the block.
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"rules", "install", "--scope", "user"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules install exit %d: %s", code, stderr.String())
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != content {
		t.Fatalf("re-install changed the file\n got: %s\nwant: %s", again, content)
	}
	if got := strings.Count(string(again), rulesBegin); got != 1 {
		t.Fatalf("found %d marker blocks, want 1", got)
	}

	// A custom decision and subcommand list replaces the marked block.
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{
		"rules", "install", "--scope", "user", "--decision", "prompt", "--subcommands", "ls,use,ls",
	}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules install exit %d: %s", code, stderr.String())
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content = string(data)
	for _, want := range []string{`pattern = ["sagax", ["ls", "use"]]`, `decision = "prompt"`, "Prompt before running sagax commands"} {
		if !strings.Contains(content, want) {
			t.Fatalf("custom rules missing %q:\n%s", want, content)
		}
	}
}

func TestRulesInstallPreservesExistingRules(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(codexHome, "rules", "sagax.rules")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := "# my rules\nprefix_rule(pattern=[\"git\", \"status\"], decision=\"allow\")\n"
	if err := os.WriteFile(path, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"rules", "install"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules install exit %d: %s", code, stderr.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.HasPrefix(content, existing) {
		t.Fatalf("existing rules were not preserved:\n%s", content)
	}
	if !strings.Contains(content, rulesBegin) || !strings.Contains(content, `pattern = ["sagax",`) {
		t.Fatalf("sagax block missing:\n%s", content)
	}
}

func TestRulesInstallRejectsMalformedMarkers(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(codexHome, "rules", "sagax.rules")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{
		"missing end":   rulesBegin + "\nprefix_rule(pattern=[\"git\", \"status\"], decision=\"allow\")\n",
		"missing begin": "prefix_rule(pattern=[\"git\", \"status\"], decision=\"allow\")\n" + rulesEnd + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), []string{"rules", "install"}, &stdout, &stderr); code != ExitGeneral {
				t.Fatalf("rules install exit %d, want %d: %s", code, ExitGeneral, stderr.String())
			}
			if !strings.Contains(stderr.String(), "without") {
				t.Fatalf("expected malformed marker error, got %q", stderr.String())
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != content {
				t.Fatalf("malformed rules file was modified")
			}
		})
	}
}

func TestRulesInstallProjectScope(t *testing.T) {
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
	if code := Run(context.Background(), []string{"rules", "install", "--scope", "project"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules install exit %d: %s", code, stderr.String())
	}
	path := strings.TrimSpace(stdout.String())
	if path != filepath.Join(project, ".codex", "rules", "sagax.rules") {
		t.Fatalf("unexpected project rules path %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "trusted") {
		t.Fatalf("project install did not mention the trust requirement: %s", stderr.String())
	}
}

func TestRulesRejectsInvalidOptions(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", t.TempDir())

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"bad scope", []string{"rules", "install", "--scope", "team"}, "invalid rules scope"},
		{"bad decision", []string{"rules", "install", "--decision", "maybe"}, "invalid rules decision"},
		{"bad subcommand", []string{"rules", "install", "--subcommands", "ls,.bad"}, "invalid subcommand"},
		{"empty subcommands", []string{"rules", "install", "--subcommands", ","}, "at least one subcommand"},
		{"print with scope", []string{"rules", "print", "--scope", "user"}, "flag provided but not defined"},
		{"unexpected arg", []string{"rules", "install", "extra"}, "unexpected arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), tc.args, &stdout, &stderr); code != ExitGeneral {
				t.Fatalf("exit %d, want %d: %s", code, ExitGeneral, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("stderr %q does not contain %q", stderr.String(), tc.want)
			}
		})
	}
}

func TestRulesHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"rules", "--help"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("rules --help exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Usage: sagax rules") {
		t.Fatalf("unexpected help output: %s", stdout.String())
	}
}
