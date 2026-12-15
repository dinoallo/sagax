package broker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/identity"
	"github.com/dinoallo/sagax/internal/sshca"
)

// Config configures the mTLS broker.
type Config struct {
	Listen        string
	CAFile        string
	CertFile      string
	KeyFile       string
	StateFile     string
	StaleAfter    time.Duration
	OfflineAfter  time.Duration
	SweepInterval time.Duration
	MaxBodyBytes  int64
	Logger        *log.Logger
	// SSHTargetRetention is how long an SSH target stays registered after
	// its last heartbeat. Zero selects the default of 24 hours.
	SSHTargetRetention time.Duration
	// Insecure serves plaintext HTTP without client authentication instead
	// of mTLS. Testing only. It requires a loopback Listen address unless
	// InsecureAllowNonLoopback is set, and it makes CAFile, CertFile and
	// KeyFile optional.
	Insecure                 bool
	InsecureAllowNonLoopback bool
	// Enroll enables POST /v1/enroll, which exchanges a one-time token or a
	// Kubernetes ServiceAccount token for a short-lived client certificate.
	Enroll EnrollmentConfig
	// SSH enables SSH target discovery and short-lived OpenSSH user
	// certificate signing.
	SSH SSHConfig
}

// SSHConfig configures the SSH user certificate authority and authorization
// policy. It requires mTLS; SSH signing is never available in insecure mode.
type SSHConfig struct {
	Enabled       bool
	UserCAKeyFile string
	// CertTTL is the lifetime of issued SSH user certificates.
	CertTTL time.Duration
	// PolicyFile maps enrolled subjects to targets and principals.
	PolicyFile string
}

// EnrollmentConfig configures certificate enrollment.
type EnrollmentConfig struct {
	Enabled bool
	// CAKeyFile is the private key of the CA in Config.CAFile. It is only
	// loaded when enrollment is enabled.
	CAKeyFile string
	// CertTTL is the lifetime of issued client certificates.
	CertTTL time.Duration
	// TokenFile is a JSON file of token records. It is reloaded when it
	// changes on disk.
	TokenFile string
	// StateFile persists per-token use counters. Optional; without it the
	// counters reset when sagaxd restarts.
	StateFile string
	// RenewalGrace is how long after expiry an enrolled certificate may
	// renew itself without a token. Zero disables expired-certificate
	// renewal.
	RenewalGrace time.Duration
	// Kubernetes enables ServiceAccount token enrollment through the
	// TokenReview API.
	Kubernetes *identity.KubernetesConfig
}

// Server is the sagaxd mTLS broker, or a plaintext broker in insecure mode.
type Server struct {
	cfg         Config
	reg         *Registry
	httpServer  *http.Server
	logger      *log.Logger
	tlsConfig   *tls.Config
	sweeperOnce sync.Once
	sweeperStop chan struct{}
	issuer      *identity.Issuer
	tokens      *identity.TokenStore
	k8sAuth     *identity.KubernetesAuthenticator
	sshCA       *sshca.CA
	sshPolicy   *sshca.Policy
}

