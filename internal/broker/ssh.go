package broker

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/identity"
	"github.com/dinoallo/sagax/internal/sshca"
)

// peerCertificate returns the verified client certificate presented during
// the TLS handshake, if any.
func (s *Server) peerCertificate(r *http.Request) *x509.Certificate {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return nil
	}
	return r.TLS.PeerCertificates[0]
}

// sshSubject resolves the caller identity for an SSH route. Any verified
// non-CA, non-agent client certificate is accepted; the policy decides what
// it may do. This keeps the static CLI certificate workflow working while
// preventing agent certificates from minting user certificates.
func (s *Server) sshSubject(r *http.Request) (string, error) {
	cert := s.peerCertificate(r)
	if cert == nil {
		return "", errors.New("client certificate required")
	}
	if cert.IsCA {
		return "", errors.New("CA certificates cannot request SSH certificates")
	}
	if identity.IsAgentCert(cert) {
		return "", errors.New("agent certificates cannot request SSH certificates")
	}
	subject := strings.TrimSpace(cert.Subject.CommonName)
	if subject == "" {
		return "", errors.New("client certificate has no subject common name")
	}
	return subject, nil
}

func (s *Server) handleSSHTargets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "GET is required", HealthyClusters: []string{}})
		return
	}
	if _, err := s.sshSubject(r); err != nil {
		writeError(w, http.StatusForbidden, api.Error{Error: api.ErrorSSHForbidden, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	writeJSON(w, http.StatusOK, s.reg.ListSSHTargets(time.Now().UTC()))
}

func (s *Server) handleSSHSign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, api.Error{Error: "method_not_allowed", Message: "POST is required", HealthyClusters: []string{}})
		return
	}
	subject, err := s.sshSubject(r)
	if err != nil {
		writeError(w, http.StatusForbidden, api.Error{Error: api.ErrorSSHForbidden, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	var req api.SSHSignRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "invalid JSON: " + err.Error(), HealthyClusters: []string{}})
		return
	}
	req.Target = strings.TrimSpace(req.Target)
	if req.Target == "" {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorInvalidRequest, Message: "target is required", HealthyClusters: []string{}})
		return
	}
	now := time.Now().UTC()
	target, ok := s.reg.GetSSHTarget(req.Target, now)
	if !ok {
		writeError(w, http.StatusNotFound, api.Error{
			Error:          api.ErrorSSHTargetNotFound,
			Message:        fmt.Sprintf("SSH target '%s' is not registered in sagaxd", req.Target),
			HealthyTargets: s.reg.HealthySSHTargets(now),
		})
		return
	}
	// The heartbeat gate is a circuit-breaker for automation, not an
	// authorization check: the policy below and the client's pinned host key
	// still apply. allow_stale opts out of it for node recovery and is logged.
	if target.Status != api.StatusHealthy && !req.AllowStale {
		lastSeen := target.LastSeenAt
		writeError(w, http.StatusConflict, api.Error{
			Error:          api.ErrorSSHTargetUnavailable,
			Status:         target.Status,
			LastSeenAt:     &lastSeen,
			Message:        fmt.Sprintf("SSH target '%s' is %s; it may be destroyed or network-isolated", target.Name, target.Status),
			HealthyTargets: s.reg.HealthySSHTargets(now),
		})
		return
	}
	// A missing host key has no override: the client cannot pin the host.
	if strings.TrimSpace(target.HostKey) == "" {
		lastSeen := target.LastSeenAt
		writeError(w, http.StatusConflict, api.Error{
			Error:          api.ErrorSSHHostKeyUnavailable,
			Status:         target.Status,
			LastSeenAt:     &lastSeen,
			Message:        fmt.Sprintf("SSH target '%s' has not reported a host key", target.Name),
			HealthyTargets: s.reg.HealthySSHTargets(now),
		})
		return
	}
	pub, err := sshca.ParsePublicKey(req.PublicKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, api.Error{Error: api.ErrorSSHPublicKeyInvalid, Message: err.Error(), HealthyClusters: []string{}})
		return
	}
	principals := normalizePrincipals(req.Principals)
	if len(principals) == 0 {
		principals = normalizePrincipals(target.Users)
	}
	if len(principals) == 0 {
		principals = []string{"root"}
	}
	allowed := make([]string, 0, len(principals))
	for _, principal := range principals {
		// A target that reports no users offers root implicitly.
		offered := containsString(target.Users, principal) || (len(target.Users) == 0 && principal == "root")
		if !offered {
			writeError(w, http.StatusBadRequest, api.Error{
				Error:   api.ErrorInvalidRequest,
				Message: fmt.Sprintf("target '%s' does not offer principal %q", target.Name, principal),
			})
			return
		}
		if !s.sshPolicy.Allows(subject, target.Name, principal) {
			s.logger.Printf("ssh sign denied subject=%s target=%s principal=%s", subject, target.Name, principal)
			writeError(w, http.StatusForbidden, api.Error{
				Error:   api.ErrorSSHForbidden,
				Message: fmt.Sprintf("subject %q is not allowed to SSH to %q as %q", subject, target.Name, principal),
			})
			return
		}
		allowed = append(allowed, principal)
	}
	cert, err := s.sshCA.Sign(pub, subject, allowed, now)
	if err != nil {
		s.logger.Printf("ssh sign failed subject=%s target=%s: %v", subject, target.Name, err)
		writeError(w, http.StatusInternalServerError, api.Error{Error: api.ErrorSSHSignFailed, Message: "failed to sign SSH certificate", HealthyClusters: []string{}})
		return
	}
	expiresAt := time.Unix(int64(cert.ValidBefore), 0).UTC()
	if target.Status == api.StatusHealthy {
		s.logger.Printf("ssh sign issued subject=%s target=%s principals=%s expires=%s",
			subject, target.Name, strings.Join(allowed, ","), expiresAt.Format(time.RFC3339))
	} else {
		s.logger.Printf("ssh sign issued subject=%s target=%s principals=%s expires=%s allow_stale=true target_status=%s",
			subject, target.Name, strings.Join(allowed, ","), expiresAt.Format(time.RFC3339), target.Status)
	}
	writeJSON(w, http.StatusOK, api.SSHSignResponse{
		Target:      target,
		Certificate: sshca.CertificateLine(cert),
		CAPublicKey: s.sshCA.PublicKeyLine(),
		Principals:  allowed,
		ExpiresAt:   expiresAt,
	})
}

