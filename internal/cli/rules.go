package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	rulesBegin           = "# sagax:begin"
	rulesEnd             = "# sagax:end"
	rulesFileName        = "sagax.rules"
	defaultRulesScope    = "user"
	defaultRulesDecision = "allow"
)

// defaultRuleSubcommands are the network-facing sagax subcommands covered by
// the generated rule. `ssh` is included so node access needs no per-call
// approval once the user has installed the rule. `login` is deliberately
// excluded: it is an interactive enrollment step and should keep its normal
// approval prompt.
var defaultRuleSubcommands = []string{"ls", "discover", "status", "use", "exec", "ssh"}

var ruleSubcommandRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// rulesOptions is the shared configuration for rules print and install.
type rulesOptions struct {
	Scope       string
	Decision    string
	Subcommands []string
}

// runRules prints or installs the bundled Codex prefix_rule.
func runRules(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printRulesUsage(stderr)
		return ExitGeneral
	}
	switch args[0] {
	case "print":
		opts, err := parseRulesFlags("rules print", args[1:], stderr, false)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitSuccess
			}
			printLocalError(stderr, err)
			return ExitGeneral
		}
		content, err := renderRules(opts)
		if err != nil {
			printLocalError(stderr, err)
			return ExitGeneral
		}
		_, _ = io.WriteString(stdout, content)
		return ExitSuccess
	case "install":
		opts, err := parseRulesFlags("rules install", args[1:], stderr, true)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitSuccess
			}
			printLocalError(stderr, err)
			return ExitGeneral
		}
		content, err := renderRules(opts)
		if err != nil {
			printLocalError(stderr, err)
			return ExitGeneral
		}
		path, err := installRules(opts.Scope, content)
		if err != nil {
			printLocalError(stderr, err)
			return ExitGeneral
		}
		fmt.Fprintln(stdout, path)
		printRulesNotes(stderr, path, opts)
		return ExitSuccess
	case "help", "--help", "-h":
		printRulesUsage(stdout)
		return ExitSuccess
	default:
		fmt.Fprintf(stderr, "sagax: unknown rules command %q\n", args[0])
		printRulesUsage(stderr)
		return ExitGeneral
	}
}

// parseRulesFlags parses the shared decision and subcommand flags. Scope is
// only accepted for install; `rules print` does not write anything.
func parseRulesFlags(name string, args []string, stderr io.Writer, withScope bool) (*rulesOptions, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var scope *string
	if withScope {
		scope = fs.String("scope", defaultRulesScope, "install target: user or project")
	}
	decision := fs.String("decision", defaultRulesDecision, "allow or prompt")
	subcommands := fs.String("subcommands", strings.Join(defaultRuleSubcommands, ","), "comma-separated sagax subcommands")
	fs.Usage = func() { printRulesUsage(stderr) }
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	opts := &rulesOptions{
		Decision:    strings.ToLower(strings.TrimSpace(*decision)),
		Subcommands: parseRuleSubcommands(*subcommands),
	}
	if scope != nil {
		opts.Scope = strings.ToLower(strings.TrimSpace(*scope))
	}
	if err := validateRulesOptions(opts, withScope); err != nil {
		return nil, err
	}
	return opts, nil
}

func parseRuleSubcommands(value string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func validateRulesOptions(opts *rulesOptions, withScope bool) error {
	if withScope {
		switch opts.Scope {
		case "user", "project":
		default:
			return fmt.Errorf("invalid rules scope %q; expected user or project", opts.Scope)
		}
	}
	switch opts.Decision {
	case "allow", "prompt":
	default:
		return fmt.Errorf("invalid rules decision %q; expected allow or prompt", opts.Decision)
	}
	if len(opts.Subcommands) == 0 {
		return fmt.Errorf("at least one subcommand is required")
	}
	for _, subcommand := range opts.Subcommands {
		if !ruleSubcommandRE.MatchString(subcommand) {
			return fmt.Errorf("invalid subcommand %q; expected lowercase letters, digits, '-', or '_'", subcommand)
		}
	}
	return nil
}

// renderRules returns a Starlark prefix_rule. The subcommand list is sorted so
// repeated installs produce byte-identical output.
func renderRules(opts *rulesOptions) (string, error) {
	if err := validateRulesOptions(opts, opts.Scope != ""); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("prefix_rule(\n")
	fmt.Fprintf(&b, "    pattern = [\"sagax\", [%s]],\n", quoteStringList(opts.Subcommands))
	fmt.Fprintf(&b, "    decision = %q,\n", opts.Decision)
	fmt.Fprintf(&b, "    justification = %q,\n", rulesJustification(opts.Decision, opts.Subcommands))
	b.WriteString(")\n")
	return b.String(), nil
}

func quoteStringList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, fmt.Sprintf("%q", value))
	}
	return strings.Join(quoted, ", ")
}