// New builds a broker server and loads its optional state file.
func New(cfg Config) (*Server, error) {
	if cfg.Listen == "" {
		cfg.Listen = ":8443"
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 4 << 20
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = 10 * time.Second
	}
	if cfg.SSHTargetRetention <= 0 {
		cfg.SSHTargetRetention = 24 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stderr, "", log.LstdFlags|log.LUTC)
	}
	var (
		tlsConfig *tls.Config
		err       error
	)
	if cfg.Insecure {
		// A plaintext listener exposes cluster credentials to anyone who can
		// reach it, so it is confined to loopback unless explicitly widened.
		if !isLoopbackListen(cfg.Listen) && !cfg.InsecureAllowNonLoopback {
			return nil, fmt.Errorf("--insecure requires a loopback --listen address such as 127.0.0.1:8443, or --insecure-allow-non-loopback")
		}
	} else {
		tlsConfig, err = loadServerTLS(cfg.CAFile, cfg.CertFile, cfg.KeyFile, cfg.Enroll.Enabled)
		if err != nil {
			return nil, err
		}
	}
	var (
		issuer  *identity.Issuer
		tokens  *identity.TokenStore
		k8sAuth *identity.KubernetesAuthenticator
	)
	if cfg.Enroll.Enabled && cfg.Insecure {
		return nil, fmt.Errorf("--enroll cannot be combined with --insecure")
	}
	if cfg.Enroll.Enabled {
		if cfg.Enroll.CAKeyFile == "" {
			return nil, fmt.Errorf("--enroll requires --ca-key")
		}
		if cfg.Enroll.RenewalGrace < 0 {
			return nil, fmt.Errorf("--enroll-renewal-grace must not be negative")
		}
		caPEM, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		caKeyPEM, err := os.ReadFile(cfg.Enroll.CAKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read CA key: %w", err)
		}
		issuer, err = identity.NewIssuer(caPEM, caKeyPEM, cfg.Enroll.CertTTL)
		if err != nil {
			return nil, fmt.Errorf("load enrollment CA: %w", err)
		}
		if cfg.Enroll.TokenFile != "" {
			tokens = identity.NewTokenStore(cfg.Enroll.TokenFile, cfg.Enroll.StateFile, cfg.Logger)
			cfg.Logger.Printf("enrollment token file %s: %d record(s)", cfg.Enroll.TokenFile, tokens.Count())
		}
		if cfg.Enroll.Kubernetes != nil {
			k8sAuth, err = identity.NewKubernetesAuthenticator(*cfg.Enroll.Kubernetes)
			if err != nil {
				return nil, fmt.Errorf("configure Kubernetes enrollment: %w", err)
			}
		}
		if tokens == nil && k8sAuth == nil {
			return nil, fmt.Errorf("--enroll requires --enroll-token-file or --enroll-kubernetes")
		}
		cfg.Logger.Printf("certificate enrollment enabled (client certificate TTL %s, renewal grace %s, token file %t, kubernetes %t)",
			issuer.TTL(), cfg.Enroll.RenewalGrace, tokens != nil, k8sAuth != nil)
	}
	var (
		sshCA     *sshca.CA
		sshPolicy *sshca.Policy
	)
	if cfg.SSH.Enabled {
		if cfg.Insecure {
			return nil, fmt.Errorf("--ssh cannot be combined with --insecure: SSH signing requires mTLS")
		}
		if cfg.SSH.UserCAKeyFile == "" {
			return nil, fmt.Errorf("--ssh requires --ssh-user-ca-key")
		}
		if cfg.SSH.PolicyFile == "" {
			return nil, fmt.Errorf("--ssh requires --ssh-policy-file")
		}
		caKeyPEM, err := os.ReadFile(cfg.SSH.UserCAKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read SSH user CA key: %w", err)
		}
		sshCA, err = sshca.New(caKeyPEM, cfg.SSH.CertTTL)
		if err != nil {
			return nil, fmt.Errorf("load SSH user CA: %w", err)
		}
		sshPolicy, err = sshca.LoadPolicy(cfg.SSH.PolicyFile)
		if err != nil {
			return nil, err
		}
		cfg.Logger.Printf("SSH certificate signing enabled (cert TTL %s, policy %s)", sshCA.TTL(), cfg.SSH.PolicyFile)
	}
	reg, err := NewRegistry(cfg.StaleAfter, cfg.OfflineAfter, cfg.SSHTargetRetention, cfg.StateFile, cfg.Logger)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:         cfg,
		reg:         reg,
		logger:      cfg.Logger,
		tlsConfig:   tlsConfig,
		sweeperStop: make(chan struct{}),
		issuer:      issuer,
		tokens:      tokens,
		k8sAuth:     k8sAuth,
		sshCA:       sshCA,
		sshPolicy:   sshPolicy,
	}
	s.httpServer = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	return s, nil
}

