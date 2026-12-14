package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

type cacheMeta struct {
	ClusterName string    `json:"cluster_name"`
	ClusterUID  string    `json:"cluster_uid"`
	APIServer   string    `json:"api_server"`
	Status      string    `json:"status"`
	FetchedAt   time.Time `json:"fetched_at"`
}

// writeSessionKubeconfig materializes credentials into a session-scoped
// temporary directory. It never touches ~/.kube/config.
func writeSessionKubeconfig(cluster string, creds *api.Credentials, ttl time.Duration, stdout io.Writer) (string, error) {
	dir, err := sessionDir(cluster, stdout)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create session directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("chmod session directory: %w", err)
	}
	kcPath := filepath.Join(dir, "kubeconfig")
	metaPath := filepath.Join(dir, "meta.json")
	if ttl > 0 && cacheValid(kcPath, metaPath, creds, ttl) {
		return kcPath, nil
	}
	if err := atomicWriteFile(kcPath, []byte(creds.Kubeconfig), 0o600); err != nil {
		return "", err
	}
	meta := cacheMeta{
		ClusterName: creds.ClusterName,
		ClusterUID:  creds.ClusterUID,
		APIServer:   creds.APIServer,
		Status:      "healthy",
		FetchedAt:   time.Now().UTC(),
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(metaPath, data, 0o600); err != nil {
		return "", err
	}
	return kcPath, nil
}

func sessionDir(cluster string, stdout io.Writer) (string, error) {
	sid, err := sessionID(stdout)
	if err != nil {
		return "", err
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("sagax-%s-%s", sanitize(sid), sanitize(cluster))), nil
}

// sessionID derives a stable per-session identifier. SAGAX_SESSION_ID wins.
// Codex exports CODEX_SESSION_ID/CODEX_THREAD_ID, which stay stable across
// tool calls even though the parent PID of each command can change; prefer
// them over the tty/ppid heuristic. Otherwise the terminal device, parent
// PID, and working directory are mixed so two worktrees get independent paths
// even when launched by the same tool.
func sessionID(stdout io.Writer) (string, error) {
	if v := strings.TrimSpace(os.Getenv("SAGAX_SESSION_ID")); v != "" {
		return sanitize(v), nil
	}
	if v := strings.TrimSpace(os.Getenv("CODEX_SESSION_ID")); v != "" {
		return sanitize(v), nil
	}
	if v := strings.TrimSpace(os.Getenv("CODEX_THREAD_ID")); v != "" {
		return sanitize(v), nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	tty := ""
	if f, ok := stdout.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			if p, err := os.Readlink("/proc/self/fd/1"); err == nil {
				tty = p
			}
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", tty, os.Getppid(), cwd)))
	return hex.EncodeToString(sum[:8]), nil
}

func sanitize(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "session"
	}
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func cacheValid(kcPath, metaPath string, creds *api.Credentials, ttl time.Duration) bool {
	metaData, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var meta cacheMeta
	if err := json.Unmarshal(metaData, &meta); err != nil {
		return false
	}
	if meta.ClusterUID != creds.ClusterUID || time.Since(meta.FetchedAt) > ttl {
		return false
	}
	existing, err := os.ReadFile(kcPath)
	if err != nil {
		return false
	}
	return sha256.Sum256(existing) == sha256.Sum256([]byte(creds.Kubeconfig))
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return fmt.Errorf("chmod temporary file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	tmpName = ""
	return nil
}

func filteredEnv() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KUBECONFIG=") || strings.HasPrefix(kv, "SAGAX_CLUSTER=") {
			continue
		}
		// Drop Helm kube connection overrides (HELM_KUBECONTEXT,
		// HELM_KUBEAPISERVER, HELM_KUBETOKEN, etc.) so child helm commands
		// target only the session-scoped KUBECONFIG injected by sagax.
		if strings.HasPrefix(kv, "HELM_KUBE") {
			continue
		}
		// The enrollment token is a credential for this process only; never
		// leak it into kubectl or any other child.
		if strings.HasPrefix(kv, "SAGAX_ENROLL_TOKEN=") {
			continue
		}
		env = append(env, kv)
	}
	return env
}
