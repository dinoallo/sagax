package broker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dinoallo/sagax/internal/api"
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
	// Insecure serves plaintext HTTP without client authentication instead
	// of mTLS. Testing only. It requires a loopback Listen address unless
	// InsecureAllowNonLoopback is set, and it makes CAFile, CertFile and
	// KeyFile optional.
	Insecure                 bool
	InsecureAllowNonLoopback bool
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
		tlsConfig, err = loadServerTLS(cfg.CAFile, cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, err
		}
	}
	reg, err := NewRegistry(cfg.StaleAfter, cfg.OfflineAfter, cfg.StateFile, cfg.Logger)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:         cfg,
		reg:         reg,
		logger:      cfg.Logger,
		tlsConfig:   tlsConfig,
		sweeperStop: make(chan struct{}),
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

// loadServerTLS builds the TLS 1.3 configuration with mandatory client
// certificates signed by the CA in caFile.
func loadServerTLS(caFile, certFile, keyFile string) (*tls.Config, error) {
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
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
		ClientAuth:   tls.RequireAndVerifyClientCert,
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
	return mux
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
	if strings.TrimSpace(req.ClusterName) == "" {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "cluster_name is required", HealthyClusters: []string{}})
		return
	}
	if strings.TrimSpace(req.ClusterUID) == "" {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "cluster_uid is required", HealthyClusters: []string{}})
		return
	}
	if reason := validateKubeconfig(req.Kubeconfig, req.APIServer); reason != "" {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidKubeconfig, Message: reason, HealthyClusters: []string{}})
		return
	}
	now := time.Now().UTC()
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
	writeJSON(w, status, e)
}