// loadServerTLS builds the TLS 1.3 configuration. Client certificates are
// mandatory unless enrollment is enabled, in which case a client may connect
// without one to reach POST /v1/enroll; every other route is guarded by
// requireClientCert.
func loadServerTLS(caFile, certFile, keyFile string, enrollmentEnabled bool) (*tls.Config, error) {
	if caFile == "" || certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("--ca, --cert, and --key are required unless --insecure is set")
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificates found in %s", caFile)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load broker key pair: %w", err)
	}
	// Serve the CA with the leaf so clients that pin the CA can build the
	// chain on the first enrollment connection.
	if block, _ := pem.Decode(caPEM); block != nil {
		if caCert, err := x509.ParseCertificate(block.Bytes); err == nil && len(cert.Certificate) > 0 {
			present := false
			for _, der := range cert.Certificate {
				if bytes.Equal(der, caCert.Raw) {
					present = true
					break
				}
			}
			if !present {
				cert.Certificate = append(cert.Certificate, caCert.Raw)
			}
		}
	}
	clientAuth := tls.RequireAndVerifyClientCert
	if enrollmentEnabled {
		clientAuth = tls.VerifyClientCertIfGiven
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
		ClientAuth:   clientAuth,
		ClientCAs:    pool,
		Certificates: []tls.Certificate{cert},
	}, nil
}

// isLoopbackListen reports whether addr binds only the loopback interface.
// An empty host (":8443") binds every interface and is not loopback.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Handler returns the HTTP routing handler. It is exported for tests.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc(api.PathHeartbeat, s.handleHeartbeat)
	mux.HandleFunc(api.PathClusters, s.handleClusters)
	mux.HandleFunc(api.PathClusters+"/", s.handleClusterPath)
	if s.enrollmentEnabled() {
		mux.HandleFunc(api.PathEnroll, s.handleEnroll)
	}
	if s.sshEnabled() {
		mux.HandleFunc(api.PathSSHTargets, s.handleSSHTargets)
		mux.HandleFunc(api.PathSSHSign, s.handleSSHSign)
	}
	return s.requireClientCert(mux)
}