func normalizePrincipals(in []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// validateSSHTargets normalizes and validates the SSH targets carried by a
// heartbeat. It mutates the request so the registry stores normalized values.
//
// Cluster heartbeats require targets named "<cluster_name>/<node>".
// Standalone host heartbeats (empty ClusterName) accept either "<node>" or
// "<group>/<node>".
func validateSSHTargets(req *api.HeartbeatRequest) string {
	if len(req.SSHTargets) == 0 {
		return ""
	}
	clusterName := strings.TrimSpace(req.ClusterName)
	seen := make(map[string]bool, len(req.SSHTargets))
	for i := range req.SSHTargets {
		target := &req.SSHTargets[i]
		target.Name = strings.TrimSpace(target.Name)
		target.Group = strings.TrimSpace(target.Group)
		target.Host = strings.TrimSpace(target.Host)
		target.NodeName = strings.TrimSpace(target.NodeName)
		if target.Name == "" {
			return "ssh_targets[].name is required"
		}
		if len(target.Name) > 128 {
			return "ssh_targets[].name is too long"
		}
		if clusterName != "" {
			if !strings.HasPrefix(target.Name, clusterName+"/") {
				return fmt.Sprintf("ssh_targets[].name %q must be prefixed with cluster name %q followed by '/'", target.Name, clusterName)
			}
			if !validSSHTargetNode(strings.TrimPrefix(target.Name, clusterName+"/")) {
				return fmt.Sprintf("ssh_targets[].name %q has an invalid node segment", target.Name)
			}
		} else {
			if reason := validateStandaloneTargetName(target); reason != "" {
				return reason
			}
		}
		if seen[target.Name] {
			return fmt.Sprintf("duplicate ssh target %q", target.Name)
		}
		seen[target.Name] = true
		if target.Host == "" || strings.ContainsAny(target.Host, " \t\r\n") {
			return fmt.Sprintf("ssh target %q has an invalid host", target.Name)
		}
		if target.Port == 0 {
			target.Port = 22
		}
		if target.Port < 1 || target.Port > 65535 {
			return fmt.Sprintf("ssh target %q has an invalid port", target.Name)
		}
		target.Users = normalizePrincipals(target.Users)
		if len(target.Users) == 0 {
			target.Users = []string{"root"}
		}
		target.HostKey = strings.TrimSpace(target.HostKey)
		if target.HostKey != "" {
			_, normalized, err := sshca.ParseHostKey(target.HostKey)
			if err != nil {
				return fmt.Sprintf("ssh target %q host key: %v", target.Name, err)
			}
			target.HostKey = normalized
		}
	}
	return ""
}

func validSSHTargetNode(node string) bool {
	if node == "" || len(node) > 64 {
		return false
	}
	for _, r := range node {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func validateStandaloneTargetName(target *api.SSHTarget) string {
	target.ClusterName = ""
	if strings.Contains(target.Name, "/") {
		group, node, ok := strings.Cut(target.Name, "/")
		if !ok || strings.Contains(node, "/") || !validSSHTargetNode(group) || !validSSHTargetNode(node) {
			return fmt.Sprintf("ssh_targets[].name %q must be <node> or <group>/<node>", target.Name)
		}
		if target.Group != "" && target.Group != group {
			return fmt.Sprintf("ssh_targets[].group %q does not match target name prefix %q", target.Group, group)
		}
		target.Group = group
		if target.NodeName == "" {
			target.NodeName = node
		}
		return ""
	}
	if !validSSHTargetNode(target.Name) {
		return fmt.Sprintf("ssh_targets[].name %q has an invalid node segment", target.Name)
	}
	if target.Group != "" && !validSSHTargetNode(target.Group) {
		return fmt.Sprintf("ssh_targets[].group %q is invalid", target.Group)
	}
	if target.NodeName == "" {
		target.NodeName = target.Name
	}
	return ""
}
