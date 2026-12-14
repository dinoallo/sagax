package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	brokerclient "github.com/dinoallo/sagax/internal/client"
	"github.com/dinoallo/sagax/internal/identity"
)

const (
	identityCertName = "client.crt"
	identityKeyName  = "client.key"
	identityCAName   = "ca.crt"
)

// localAuthError marks a failure that means "this machine has no usable
// identity". The CLI maps it to ExitNotAuthenticated so agents stop and ask
// for an enrollment token instead of retrying.
type localAuthError struct {
	message string
	// expired marks an otherwise readable certificate whose NotAfter has
	// passed. The CLI uses it to try tokenless renewal before giving up.
	expired bool
}

func (e *localAuthError) Error() string { return e.message }

func runLogin(ctx context.Context, opts *Options, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("login", opts, stderr)
	tokenFlag := fs.String("token", envString("SAGAX_ENROLL_TOKEN", ""), "one-time enrollment token (SAGAX_ENROLL_TOKEN)")
	nameFlag := fs.String("name", envString("SAGAX_IDENTITY_NAME", ""), "CSR common name when the enrollment credential has no subject (SAGAX_IDENTITY_NAME)")
	force := fs.Bool("force", false, "generate a new private key even if one exists")
	authMethod := fs.String("auth-method", "auto", "enrollment credential type: auto, token, or kubernetes")
	fs.Usage = func() {
		printCommandUsage(stderr, "login", "sagax login [broker-url] [--token TOKEN] [--name NAME] [--identity-dir DIR]")
	}
	// Go's flag package stops at the first positional argument, so accept
	// both "sagax login URL --token T" and "sagax login --token T URL".
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		opts.BrokerURL = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return ExitGeneral
	}
	if fs.NArg() > 1 {
		printCommandUsage(stderr, "login", "sagax login [broker-url] [--token TOKEN] [--name NAME] [--identity-dir DIR]")
		return ExitGeneral
	}
	if fs.NArg() == 1 {
		opts.BrokerURL = fs.Arg(0)
	}
	brokerURL := strings.TrimRight(strings.TrimSpace(opts.BrokerURL), "/")
	if brokerURL == "" {
		printLocalError(stderr, errors.New("broker URL is required: pass it as an argument or set SAGAX_BROKER_URL"))
		return ExitGeneral
	}
	dir, err := resolveIdentityDir(opts)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		printLocalError(stderr, fmt.Errorf("create identity directory: %w", err))
		return ExitGeneral
	}
	certPath := filepath.Join(dir, identityCertName)
	keyPath := filepath.Join(dir, identityKeyName)
	caPath := filepath.Join(dir, identityCAName)
	if *force {
		_ = os.Remove(keyPath)
		_ = os.Remove(certPath)
	}
	token := strings.TrimSpace(*tokenFlag)
	if token == "" {
		// No token: an existing identity is enough. Verify it and report.
		ok, err := verifyExistingIdentity(ctx, opts, stdout, stderr)
		if ok {
			return ExitSuccess
		}
		if err != nil {
			printLocalError(stderr, err)
			if isAuthError(err) {
				printNotAuthenticatedHint(stderr, opts)
				return ExitNotAuthenticated
			}
			return ExitGeneral
		}
		fmt.Fprintln(stderr, "sagax: not authenticated: no enrollment token and no usable client identity")
		printNotAuthenticatedHint(stderr, opts)
		return ExitNotAuthenticated
	}
	keyPEM, err := loadOrCreateKey(keyPath)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	name := strings.TrimSpace(*nameFlag)
	if name == "" {
		name = existingCommonName(certPath)
	}
	if name == "" {
		name = defaultIdentityName()
	}
	csrPEM, err := identity.NewCSR(key, name)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	method := strings.ToLower(strings.TrimSpace(*authMethod))
	parsed, parseErr := identity.ParseToken(token)
	switch method {
	case "auto":
		method = "kubernetes"
		if parseErr == nil {
			method = "token"
		}
	case "token", "kubernetes":
	default:
		printLocalError(stderr, fmt.Errorf("--auth-method must be auto, token, or kubernetes"))
		return ExitGeneral
	}
	enrollCfg := brokerclient.Config{
		BaseURL:           brokerURL,
		ServerName:        opts.ServerName,
		Timeout:           opts.Timeout,
		Insecure:          opts.Insecure,
		AllowNoClientCert: true,
	}
	// A stale config may point at a CA that a previous logout removed. Fall
	// back to the fingerprint embedded in the token.
	caFile := opts.CAFile
	if caFile != "" {
		if _, err := os.Stat(caFile); err != nil {
			caFile = ""
		}
	}
	switch {
	case caFile != "":
		enrollCfg.CAFile = caFile
	case parseErr == nil && len(parsed.CAPin) > 0:
		enrollCfg.CAPin = parsed.CAPin
	}
	client, err := brokerclient.New(enrollCfg)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	resp, err := client.Enroll(ctx, brokerclient.EnrollOptions{
		CSRPEM: csrPEM,
		Token:  token,
		Method: method,
	})
	if err != nil {
		printEnrollError(stderr, err, brokerURL)
		return exitCodeFor(err)
	}
	if len(parsed.CAPin) > 0 && caFile == "" {
		// The pin covers the CA certificate DER, not its PEM encoding.
		block, _ := pem.Decode([]byte(resp.CAPEM))
		if block == nil {
			printLocalError(stderr, errors.New("broker returned no CA certificate"))
			return ExitGeneral
		}
		sum := sha256.Sum256(block.Bytes)
		if !bytes.Equal(sum[:], parsed.CAPin) {
			printLocalError(stderr, errors.New("broker returned a CA that does not match the fingerprint in the enrollment token"))
			return ExitGeneral
		}
	}
	if err := writeFileAtomic(caPath, []byte(resp.CAPEM), 0o600); err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if err := writeFileAtomic(certPath, []byte(resp.CertificatePEM), 0o600); err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if err := saveLoginConfig(opts, brokerURL, dir, caPath, certPath, keyPath); err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	// Verify the identity end to end before reporting success.
	verify, err := brokerclient.New(brokerclient.Config{
		BaseURL:    brokerURL,
		CAFile:     caPath,
		CertFile:   certPath,
		KeyFile:    keyPath,
		ServerName: opts.ServerName,
		Timeout:    opts.Timeout,
		Insecure:   opts.Insecure,
	})
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	if _, err := verify.List(ctx); err != nil {
		printAPIError(stdout, stderr, err)
		return exitCodeFor(err)
	}
	fmt.Fprintf(stdout, "logged in to %s as %s (certificate expires %s)\n", brokerURL, resp.Subject, resp.ExpiresAt.Format(time.RFC3339))
	return ExitSuccess
}