// requireClientCert keeps mTLS mandatory for every route except enrollment.
// When enrollment is enabled the TLS listener accepts connections without a
// client certificate, so the check has to happen at the HTTP layer.
func (s *Server) requireClientCert(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.tlsConfig != nil && !s.isEnrollPath(r.URL.Path) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				writeError(w, http.StatusUnauthorized, api.Error{
					Error:           api.ErrorUnauthorized,
					Message:         "client certificate required",
					HealthyClusters: []string{},
				})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isEnrollPath(path string) bool {
	return s.enrollmentEnabled() && path == api.PathEnroll
}

func (s *Server) enrollmentEnabled() bool { return s.issuer != nil }

func (s *Server) sshEnabled() bool { return s.sshCA != nil }

// handleEnroll exchanges an enrollment credential for a short-lived client
// certificate. Authentication happens in this order: an existing verified
// client certificate (renewal), an X-Sagax-Enroll-Token header, or a bearer
// ServiceAccount token validated through TokenReview.
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.enrollmentEnabled() {
		writeError(w, http.StatusNotFound, api.Error{Error: api.ErrorNotFound, Message: "enrollment is not enabled on this broker", HealthyClusters: []string{}})
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "POST is required", HealthyClusters: []string{}})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	var req api.EnrollRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, api.Error{Error: api.ErrorInvalidRequest, Message: "request body too large", HealthyClusters: []string{}})
			return
		}
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "invalid JSON: " + err.Error(), HealthyClusters: []string{}})
		return
	}
	if strings.TrimSpace(req.CSRPEM) == "" {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidCSR, Message: "csr_pem is required", HealthyClusters: []string{}})
		return
	}
	csr, err := identity.ParseCSR([]byte(req.CSRPEM))
	if err != nil {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidCSR, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	ident, err := s.authenticateEnroll(r, req, csr)
	if err != nil {
		s.logger.Printf("enroll rejected remote=%s: %v", remoteIP(r.RemoteAddr), err)
		writeError(w, http.StatusUnauthorized, api.Error{Error: api.ErrorUnauthorized, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	role, err := identity.NormalizeRole(ident.Role)
	if err != nil {
		writeError(w, http.StatusUnauthorized, api.Error{Error: api.ErrorUnauthorized, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	subject, err := resolveEnrollSubject(ident, role, req, csr)
	if err != nil {
		s.logger.Printf("enroll subject rejected remote=%s role=%s: %v", remoteIP(r.RemoteAddr), role, err)
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidCSR, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	now := time.Now().UTC()
	certPEM, expiresAt, err := s.issuer.IssueWithRole(csr, subject, role, now)
	if err != nil {
		s.logger.Printf("enroll issue failed subject=%s role=%s: %v", subject, role, err)
		writeError(w, http.StatusInternalServerError, api.Error{Error: api.ErrorEnrollRejected, Message: "failed to issue client certificate", HealthyClusters: []string{}})
		return
	}
	resp := api.EnrollResponse{
		CertificatePEM: string(certPEM),
		CAPEM:          string(s.issuer.CACertPEM()),
		Subject:        subject,
		Role:           role,
		ExpiresAt:      expiresAt,
	}
	if s.sshCA != nil {
		resp.SSHUserCAPublicKey = s.sshCA.PublicKeyLine()
	}
	s.logger.Printf("enroll issued subject=%s role=%s method=%s remote=%s expires=%s", subject, role, ident.Method, remoteIP(r.RemoteAddr), expiresAt.Format(time.RFC3339))
	writeJSON(w, http.StatusOK, resp)
}

// authenticateEnroll resolves the caller identity from the TLS client
// certificate or an enrollment credential header.
func (s *Server) authenticateEnroll(r *http.Request, req api.EnrollRequest, csr *x509.CertificateRequest) (*identity.Identity, error) {
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		return s.renewalIdentity(r, req)
	}
	if req.RenewalCertificatePEM != "" {
		return s.expiredCertificateIdentity(req.RenewalCertificatePEM, csr)
	}
	if token := strings.TrimSpace(r.Header.Get("X-Sagax-Enroll-Token")); token != "" {
		if s.tokens == nil {
			return nil, errors.New("token enrollment is not enabled on this broker")
		}
		return s.tokens.Authenticate(token, time.Now().UTC())
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		if s.k8sAuth == nil {
			return nil, errors.New("token enrollment through Kubernetes is not enabled on this broker")
		}
		return s.k8sAuth.Authenticate(r.Context(), strings.TrimSpace(auth[7:]))
	}
	return nil, errors.New("an enrollment token or an existing client certificate is required")
}

// renewalIdentity accepts an existing enrollment-issued certificate that is
// inside its renewal window. The subject cannot change, so a valid identity
// cannot mint certificates for somebody else.
func (s *Server) renewalIdentity(r *http.Request, req api.EnrollRequest) (*identity.Identity, error) {
	peer := r.TLS.PeerCertificates[0]
	if !identity.IsEnrolledCert(peer) {
		return nil, errors.New("the presented client certificate was not issued by enrollment")
	}
	if !time.Now().Before(peer.NotAfter) {
		return nil, errors.New("client certificate has expired; use the expired-certificate renewal flow")
	}
	lifetime := peer.NotAfter.Sub(peer.NotBefore)
	if lifetime <= 0 {
		return nil, errors.New("client certificate has an invalid validity period")
	}
	if remaining := time.Until(peer.NotAfter); remaining > lifetime/3 {
		return nil, fmt.Errorf("client certificate is not eligible for renewal yet (expires %s)", peer.NotAfter.Format(time.RFC3339))
	}
	subject := peer.Subject.CommonName
	if subject == "" {
		return nil, errors.New("client certificate has no common name")
	}
	if requested := strings.TrimSpace(req.Subject); requested != "" && requested != subject {
		return nil, errors.New("renewal cannot change the certificate subject")
	}
	role := identity.RoleClient
	if identity.IsAgentCert(peer) {
		role = identity.RoleAgent
	}
	return &identity.Identity{
		Subject:   subject,
		Name:      subject,
		Role:      role,
		Method:    identity.MethodRenewal,
		ExpiresAt: peer.NotAfter,
	}, nil
}

// expiredCertificateIdentity renews an expired enrollment certificate
// without a token. The caller sends the certificate in the request body and
// proves possession of the private key by signing the CSR with the same key.
// The broker accepts it only inside the configured renewal grace period.
func (s *Server) expiredCertificateIdentity(certPEM string, csr *x509.CertificateRequest) (*identity.Identity, error) {
	if s.cfg.Enroll.RenewalGrace <= 0 {
		return nil, errors.New("expired-certificate renewal is not enabled on this broker")
	}
	if s.issuer == nil {
		return nil, errors.New("certificate enrollment is not enabled on this broker")
	}
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("renewal_certificate_pem must contain a CERTIFICATE PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse renewal certificate: %w", err)
	}
	if !identity.IsEnrolledCert(cert) {
		return nil, errors.New("the presented certificate was not issued by enrollment")
	}
	if cert.Subject.CommonName == "" {
		return nil, errors.New("renewal certificate has no common name")
	}
	now := time.Now().UTC()
	if !now.After(cert.NotAfter) {
		return nil, errors.New("certificate is not expired; use the mTLS renewal path")
	}
	if expired := now.Sub(cert.NotAfter); expired > s.cfg.Enroll.RenewalGrace {
		return nil, fmt.Errorf("certificate expired %s ago, beyond the %s renewal grace period; ask the broker operator for an enrollment token",
			expired.Round(time.Second), s.cfg.Enroll.RenewalGrace)
	}
	if !identity.PublicKeyMatches(cert, csr) {
		return nil, errors.New("the CSR public key does not match the expired certificate")
	}
	if csr.Subject.CommonName != "" && csr.Subject.CommonName != cert.Subject.CommonName {
		return nil, errors.New("renewal cannot change the certificate subject")
	}
	roots := x509.NewCertPool()
	roots.AddCert(s.issuer.CACert())
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: cert.NotBefore,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return nil, fmt.Errorf("verify expired certificate: %w", err)
	}
	role := identity.RoleClient
	if identity.IsAgentCert(cert) {
		role = identity.RoleAgent
	}
	return &identity.Identity{
		Subject:   cert.Subject.CommonName,
		Name:      cert.Subject.CommonName,
		Role:      role,
		Method:    "expired-cert-renewal",
		ExpiresAt: cert.NotAfter,
	}, nil
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// StartSweeper starts the background status sweeper exactly once.
func (s *Server) StartSweeper() {
	s.sweeperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(s.cfg.SweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-s.sweeperStop:
					return
				case <-ticker.C:
					s.reg.Sweep(time.Now().UTC())
				}
			}
		}()
	})
}

// ListenAndServe serves mTLS traffic (or plaintext in insecure mode) until the
// listener fails or Shutdown is called.
func (s *Server) ListenAndServe() error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.cfg.Listen, err)
	}
	if s.tlsConfig == nil {
		s.logger.Printf("WARNING: sagaxd listening on %s in INSECURE mode: plaintext HTTP, no TLS, no client authentication. Anyone who can reach this port can read cluster credentials. Testing only.", s.cfg.Listen)
	} else if s.enrollmentEnabled() {
		s.logger.Printf("sagaxd listening on %s (TLS 1.3, mTLS required except /v1/enroll)", s.cfg.Listen)
	} else {
		s.logger.Printf("sagaxd listening on %s (TLS 1.3, mTLS required)", s.cfg.Listen)
	}
	return s.Serve(ln)
}

