package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/broker"
	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/testutil"
)

// TestMain isolates the tests from a developer's ~/.config/sagax/config.json
// and from any SAGAX_* variables in the parent environment.
func TestMain(m *testing.M) {
	f, err := os.CreateTemp("", "sagax-cli-test-config-*.json")
	if err != nil {
		panic(err)
	}
	if _, err := f.WriteString("{}"); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
	_ = os.Setenv("SAGAX_CONFIG_FILE", f.Name())
	for _, key := range []string{
		"SAGAX_BROKER_URL", "SAGAX_CA_FILE", "SAGAX_CERT_FILE", "SAGAX_KEY_FILE",
		"SAGAX_TLS_SERVER_NAME", "SAGAX_TIMEOUT", "SAGAX_SESSION_ID", "SAGAX_CACHE_TTL", "SAGAX_INSECURE",
	} {
		_ = os.Setenv(key, "")
	}
	code := m.Run()
	_ = os.Remove(f.Name())
	os.Exit(code)
}

func TestLoadConfigValid(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := `{
  "broker_url": "https://broker.example.com:8443",
  "ca_file": "ca.crt",
  "cert_file": "~/certs/cli.crt",
  "key_file": "/abs/cli.key",
  "server_name": "broker.example.com",
  "timeout": "30s"
}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BrokerURL != "https://broker.example.com:8443" {
		t.Fatalf("broker_url = %q", cfg.BrokerURL)
	}
	if cfg.CAFile != filepath.Join(dir, "ca.crt") {
		t.Fatalf("ca_file = %q, want relative to config dir", cfg.CAFile)
	}
	if cfg.CertFile != filepath.Join(home, "certs", "cli.crt") {
		t.Fatalf("cert_file = %q, want ~ expanded", cfg.CertFile)
	}
	if cfg.KeyFile != "/abs/cli.key" {
		t.Fatalf("key_file = %q", cfg.KeyFile)
	}
	if cfg.ServerName != "broker.example.com" {
		t.Fatalf("server_name = %q", cfg.ServerName)
	}
	if cfg.Timeout != 30*time.Second {
		t.Fatalf("timeout = %s", cfg.Timeout)
	}
}

func TestLoadConfigMissingDefault(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("XDG_CONFIG_HOME handling is platform-specific")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BrokerURL != "" || cfg.CAFile != "" || cfg.Timeout != defaultTimeout {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadConfigNoHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("HOME handling is platform-specific")
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("missing HOME must not fail: %v", err)
	}
	if cfg.BrokerURL != "" || cfg.Timeout != defaultTimeout {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadConfigExplicitMissing(t *testing.T) {
	_, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"))
	if err == nil || !strings.Contains(err.Error(), "config file not found") {
		t.Fatalf("expected missing-file error, got %v", err)
	}
}

func TestLoadConfigInvalid(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"invalid json", "{not json", "parse config"},
		{"unknown field", `{"broker_url":"https://x","unknown":1}`, "parse config"},
		{"http without insecure", `{"broker_url":"http://x"}`, `set "insecure": true`},
		{"invalid url", `{"broker_url":"ftp://x","insecure":true}`, "broker_url must start with https://"},
		{"invalid timeout", `{"timeout":"abc"}`, "invalid timeout"},
		{"negative timeout", `{"timeout":"-1s"}`, "timeout must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tt.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadConfig(path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoadConfigInsecure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"broker_url":"http://127.0.0.1:8443","insecure":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Insecure || cfg.BrokerURL != "http://127.0.0.1:8443" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestConfigPrecedence(t *testing.T) {
	t.Setenv("SAGAX_BROKER_URL", "https://env.example:8443")
	t.Setenv("SAGAX_TIMEOUT", "7s")
	cfg := &resolvedConfig{BrokerURL: "https://config.example:8443", Timeout: 5 * time.Second, Insecure: true}

	opts := &Options{config: cfg}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addGlobalFlags(fs, opts)
	if err := fs.Parse([]string{"--broker-url", "https://flag.example:8443", "--timeout", "3s"}); err != nil {
		t.Fatal(err)
	}
	if opts.BrokerURL != "https://flag.example:8443" {
		t.Fatalf("flag broker_url = %q", opts.BrokerURL)
	}
	if opts.Timeout != 3*time.Second {
		t.Fatalf("flag timeout = %s", opts.Timeout)
	}

	opts = &Options{config: cfg}
	fs = flag.NewFlagSet("test", flag.ContinueOnError)
	addGlobalFlags(fs, opts)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if opts.BrokerURL != "https://env.example:8443" {
		t.Fatalf("env broker_url = %q", opts.BrokerURL)
	}
	if opts.Timeout != 7*time.Second {
		t.Fatalf("env timeout = %s", opts.Timeout)
	}

	// insecure: the config file enables it, the flag or env can disable it.
	opts = &Options{config: cfg}
	fs = flag.NewFlagSet("test", flag.ContinueOnError)
	addGlobalFlags(fs, opts)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if !opts.Insecure {
		t.Fatal("config insecure = false")
	}
	opts = &Options{config: cfg}
	fs = flag.NewFlagSet("test", flag.ContinueOnError)
	addGlobalFlags(fs, opts)
	if err := fs.Parse([]string{"--insecure=false"}); err != nil {
		t.Fatal(err)
	}
	if opts.Insecure {
		t.Fatal("flag --insecure=false must override the config file")
	}
	t.Setenv("SAGAX_INSECURE", "false")
	opts = &Options{config: cfg}
	fs = flag.NewFlagSet("test", flag.ContinueOnError)
	addGlobalFlags(fs, opts)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if opts.Insecure {
		t.Fatal("env SAGAX_INSECURE=false must override the config file")
	}
}

func TestRunUsesConfigFile(t *testing.T) {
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

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgData, err := json.Marshal(map[string]string{
		"broker_url": "https://" + ln.Addr().String(),
		"ca_file":    bundle.CAFile,
		"cert_file":  bundle.ClientCertFile,
		"key_file":   bundle.ClientKeyFile,
		"timeout":    "2s",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, cfgData, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAGAX_CONFIG_FILE", cfgPath)

	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"ls", "--json"}, &stdout, &stderr)
	if code != ExitSuccess {
		t.Fatalf("ls exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"cluster_name":"a"`) {
		t.Fatalf("unexpected ls output: %s", stdout.String())
	}
}

