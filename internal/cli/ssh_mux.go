package cli

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

const (
	defaultSSHMuxPersist = 60 * time.Second
	maxSSHMuxPersist     = 5 * time.Minute
)

// sshMuxSettings captures the opt-in ControlMaster configuration.
// Multiplexing is disabled by default because a persisted master keeps an
// authenticated connection alive after the short-lived certificate expires.
type sshMuxSettings struct {
	Enabled bool
	Persist time.Duration
}

func addSSHMuxFlags(fs *flag.FlagSet) (*bool, *time.Duration) {
	return fs.Bool("mux", envBool("SAGAX_SSH_MUX", false),
			"reuse one SSH connection for repeated commands to the same target (opt-in)"),
		fs.Duration("mux-persist", envDuration("SAGAX_SSH_MUX_PERSIST", defaultSSHMuxPersist),
			"idle lifetime of the mux master (default 60s, max 5m)")
}

func resolveSSHMux(enabled bool, persist time.Duration) (sshMuxSettings, error) {
	if persist < 0 {
		return sshMuxSettings{}, fmt.Errorf("--mux-persist must not be negative")
	}
	if !enabled {
		return sshMuxSettings{}, nil
	}
	if persist == 0 {
		return sshMuxSettings{}, fmt.Errorf("--mux-persist must be positive when --mux is enabled")
	}
	if persist > maxSSHMuxPersist {
		return sshMuxSettings{}, fmt.Errorf("--mux-persist must not exceed %s", maxSSHMuxPersist)
	}
	return sshMuxSettings{Enabled: true, Persist: persist}, nil
}

// muxControlSeconds converts the persist duration to whole seconds for the
// OpenSSH ControlPersist directive, rounding up so a sub-second value still
// produces a usable master.
func muxControlSeconds(d time.Duration) int {
	secs := int64(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return int(secs)
}

// sshMuxSocketPath returns a short, session-scoped ControlPath. It must stay
// under the Unix socket path limit (about 104 bytes) even for long target
// names, so it lives outside the per-target session directory and uses a hash
// instead of the target name. The hash covers the broker, target endpoint,
// host key, login user, and client identity so that a different host or
// identity can never reuse an existing master.
func sshMuxSocketPath(brokerURL string, target api.SSHTarget, user, idHash string, stdout io.Writer) (string, error) {
	sid, err := sessionID(stdout)
	if err != nil {
		return "", err
	}
	material := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s",
		brokerURL, target.Name, target.Host, target.Port, target.HostKey, user, idHash)
	sum := sha256.Sum256([]byte(material))
	return filepath.Join(os.TempDir(), fmt.Sprintf("sagax-mux-%s-%x", sanitize(sid), sum[:8]), "c"), nil
}

// prepareSSHMuxDir creates the private directory that holds the control
// socket, so another local user cannot squat on the path.
func prepareSSHMuxDir(socketPath string) error {
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create SSH mux directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod SSH mux directory: %w", err)
	}
	return nil
}

// stopMuxMaster asks a running master to exit. It is used when --force
// requests a fresh certificate, so the new certificate is actually used
// instead of being bypassed by an already authenticated master.
func stopMuxMaster(sshBin, configPath, targetName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshBin, "-F", configPath, "-O", "exit", targetName)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	_ = cmd.Run()
}

// cleanStaleMuxSocket removes a ControlPath whose master is gone or
// unresponsive. It does not test the underlying TCP connection; the
// ServerAlive options in the generated config handle that case.
func cleanStaleMuxSocket(sshBin, configPath, targetName, socketPath string) {
	info, err := os.Stat(socketPath)
	if err != nil {
		return
	}
	if info.Mode()&os.ModeSocket == 0 {
		_ = os.Remove(socketPath)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshBin, "-F", configPath, "-O", "check", targetName)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		_ = os.Remove(socketPath)
	}
}