// Serve accepts connections on an existing listener. It is useful for tests.
func (s *Server) Serve(ln net.Listener) error {
	if s.tlsConfig == nil {
		return s.httpServer.Serve(ln)
	}
	return s.httpServer.Serve(tls.NewListener(ln, s.tlsConfig))
}

// Shutdown gracefully drains the server and stops the sweeper.
func (s *Server) Shutdown(ctx context.Context) error {
	close(s.sweeperStop)
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "method not allowed", HealthyClusters: []string{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "POST is required", HealthyClusters: []string{}})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	var req api.HeartbeatRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, api.Error{Error: api.ErrorInvalidRequest, Message: "request body too large", HealthyClusters: []string{}})
			return
		}
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "invalid JSON: " + err.Error(), HealthyClusters: []string{}})
		return
	}
	clusterName := strings.TrimSpace(req.ClusterName)
	clusterUID := strings.TrimSpace(req.ClusterUID)
	standalone := clusterName == "" && clusterUID == "" && len(req.SSHTargets) > 0 && req.Kubeconfig == "" && strings.TrimSpace(req.APIServer) == ""
	if !standalone {
		if clusterName == "" {
			writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "cluster_name is required", HealthyClusters: []string{}})
			return
		}
		if clusterUID == "" {
			writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "cluster_uid is required", HealthyClusters: []string{}})
			return
		}
		if reason := validateKubeconfig(req.Kubeconfig, req.APIServer); reason != "" {
			writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidKubeconfig, Message: reason, HealthyClusters: []string{}})
			return
		}
	}
	if reason := validateSSHTargets(&req); reason != "" {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: reason, HealthyClusters: []string{}})
		return
	}
	if len(req.SSHTargets) > 0 {
		if !identity.IsAgentCert(s.peerCertificate(r)) {
			writeError(w, http.StatusForbidden, api.Error{Error: api.ErrorSSHAgentIdentity, Message: "reporting SSH targets requires an agent client certificate (OU=agent)", HealthyClusters: []string{}})
			return
		}
	}
	now := time.Now().UTC()
	if standalone {
		targets, err := s.reg.UpsertSSHTargets(req.SSHTargets, now)
		if err != nil {
			writeError(w, http.StatusConflict, api.Error{Error: api.ErrorInvalidRequest, Message: err.Error(), HealthyClusters: []string{}})
			return
		}
		s.logger.Printf("heartbeat standalone ssh_targets=%d", len(targets))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	rec, uidChanged := s.reg.Upsert(req, now)
	s.logger.Printf("heartbeat cluster=%s uid=%s status=%s kubeconfig=%t uid_changed=%t", rec.ClusterName, rec.ClusterUID, rec.Status, req.Kubeconfig != "", uidChanged)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleClusters(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "GET is required", HealthyClusters: []string{}})
		return
	}
	writeJSON(w, http.StatusOK, s.reg.List(time.Now().UTC()))
}

