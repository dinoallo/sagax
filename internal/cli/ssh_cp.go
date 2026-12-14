package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// sshCPHostAlias is a slash-free Host alias written alongside the target name
// in the generated OpenSSH config. OpenSSH's scp treats any operand containing
// '/' before ':' (such as "a/node-1:/tmp/file") as a local path, so `sagax ssh
// cp` addresses this alias while keeping the session config, host key pin,
// certificate, and mux socket identical.
const sshCPHostAlias = "sagax-target"

type sshCpSpec struct {
	Target     string
	RemotePath string
	LocalPath  string
	Upload     bool
}

func runSSHCp(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("ssh cp", opts, stderr)
	user := fs.String("user", defaultSSHUser, "SSH login user")
	force := fs.Bool("force", false, "request a new certificate even if the cached one is still valid")
	allowStale := fs.Bool("allow-stale", false, "use the target even if its heartbeat is stale or offline (node recovery)")
	mux, muxPersist := addSSHMuxFlags(fs)
	var recursive bool
	fs.BoolVar(&recursive, "r", false, "copy directories recursively")
	fs.BoolVar(&recursive, "recursive", false, "copy directories recursively")
	legacy := fs.Bool("O", false, "use the legacy SCP protocol instead of SFTP")
	usage := "sagax ssh cp [--user USER] [--allow-stale] [--mux [--mux-persist DUR]] [-r] [-O] <src> <dst>"
	fs.Usage = func() { printCommandUsage(stderr, "ssh cp", usage) }

	head := args
	var trailing []string
	if idx := indexOf(args, "--"); idx >= 0 {
		head = args[:idx]
		trailing = args[idx+1:]
	}
	pos, err := parseInterleavedArgs(fs, head)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitSuccess
		}
		return ExitGeneral
	}
	pos = append(pos, trailing...)
	if len(pos) != 2 {
		printCommandUsage(stderr, "ssh cp", usage)
		return ExitGeneral
	}
	spec, err := parseSSHCpArgs(pos[0], pos[1])
	if err != nil {
		printLocalError(stderr, err)
		printCommandUsage(stderr, "ssh cp", usage)
		return ExitGeneral
	}
	muxSettings, err := resolveSSHMux(*mux, *muxPersist)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if spec.Upload {
		info, statErr := os.Stat(spec.LocalPath)
		if statErr != nil {
			printLocalError(stderr, statErr)
			return ExitGeneral
		}
		if info.IsDir() && !recursive {
			printLocalError(stderr, fmt.Errorf("%q is a directory; pass -r to copy recursively", spec.LocalPath))
			return ExitGeneral
		}
	}
	configPath, socketPath, _, code := sshUsePath(ctx, opts, spec.Target, *user, *force, *allowStale, muxSettings, stdout, stderr)
	if code != ExitSuccess {
		return code
	}
	scpBin, err := exec.LookPath("scp")
	if err != nil {
		printLocalError(stderr, fmt.Errorf("scp client not found in PATH: %w", err))
		return ExitGeneral
	}
	if muxSettings.Enabled {
		if sshBin, lookErr := exec.LookPath("ssh"); lookErr == nil {
			cleanStaleMuxSocket(sshBin, configPath, spec.Target, socketPath)
		}
	}
	scpArgs := []string{"-F", configPath}
	if recursive {
		scpArgs = append(scpArgs, "-r")
	}
	if *legacy {
		scpArgs = append(scpArgs, "-O")
	}
	remoteOperand := sshCPHostAlias + ":" + spec.RemotePath
	scpArgs = append(scpArgs, "--")
	if spec.Upload {
		scpArgs = append(scpArgs, spec.LocalPath, remoteOperand)
	} else {
		scpArgs = append(scpArgs, remoteOperand, spec.LocalPath)
	}
	cmd := exec.Command(scpBin, scpArgs...)
	cmd.Env = filteredEnv()
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return childExitCode(err, stderr, "scp")
	}
	return ExitSuccess
}

func parseSSHCpArgs(src, dst string) (sshCpSpec, error) {
	srcTarget, srcPath, srcRemote, err := parseSSHCpEndpoint(src)
	if err != nil {
		return sshCpSpec{}, err
	}
	dstTarget, dstPath, dstRemote, err := parseSSHCpEndpoint(dst)
	if err != nil {
		return sshCpSpec{}, err
	}
	switch {
	case !srcRemote && !dstRemote:
		return sshCpSpec{}, errors.New("either source or destination must be a remote target (<target>:<path>)")
	case srcRemote && dstRemote:
		return sshCpSpec{}, errors.New("remote-to-remote copy is not supported; one side must be a local path")
	case srcRemote:
		return sshCpSpec{
			Target:     srcTarget,
			RemotePath: srcPath,
			LocalPath:  dst,
			Upload:     false,
		}, nil
	default:
		return sshCpSpec{
			Target:     dstTarget,
			RemotePath: dstPath,
			LocalPath:  src,
			Upload:     true,
		}, nil
	}
}

func parseSSHCpEndpoint(arg string) (target, remotePath string, remote bool, err error) {
	if arg == "" {
		return "", "", false, errors.New("path argument must not be empty")
	}
	if isLocalCPPath(arg) {
		return "", "", false, nil
	}
	idx := strings.IndexByte(arg, ':')
	if idx < 0 {
		return "", "", false, nil
	}
	target = arg[:idx]
	remotePath = arg[idx+1:]
	if target == "" {
		return "", "", false, fmt.Errorf("missing target name before ':' in %q", arg)
	}
	if remotePath == "" {
		return "", "", false, fmt.Errorf("missing remote path after ':' in %q (use %s:. for the remote home directory)", arg, target)
	}
	return target, remotePath, true, nil
}

func isLocalCPPath(arg string) bool {
	for _, prefix := range []string{"/", "./", "../", "~/", `\`, `.\`, `..\`} {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	// Windows drive-letter paths such as C:\foo or C:/foo.
	if len(arg) >= 2 && isASCIIAlpha(arg[0]) && arg[1] == ':' &&
		(len(arg) == 2 || arg[2] == '\\' || arg[2] == '/') {
		return true
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