func runLogout(opts *Options, stdout, stderr io.Writer) int {
	dir, err := resolveIdentityDir(opts)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	removed := 0
	for _, name := range []string{identityCertName, identityKeyName, identityCAName} {
		if err := os.Remove(filepath.Join(dir, name)); err == nil {
			removed++
		}
	}
	if removed == 0 {
		fmt.Fprintf(stderr, "sagax: no identity found in %s\n", dir)
		return ExitSuccess
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
	fmt.Fprintf(stdout, "logged out from %s\n", dir)
	return ExitSuccess
}

// verifyExistingIdentity reports a healthy stored identity without touching
// the network beyond one discovery request. ok is false with a nil error when
// there is no identity at all.
func verifyExistingIdentity(ctx context.Context, opts *Options, stdout, stderr io.Writer) (bool, error) {
	if opts.CertFile == "" || opts.KeyFile == "" {
		return false, nil
	}
	if _, err := os.Stat(opts.CertFile); err != nil {
		return false, nil
	}
	if _, err := os.Stat(opts.KeyFile); err != nil {
		return false, nil
	}
	// Let an expired certificate renew itself before declaring the identity
	// unusable. The broker enforces the grace period.
	ensureFreshIdentity(ctx, opts, stderr)
	if err := checkIdentityValid(opts.CertFile); err != nil {
		return false, err
	}
	if opts.CAFile != "" {
		if _, err := os.Stat(opts.CAFile); err != nil {
			return false, &localAuthError{message: fmt.Sprintf("read CA file: %v", err)}
		}
	}
	client, err := brokerclient.New(brokerclient.Config{
		BaseURL:    opts.BrokerURL,
		CAFile:     opts.CAFile,
		CertFile:   opts.CertFile,
		KeyFile:    opts.KeyFile,
		ServerName: opts.ServerName,
		Timeout:    opts.Timeout,
		Insecure:   opts.Insecure,
	})
	if err != nil {
		return false, err
	}
	if _, err := client.List(ctx); err != nil {
		return false, fmt.Errorf("verify stored identity against %s: %w", opts.BrokerURL, err)
	}
	subject := existingCommonName(opts.CertFile)
	fmt.Fprintf(stdout, "already logged in to %s as %s\n", opts.BrokerURL, subject)
	return true, nil
}

func resolveIdentityDir(opts *Options) (string, error) {
	if dir := strings.TrimSpace(opts.IdentityDir); dir != "" {
		expanded, err := expandHome(dir)
		if err != nil {
			return "", err
		}
		// Store an absolute path so the config file stays valid from any
		// working directory.
		return filepath.Abs(expanded)
	}
	if opts.config != nil && opts.config.IdentityDir != "" {
		return opts.config.IdentityDir, nil
	}
	base := filepath.Dir(opts.configPath)
	if opts.configPath == "" {
		path, err := defaultConfigPath()
		if err != nil {
			return "", err
		}
		base = filepath.Dir(path)
	}
	return filepath.Join(base, "identity"), nil
}

func expandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~/")), nil
	}
	return filepath.Clean(path), nil
}

