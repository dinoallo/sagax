package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// childIOOptions configures optional local file redirection for child
// processes invoked by `sagax exec` and `sagax ssh`. Using CLI flags avoids
// shell `<` and `>` redirection so Codex prefix rules continue to match.
type childIOOptions struct {
	StdinFile  string
	StdoutFile string
}

func addChildIOFlags(fs *flag.FlagSet, opts *childIOOptions) {
	fs.StringVar(&opts.StdinFile, "stdin-file", "", "read child process stdin from a local file")
	fs.StringVar(&opts.StdoutFile, "stdout-file", "", "write child process stdout to a local file")
}

func validateChildIOFlags(fs *flag.FlagSet, opts childIOOptions) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		if err != nil {
			return
		}
		switch f.Name {
		case "stdin-file":
			if strings.TrimSpace(opts.StdinFile) == "" {
				err = errors.New("--stdin-file requires a non-empty path")
			}
		case "stdout-file":
			if strings.TrimSpace(opts.StdoutFile) == "" {
				err = errors.New("--stdout-file requires a non-empty path")
			}
		}
	})
	return err
}

// openChildStdin opens the requested --stdin-file before contacting the broker
// so missing or invalid local paths fail immediately without leaving partial
// output files behind.
func openChildStdin(opts childIOOptions) (*os.File, error) {
	if opts.StdinFile == "" {
		return nil, nil
	}
	f, err := os.Open(opts.StdinFile)
	if err != nil {
		return nil, fmt.Errorf("open --stdin-file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat --stdin-file: %w", err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("--stdin-file %q is a directory", opts.StdinFile)
	}
	if opts.StdoutFile != "" {
		if outInfo, statErr := os.Stat(opts.StdoutFile); statErr == nil && os.SameFile(info, outInfo) {
			_ = f.Close()
			return nil, errors.New("--stdin-file and --stdout-file must not refer to the same file")
		}
	}
	return f, nil
}

// openChildStdout creates the requested --stdout-file right before running the
// child command. Opening it after broker checks ensures sagax error JSON stays
// on real stdout and failed pre-flight calls never truncate or create files.
func openChildStdout(opts childIOOptions, stdinFile *os.File) (*os.File, error) {
	if opts.StdoutFile == "" {
		return nil, nil
	}
	if stdinFile != nil {
		if inInfo, err := stdinFile.Stat(); err == nil {
			if outInfo, statErr := os.Stat(opts.StdoutFile); statErr == nil && os.SameFile(inInfo, outInfo) {
				return nil, errors.New("--stdin-file and --stdout-file must not refer to the same file")
			}
		}
	}
	f, err := os.Create(opts.StdoutFile)
	if err != nil {
		return nil, fmt.Errorf("create --stdout-file: %w", err)
	}
	return f, nil
}

// parseInterleavedArgs parses flags that may appear before, between, or after
// positional arguments. Callers should split any literal "--" separator first
// when trailing arguments must bypass flag parsing.
func parseInterleavedArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rem := fs.Args()
		if len(rem) == 0 {
			break
		}
		pos = append(pos, rem[0])
		rest = rem[1:]
	}
	return pos, nil
}

func childExitCode(err error, stderr io.Writer, cmdName string) int {
	if err == nil {
		return ExitSuccess
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ExitGeneral
	}
	fmt.Fprintf(stderr, "sagax: failed to run %q: %v\n", cmdName, err)
	return ExitGeneral
}