func rulesJustification(decision string, subcommands []string) string {
	list := strings.Join(subcommands, ", ")
	if decision == "prompt" {
		return "Prompt before running sagax commands outside the sandbox: " + list
	}
	return "Allow sagax commands outside the sandbox without prompting: " + list
}

// installRules writes the rule into the requested Codex rules layer. Existing
// content outside the sagax marker block is preserved.
func installRules(scope, content string) (string, error) {
	path, err := rulesFilePath(scope)
	if err != nil {
		return "", err
	}
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	block := rulesBegin + "\n" +
		"# Installed by `sagax rules install`; re-run it to update this block.\n" +
		strings.TrimRight(content, "\n") + "\n" +
		rulesEnd + "\n"
	merged, err := mergeRulesBlock(string(existing), block)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create rules directory: %w", err)
	}
	if err := writeFileAtomic(path, []byte(merged), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// mergeRulesBlock replaces the marked sagax block in place. A file with only
// one marker is malformed and is left untouched.
func mergeRulesBlock(existing, block string) (string, error) {
	begin := strings.Index(existing, rulesBegin)
	end := strings.Index(existing, rulesEnd)
	switch {
	case begin >= 0 && end >= begin:
		end += len(rulesEnd)
		// The replacement block already ends with a newline. Drop the line
		// ending that followed the old end marker so re-installing is
		// byte-identical instead of appending a blank line every time.
		suffix := strings.TrimPrefix(existing[end:], "\n")
		return existing[:begin] + block + suffix, nil
	case begin >= 0 && end < 0:
		return "", fmt.Errorf("rules file has %q without %q", rulesBegin, rulesEnd)
	case begin < 0 && end >= 0:
		return "", fmt.Errorf("rules file has %q without %q", rulesEnd, rulesBegin)
	case begin >= 0 && end >= 0 && end < begin:
		return "", fmt.Errorf("rules file has %q before %q", rulesEnd, rulesBegin)
	default:
		if existing != "" && !strings.HasSuffix(existing, "\n") {
			existing += "\n"
		}
		return existing + block, nil
	}
}

func rulesFilePath(scope string) (string, error) {
	switch scope {
	case "user":
		if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
			expanded, err := expandHome(codexHome)
			if err != nil {
				return "", err
			}
			return filepath.Join(expanded, "rules", rulesFileName), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, ".codex", "rules", rulesFileName), nil
	case "project":
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
		return filepath.Join(cwd, ".codex", "rules", rulesFileName), nil
	default:
		return "", fmt.Errorf("invalid rules scope %q; expected user or project", scope)
	}
}

func printRulesNotes(w io.Writer, path string, opts *rulesOptions) {
	fmt.Fprintf(w, "sagax: wrote Codex rules to %s\n", path)
	fmt.Fprintf(w, "sagax: scope=%s decision=%s subcommands=%s\n", opts.Scope, opts.Decision, strings.Join(opts.Subcommands, ","))
	if opts.Scope == "project" {
		fmt.Fprintln(w, "sagax: project rules load only when the project .codex layer is trusted")
	}
	fmt.Fprintln(w, "sagax: restart Codex to load the rule")
	if opts.Decision == "allow" {
		fmt.Fprintln(w, "sagax: allow means matching commands run outside the sandbox without prompting")
	}
}

func printRulesUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: sagax rules print [--decision allow|prompt] [--subcommands ls,use,exec]
       sagax rules install [--scope user|project] [--decision allow|prompt] [--subcommands ls,use,exec]

Commands:
  print    Print the Codex prefix_rule that install would write
  install  Write the rule to $CODEX_HOME/rules/sagax.rules (user) or
           ./.codex/rules/sagax.rules (project)

The rule covers only the listed sagax subcommands. "allow" runs them outside
the sandbox without prompting; "prompt" keeps a per-call confirmation.
Restart Codex after installing. Project rules load only when the project
.codex layer is trusted.
`)
}