func loadOrCreateKey(path string) ([]byte, error) {
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		return data, nil
	}
	key, err := identity.GenerateKey()
	if err != nil {
		return nil, err
	}
	data, err := identity.EncodePrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return nil, fmt.Errorf("write private key: %w", err)
	}
	return data, nil
}

func existingCommonName(certPath string) string {
	data, err := os.ReadFile(certPath)
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return ""
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	return cert.Subject.CommonName
}

func defaultIdentityName() string {
	username := os.Getenv("SUDO_USER")
	if username == "" {
		if u, err := user.Current(); err == nil && u.Username != "" {
			username = u.Username
		}
	}
	username = strings.TrimSpace(username)
	if username == "" {
		username = "sagax-user"
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return username
	}
	return username + "@" + strings.TrimSpace(host)
}

func saveLoginConfig(opts *Options, brokerURL, identityDir, caFile, certFile, keyFile string) error {
	path := opts.configPath
	if path == "" {
		p, err := defaultConfigPath()
		if err != nil {
			return err
		}
		path = p
	}
	fc := fileConfig{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &fc); err != nil {
			return fmt.Errorf("parse existing config %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	fc.BrokerURL = brokerURL
	fc.IdentityDir = identityDir
	fc.CAFile = caFile
	fc.CertFile = certFile
	fc.KeyFile = keyFile
	if fc.Timeout == "" {
		fc.Timeout = defaultTimeout.String()
	}
	data, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// ensureFreshIdentity renews a stored client certificate when it enters the
// last third of its lifetime. Renewal uses the existing certificate, so it
// never prompts for a token; an expired certificate can still renew itself
// for a broker-configured grace period.
//
// An already-expired certificate cannot be used in the TLS handshake. In
// that case the CLI sends the certificate in the request body and proves
// possession of the private key with a CSR signed by the same key. The
// broker accepts this only inside its renewal grace period, so a machine
// that was idle across the expiry can still recover on its next command.
func ensureFreshIdentity(ctx context.Context, opts *Options, stderr io.Writer) {
	if opts.CertFile == "" || opts.KeyFile == "" || opts.CAFile == "" {
		return
	}
	data, err := os.ReadFile(opts.CertFile)
	if err != nil {
		return
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return
	}
	remaining := time.Until(cert.NotAfter)
	lifetime := cert.NotAfter.Sub(cert.NotBefore)
	if lifetime <= 0 {
		return
	}
	// A valid certificate renews through mTLS only inside the last third.
	// An expired certificate renews through the request body, without a
	// token, as long as the broker's renewal grace period has not elapsed.
	if remaining > 0 && remaining > lifetime/3 {
		return
	}
	keyPEM, err := os.ReadFile(opts.KeyFile)
	if err != nil {
		return
	}
	key, err := identity.ParsePrivateKey(keyPEM)
	if err != nil {
		return
	}
	csrPEM, err := identity.NewCSR(key, cert.Subject.CommonName)
	if err != nil {
		return
	}
	enrollCfg := brokerclient.Config{
		BaseURL:    opts.BrokerURL,
		CAFile:     opts.CAFile,
		ServerName: opts.ServerName,
		Timeout:    opts.Timeout,
		Insecure:   opts.Insecure,
	}
	enrollOpts := brokerclient.EnrollOptions{CSRPEM: csrPEM, Method: "mtls"}
	if remaining <= 0 {
		enrollCfg.AllowNoClientCert = true
		enrollOpts.Method = "expired-cert"
		enrollOpts.RenewalCertificatePEM = data
	} else {
		enrollCfg.CertFile = opts.CertFile
		enrollCfg.KeyFile = opts.KeyFile
	}
	client, err := brokerclient.New(enrollCfg)
	if err != nil {
		return
	}
	resp, err := client.Enroll(ctx, enrollOpts)
	if err != nil {
		if remaining <= 0 {
			fmt.Fprintf(stderr, "sagax: client certificate renewal failed: %v\n", err)
		} else {
			fmt.Fprintf(stderr, "sagax: client certificate renewal failed: %v (continuing with the existing certificate)\n", err)
		}
		return
	}
	if err := writeFileAtomic(opts.CertFile, []byte(resp.CertificatePEM), 0o600); err != nil {
		fmt.Fprintf(stderr, "sagax: client certificate renewal failed: %v\n", err)
		return
	}
	fmt.Fprintf(stderr, "sagax: renewed client certificate (expires %s)\n", resp.ExpiresAt.Format(time.RFC3339))
}

func checkIdentityValid(certPath string) error {
	data, err := os.ReadFile(certPath)
	if err != nil {
		return &localAuthError{message: fmt.Sprintf("read client certificate: %v", err)}
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return &localAuthError{message: "client certificate is not PEM encoded"}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return &localAuthError{message: fmt.Sprintf("parse client certificate: %v", err)}
	}
	if time.Now().After(cert.NotAfter) {
		return &localAuthError{
			message: fmt.Sprintf("client certificate expired at %s", cert.NotAfter.Format(time.RFC3339)),
			expired: true,
		}
	}
	return nil
}

func printEnrollError(stderr io.Writer, err error, brokerURL string) {
	var ae *brokerclient.APIError
	if errors.As(err, &ae) {
		switch {
		case ae.StatusCode == http.StatusUnauthorized && strings.Contains(ae.Message, "already been used"):
			fmt.Fprintln(stderr, "sagax: enrollment token has already been used")
			fmt.Fprintln(stderr, "ask the broker operator for a new one-time token")
		case ae.StatusCode == http.StatusUnauthorized && strings.Contains(ae.Message, "expired"):
			fmt.Fprintln(stderr, "sagax: enrollment token expired")
			fmt.Fprintln(stderr, "ask the broker operator for a new one-time token")
		case ae.StatusCode == http.StatusUnauthorized:
			fmt.Fprintf(stderr, "sagax: enrollment rejected: %s\n", ae.Message)
		default:
			fmt.Fprintf(stderr, "sagax: enrollment failed: %v\n", err)
		}
		return
	}
	if strings.Contains(err.Error(), "certificate signed by unknown authority") || strings.Contains(err.Error(), "x509") {
		fmt.Fprintf(stderr, "sagax: enrollment failed for %s: the broker certificate is not trusted\n", brokerURL)
		fmt.Fprintln(stderr, "pass --ca <ca.crt>, or generate the token with `sagax token new --ca ca.crt` so it embeds the CA fingerprint")
		return
	}
	fmt.Fprintf(stderr, "sagax: enrollment failed for %s: %v\n", brokerURL, err)
}

func printNotAuthenticatedHint(stderr io.Writer, opts *Options) {
	brokerURL := strings.TrimRight(strings.TrimSpace(opts.BrokerURL), "/")
	if brokerURL == "" {
		brokerURL = "<broker-url>"
	}
	fmt.Fprintln(stderr, "ask the broker operator for a one-time enrollment token, then run:")
	fmt.Fprintf(stderr, "  SAGAX_ENROLL_TOKEN=<token> sagax login %s\n", brokerURL)
}
