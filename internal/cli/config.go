package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// errConfigNotFound marks an explicitly requested config file that does not
// exist. `sagax login` tolerates it because login creates the file.
var errConfigNotFound = errors.New("config file not found")

const defaultTimeout = 10 * time.Second

// fileConfig is the JSON representation of the CLI configuration file.
type fileConfig struct {
	BrokerURL string `json:"broker_url"`
	CAFile    string `json:"ca_file"`
	CertFile  string `json:"cert_file"`
	KeyFile   string `json:"key_file"`
	// IdentityDir is where `sagax login` stores the client identity. When
	// set, the three file paths above default to files inside it.
	IdentityDir string `json:"identity_dir,omitempty"`
	ServerName  string `json:"server_name"`
	Timeout     string `json:"timeout"`
	// Insecure allows broker_url to use http:// without client certificates.
	// Testing only. https:// URLs always use mTLS.
	Insecure bool `json:"insecure"`
}

// resolvedConfig holds values loaded from the config file. Environment
// variables and flags are applied on top by addGlobalFlags.
type resolvedConfig struct {
	BrokerURL   string
	CAFile      string
	CertFile    string
	KeyFile     string
	IdentityDir string
	ServerName  string
	Timeout     time.Duration
	Insecure    bool
}

func defaultConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}
	return filepath.Join(dir, "sagax", "config.json"), nil
}

// loadConfig reads the optional JSON configuration file. An empty path means
// the platform default. A missing default file is not an error; a missing
// explicitly requested file is.
func loadConfig(path string) (*resolvedConfig, error) {
	explicit := strings.TrimSpace(path) != ""
	if !explicit {
		p, err := defaultConfigPath()
		if err != nil {
			// The default file is optional, so an unknown config directory
			// (for example no HOME in a minimal container) means "no file".
			return &resolvedConfig{Timeout: defaultTimeout}, nil
		}
		path = p
	}
	cfg := &resolvedConfig{Timeout: defaultTimeout}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if explicit {
				return nil, fmt.Errorf("%w: %s", errConfigNotFound, path)
			}
			return cfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var fc fileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fc); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	base := filepath.Dir(path)
	resolve := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		if p == "~" || strings.HasPrefix(p, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("resolve home directory: %w", err)
			}
			p = filepath.Join(home, strings.TrimPrefix(p, "~/"))
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		return filepath.Clean(p), nil
	}
	if cfg.CAFile, err = resolve(fc.CAFile); err != nil {
		return nil, err
	}
	if cfg.CertFile, err = resolve(fc.CertFile); err != nil {
		return nil, err
	}
	if cfg.KeyFile, err = resolve(fc.KeyFile); err != nil {
		return nil, err
	}
	if cfg.IdentityDir, err = resolve(fc.IdentityDir); err != nil {
		return nil, err
	}
	// An identity directory implies the conventional file names, which keeps
	// `sagax login` and hand-written configs compatible.
	if cfg.IdentityDir != "" {
		if cfg.CAFile == "" {
			cfg.CAFile = filepath.Join(cfg.IdentityDir, "ca.crt")
		}
		if cfg.CertFile == "" {
			cfg.CertFile = filepath.Join(cfg.IdentityDir, "client.crt")
		}
		if cfg.KeyFile == "" {
			cfg.KeyFile = filepath.Join(cfg.IdentityDir, "client.key")
		}
	}
	cfg.BrokerURL = strings.TrimSpace(fc.BrokerURL)
	cfg.ServerName = strings.TrimSpace(fc.ServerName)
	cfg.Insecure = fc.Insecure
	switch {
	case cfg.BrokerURL == "", strings.HasPrefix(cfg.BrokerURL, "https://"):
	case strings.HasPrefix(cfg.BrokerURL, "http://") && cfg.Insecure:
	case strings.HasPrefix(cfg.BrokerURL, "http://"):
		return nil, fmt.Errorf("config %s: broker_url uses http://; set \"insecure\": true to allow a plaintext broker (testing only)", path)
	default:
		return nil, fmt.Errorf("config %s: broker_url must start with https://", path)
	}
	if fc.Timeout != "" {
		d, err := time.ParseDuration(fc.Timeout)
		if err != nil {
			return nil, fmt.Errorf("config %s: invalid timeout %q: %w", path, fc.Timeout, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("config %s: timeout must be positive", path)
		}
		cfg.Timeout = d
	}
	return cfg, nil
}

// commandFromArgs returns the first positional command before "--". It is
// only used to decide whether a missing config file is fatal; the flag
// package performs the real parsing later.
func commandFromArgs(args []string) string {
	valueFlags := map[string]bool{
		"--config": true, "-config": true,
		"--broker-url": true, "-broker-url": true,
		"--ca": true, "-ca": true,
		"--cert": true, "-cert": true,
		"--key": true, "-key": true,
		"--identity-dir": true, "-identity-dir": true,
		"--server-name": true, "-server-name": true,
		"--timeout": true, "-timeout": true,
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return ""
		}
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
		name := arg
		if idx := strings.Index(arg, "="); idx >= 0 {
			name = arg[:idx]
		}
		if valueFlags[name] {
			i++
		}
	}
	return ""
}

// configPathFromArgs returns the value of a --config flag before the "--"
// separator. It lets the CLI load the file before parsing the full flag set.
func configPathFromArgs(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return ""
		}
		if args[i] == "--config" || args[i] == "-config" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		for _, prefix := range []string{"--config=", "-config="} {
			if strings.HasPrefix(args[i], prefix) {
				return strings.TrimPrefix(args[i], prefix)
			}
		}
	}
	return ""
}