func (s *Server) handleClusterPath(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "GET is required", HealthyClusters: []string{}})
		return
	}
	if identity.IsAgentCert(s.peerCertificate(r)) {
		writeError(w, http.StatusForbidden, api.Error{Error: api.ErrorForbidden, Message: "agent certificates cannot read cluster credentials", HealthyClusters: []string{}})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, api.PathClusters+"/")
	name = strings.TrimSuffix(name, api.PathSuffix)
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "..") {
		writeError(w, http.StatusNotFound, api.Error{Error: api.ErrorClusterNotFound, Message: "invalid cluster name", HealthyClusters: s.reg.HealthyNames(time.Now().UTC())})
		return
	}
	now := time.Now().UTC()
	rec, ok := s.reg.Get(name, now)
	if !ok {
		writeError(w, http.StatusNotFound, api.Error{
			Error:           api.ErrorClusterNotFound,
			ClusterName:     name,
			Message:         fmt.Sprintf("cluster '%s' is not registered in sagaxd", name),
			HealthyClusters: s.reg.HealthyNames(now),
		})
		return
	}
	if rec.Status != api.StatusHealthy {
		lastSeen := rec.LastSeenAt
		msg := "cluster heartbeat stale; cluster may be destroyed or network-isolated"
		if rec.Status == api.StatusOffline {
			msg = "cluster is offline; no heartbeat for an extended period; cluster may be destroyed or network-isolated"
		}
		writeError(w, http.StatusConflict, api.Error{
			Error:           api.ErrorClusterUnavailable,
			ClusterName:     name,
			Status:          rec.Status,
			LastSeenAt:      &lastSeen,
			Message:         msg,
			HealthyClusters: s.reg.HealthyNames(now),
		})
		return
	}
	if rec.Kubeconfig == "" {
		lastSeen := rec.LastSeenAt
		writeError(w, http.StatusConflict, api.Error{
			Error:           api.ErrorCredentialsMissing,
			ClusterName:     name,
			Status:          rec.Status,
			LastSeenAt:      &lastSeen,
			Message:         "cluster credentials have not been reported yet",
			HealthyClusters: s.reg.HealthyNames(now),
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Credentials{
		ClusterName:  rec.ClusterName,
		ClusterUID:   rec.ClusterUID,
		APIServer:    rec.APIServer,
		Namespace:    rec.Namespace,
		Role:         api.RoleClusterAdmin,
		Capabilities: nonEmptyStrings(rec.Capabilities),
		LastSeenAt:   rec.LastSeenAt,
		Kubeconfig:   rec.Kubeconfig,
	})
}

func validateKubeconfig(kubeconfig, apiServer string) string {
	for _, value := range []string{kubeconfig, apiServer} {
		if strings.Contains(value, "kubernetes.default.svc") {
			return "kubeconfig/api_server must use an externally reachable API server address, not kubernetes.default.svc"
		}
	}
	return ""
}

func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, e api.Error) {
	if e.HealthyClusters == nil {
		e.HealthyClusters = []string{}
	}
	if e.HealthyTargets == nil {
		e.HealthyTargets = []string{}
	}
	writeJSON(w, status, e)
}