func TestRunInsecureUsesConfigFile(t *testing.T) {
	srv, err := broker.New(broker.Config{
		Insecure:      true,
		Listen:        "127.0.0.1:0",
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
	baseURL := "http://" + ln.Addr().String()
	client, err := brokerclient.New(brokerclient.Config{BaseURL: baseURL, Insecure: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Heartbeat(context.Background(), api.HeartbeatRequest{
		ClusterName: "a", ClusterUID: "uid-a", APIServer: "https://192.0.2.10:6443", Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgData, err := json.Marshal(map[string]any{
		"broker_url": baseURL,
		"insecure":   true,
		"timeout":    "2s",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, cfgData, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAGAX_CONFIG_FILE", cfgPath)

	// Plaintext from the config file; no certificates anywhere.
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"ls", "--json"}, &stdout, &stderr); code != ExitSuccess {
		t.Fatalf("ls exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"cluster_name":"a"`) {
		t.Fatalf("unexpected ls output: %s", stdout.String())
	}

	// The flag overrides the config file and refuses the plaintext broker.
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"ls", "--insecure=false", "--json"}, &stdout, &stderr); code != ExitGeneral {
		t.Fatalf("ls --insecure=false exit %d, want %d: %s", code, ExitGeneral, stderr.String())
	}
	if !strings.Contains(stderr.String(), "must use https") {
		t.Fatalf("expected https error, got: %s", stderr.String())
	}

	// http:// in the config file is rejected without the explicit opt-in.
	if err := os.WriteFile(cfgPath, []byte(`{"broker_url":"`+baseURL+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"ls", "--json"}, &stdout, &stderr); code != ExitGeneral {
		t.Fatalf("ls without insecure exit %d, want %d: %s", code, ExitGeneral, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"insecure": true`) {
		t.Fatalf("expected insecure hint, got: %s", stderr.String())
	}
}
