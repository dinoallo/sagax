// Package api defines the JSON contracts shared by sagaxd, sagax-agent, and
// the sagax CLI.
package api

import "time"

const (
	PathHealthz    = "/healthz"
	PathHeartbeat  = "/v1/agents/heartbeat"
	PathClusters   = "/v1/clusters"
	PathCredential = "/v1/clusters/"
	PathSuffix     = "/credentials"
	PathEnroll     = "/v1/enroll"
	PathSSHTargets = "/v1/ssh/targets"
	PathSSHSign    = "/v1/ssh/sign"

	StatusHealthy = "healthy"
	StatusStale   = "stale"
	StatusOffline = "offline"

	RoleClusterAdmin = "cluster-admin"

	CapabilityK8sAdmin = "k8s-admin"
	CapabilitySSH      = "ssh"

	ErrorClusterNotFound       = "cluster_not_found"
	ErrorClusterUnavailable    = "cluster_unavailable"
	ErrorCredentialsMissing    = "credentials_unavailable"
	ErrorInvalidRequest        = "invalid_request"
	ErrorInvalidKubeconfig     = "invalid_kubeconfig"
	ErrorUnauthorized          = "unauthorized"
	ErrorForbidden             = "forbidden"
	ErrorEnrollRejected        = "enrollment_rejected"
	ErrorInvalidCSR            = "invalid_csr"
	ErrorNotFound              = "not_found"
	ErrorSSHTargetNotFound     = "ssh_target_not_found"
	ErrorSSHTargetUnavailable  = "ssh_target_unavailable"
	ErrorSSHHostKeyUnavailable = "ssh_host_key_unavailable"
	ErrorSSHForbidden          = "ssh_forbidden"
	ErrorSSHPublicKeyInvalid   = "ssh_public_key_invalid"
	ErrorSSHAgentIdentity      = "ssh_agent_identity_required"
	ErrorSSHSignFailed         = "ssh_sign_failed"
)

// HeartbeatRequest is the payload sent by sagax-agent.
//
// Cluster heartbeats carry ClusterName and ClusterUID (and optionally
// Kubeconfig and/or cluster-scoped SSHTargets). Standalone host heartbeats
// omit ClusterName and ClusterUID and carry only SSHTargets.
type HeartbeatRequest struct {
	ClusterName  string            `json:"cluster_name,omitempty"`
	ClusterUID   string            `json:"cluster_uid,omitempty"`
	APIServer    string            `json:"api_server,omitempty"`
	Namespace    string            `json:"namespace,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Summary      string            `json:"summary,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	// Kubeconfig is optional: omitted when unchanged or in standalone mode.
	Kubeconfig string `json:"kubeconfig,omitempty"`
	// SSHTargets reports the SSH hosts reachable through this agent. Omitted
	// when the agent does not manage SSH targets. Existing targets are kept
	// when omitted, and each target tracks its own last-seen time.
	SSHTargets []SSHTarget `json:"ssh_targets,omitempty"`
	ReportedAt time.Time   `json:"reported_at,omitempty"`
}

// Cluster is a discovery record. It intentionally omits the kubeconfig.
type Cluster struct {
	ClusterName  string            `json:"cluster_name"`
	ClusterUID   string            `json:"cluster_uid"`
	Status       string            `json:"status"`
	StatusReason string            `json:"status_reason,omitempty"`
	LastSeenAt   time.Time         `json:"last_seen_at"`
	APIServer    string            `json:"api_server"`
	Namespace    string            `json:"namespace"`
	Labels       map[string]string `json:"labels,omitempty"`
	Summary      string            `json:"summary,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
}

// SSHTarget describes an SSH host reported by an agent. HostKey is the
// public host key in authorized_keys form; the broker never stores or returns
// SSH private keys.
type SSHTarget struct {
	Name         string            `json:"name"`
	ClusterName  string            `json:"cluster_name,omitempty"`
	Group        string            `json:"group,omitempty"`
	NodeName     string            `json:"node_name,omitempty"`
	Host         string            `json:"host"`
	Port         int               `json:"port,omitempty"`
	Users        []string          `json:"users,omitempty"`
	HostKey      string            `json:"host_key,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Status       string            `json:"status,omitempty"`
	StatusReason string            `json:"status_reason,omitempty"`
	LastSeenAt   time.Time         `json:"last_seen_at,omitempty"`
}

// SSHSignRequest asks sagaxd to sign an SSH user certificate. Only the public
// key is sent; the private key never leaves the client.
type SSHSignRequest struct {
	Target     string   `json:"target"`
	PublicKey  string   `json:"public_key"`
	Principals []string `json:"principals,omitempty"`
	// AllowStale asks for a certificate even when the target's heartbeat is
	// stale or offline. It exists for node recovery, where the node's agent
	// may be down while sshd still answers. The host key and the SSH policy
	// are still required.
	AllowStale bool `json:"allow_stale,omitempty"`
}

// SSHSignResponse is the result of a successful SSH certificate signing.
type SSHSignResponse struct {
	Target      SSHTarget `json:"target"`
	Certificate string    `json:"certificate"`
	CAPublicKey string    `json:"ca_public_key,omitempty"`
	Principals  []string  `json:"principals"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Credentials is the response for GET /v1/clusters/{name}/credentials.
type Credentials struct {
	ClusterName  string    `json:"cluster_name"`
	ClusterUID   string    `json:"cluster_uid"`
	APIServer    string    `json:"api_server"`
	Namespace    string    `json:"namespace"`
	Role         string    `json:"role"`
	Capabilities []string  `json:"capabilities"`
	LastSeenAt   time.Time `json:"last_seen_at"`
	Kubeconfig   string    `json:"kubeconfig"`
}

// EnrollRequest asks sagaxd to sign a client certificate. The CSR is
// authenticated either by a one-time enrollment token or by the client
// certificate already presented during the TLS handshake (renewal).
type EnrollRequest struct {
	CSRPEM  string `json:"csr_pem"`
	Subject string `json:"subject,omitempty"`
	// RenewalCertificatePEM is an expired certificate presented for renewal
	// without a token. The client proves possession of the private key by
	// signing the CSR with the same key. The broker accepts it only inside
	// its configured renewal grace period.
	RenewalCertificatePEM string `json:"renewal_certificate_pem,omitempty"`
}

// EnrollResponse is the result of a successful enrollment.
type EnrollResponse struct {
	// CertificatePEM contains the issued client certificate and its chain.
	CertificatePEM string `json:"certificate_pem"`
	// CAPEM is the CA that signed the certificate. Clients use it as the
	// trust anchor for subsequent broker connections.
	CAPEM     string    `json:"ca_pem"`
	Subject   string    `json:"subject"`
	Role      string    `json:"role,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	// SSHUserCAPublicKey is the broker's OpenSSH user CA public key in
	// authorized_keys form when SSH signing is enabled on the broker. Agents
	// can write it directly to TrustedUserCAKeys during VM bootstrap.
	SSHUserCAPublicKey string `json:"ssh_user_ca_public_key,omitempty"`
}

// Error is the actionable JSON error payload returned by sagaxd.
type Error struct {
	Error           string     `json:"error"`
	ClusterName     string     `json:"cluster_name,omitempty"`
	Status          string     `json:"status,omitempty"`
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
	Message         string     `json:"message"`
	HealthyClusters []string   `json:"healthy_clusters"`
	HealthyTargets  []string   `json:"healthy_targets,omitempty"`
}