// resolveEnrollSubject determines the certificate CommonName for an enrollment
// request. For regular client tokens and exact agent subjects, the credential
// always dictates the subject. For agent fleet tokens whose subject contains a
// glob pattern (for example "pve/*"), the CSR or request subject must match
// that pattern.
func resolveEnrollSubject(ident *identity.Identity, role string, req api.EnrollRequest, csr *x509.CertificateRequest) (string, error) {
	pattern := strings.TrimSpace(ident.Subject)
	if role == identity.RoleAgent && strings.Contains(pattern, "*") {
		candidate := strings.TrimSpace(req.Subject)
		if candidate == "" {
			candidate = strings.TrimSpace(csr.Subject.CommonName)
		}
		if candidate == "" {
			return "", fmt.Errorf("agent enrollment token pattern %q requires a CSR common name", pattern)
		}
		if strings.Contains(candidate, "*") || strings.ContainsAny(candidate, " \t\r\n") {
			return "", fmt.Errorf("requested agent subject %q is invalid", candidate)
		}
		if pattern != "*" {
			ok, err := path.Match(pattern, candidate)
			if err != nil || !ok {
				return "", fmt.Errorf("requested agent subject %q does not match allowed pattern %q", candidate, pattern)
			}
		}
		return candidate, nil
	}
	subject := pattern
	if subject == "" {
		subject = strings.TrimSpace(req.Subject)
	}
	if subject == "" {
		subject = strings.TrimSpace(csr.Subject.CommonName)
	}
	return subject, nil
}
