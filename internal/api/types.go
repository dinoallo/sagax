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

	StatusHealthy = "healthy"
	StatusStale   = "stale"
	StatusOffline = "offline"

	RoleClusterAdmin = "cluster-admin"

	CapabilityK8sAdmin = "k8s-admin"

	ErrorClusterNotFound    = "cluster_not_found"
	ErrorClusterUnavailable = "cluster_unavailable"
	ErrorCredentialsMissing = "credentials_unavailable"
	ErrorInvalidRequest     = "invalid_request"
	ErrorInvalidKubeconfig  = "invalid_kubeconfig"
	ErrorUnauthorized       = "unauthorized"
	ErrorEnrollRejected     = "enrollment_rejected"
	ErrorInvalidCSR         = "invalid_csr"
	ErrorNotFound           = "not_found"
)

// HeartbeatRequest is the payload sent by sagax-agent.
type HeartbeatRequest struct {
	ClusterName  string            `json:"cluster_name"`
	ClusterUID   string            `json:"cluster_uid"`
	APIServer    string            `json:"api_server"`
	Namespace    string            `json:"namespace"`
	Labels       map[string]string `json:"labels,omitempty"`
	Summary      string            `json:"summary,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	// Kubeconfig is optional: omitted when unchanged.
	Kubeconfig string    `json:"kubeconfig,omitempty"`
	ReportedAt time.Time `json:"reported_at,omitempty"`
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
}

// EnrollResponse is the result of a successful enrollment.
type EnrollResponse struct {
	// CertificatePEM contains the issued client certificate and its chain.
	CertificatePEM string `json:"certificate_pem"`
	// CAPEM is the CA that signed the certificate. Clients use it as the
	// trust anchor for subsequent broker connections.
	CAPEM     string    `json:"ca_pem"`
	Subject   string    `json:"subject"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Error is the actionable JSON error payload returned by sagaxd.
type Error struct {
	Error           string     `json:"error"`
	ClusterName     string     `json:"cluster_name,omitempty"`
	Status          string     `json:"status,omitempty"`
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
	Message         string     `json:"message"`
	HealthyClusters []string   `json:"healthy_clusters"`
}
