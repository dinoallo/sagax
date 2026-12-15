// Package broker implements the in-memory cluster registry and the mTLS
// credential broker server.
package broker

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/dinoallo/sagax/internal/api"
)

const (
	stateVersion = 3
	// minStateVersion is the oldest on-disk state version still loaded.
	minStateVersion = 1
)

// Record is the mutable server-side state for one registered cluster.
type Record struct {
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
	Kubeconfig   string            `json:"kubeconfig,omitempty"`
	// SSHTargets is keyed by target name. Each target has its own last-seen
	// time so node agents can heartbeat independently of the cluster agent.
	SSHTargets map[string]*api.SSHTarget `json:"ssh_targets,omitempty"`
	CreatedAt  time.Time                 `json:"created_at"`
	UpdatedAt  time.Time                 `json:"updated_at"`
}

// Registry stores cluster records in memory and optionally mirrors them to a
// JSON state file. All exported methods are safe for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	clusters map[string]*Record
	// sshTargets stores standalone (non-cluster) SSH hosts keyed by name.
	sshTargets   map[string]*api.SSHTarget
	staleAfter   time.Duration
	offlineAfter time.Duration
	// sshTargetRetention is how long an SSH target stays registered after
	// its last heartbeat. It is independent of offlineAfter so that a node
	// whose agent has been down for hours can still be reached with
	// --allow-stale.
	sshTargetRetention time.Duration
	stateFile          string
	logger             *log.Logger
}

// NewRegistry creates an empty registry. sshTargetRetention is how long an
// SSH target outlives its last heartbeat before the sweeper drops it.
func NewRegistry(staleAfter, offlineAfter, sshTargetRetention time.Duration, stateFile string, logger *log.Logger) (*Registry, error) {
	if staleAfter <= 0 || offlineAfter <= 0 {
		return nil, fmt.Errorf("stale-after and offline-after must be positive")
	}
	if offlineAfter <= staleAfter {
		return nil, fmt.Errorf("offline-after (%s) must be greater than stale-after (%s)", offlineAfter, staleAfter)
	}
	if sshTargetRetention <= 0 {
		return nil, fmt.Errorf("ssh-target-retention must be positive")
	}
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags|log.LUTC)
	}
	r := &Registry{
		clusters:           make(map[string]*Record),
		sshTargets:         make(map[string]*api.SSHTarget),
		staleAfter:         staleAfter,
		offlineAfter:       offlineAfter,
		sshTargetRetention: sshTargetRetention,
		stateFile:          stateFile,
		logger:             logger,
	}
	if stateFile != "" {
		if err := r.load(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// StatusFor returns the health state for a last-seen timestamp. The broker
// uses server receive time, not the agent clock.
func (r *Registry) StatusFor(lastSeen, now time.Time) (status, reason string) {
	elapsed := now.Sub(lastSeen)
	switch {
	case elapsed <= r.staleAfter:
		return api.StatusHealthy, fmt.Sprintf("last heartbeat %s ago (healthy threshold %s)", truncateDuration(elapsed), r.staleAfter)
	case elapsed <= r.offlineAfter:
		return api.StatusStale, fmt.Sprintf("last heartbeat %s ago (stale threshold %s); cluster may be destroyed or network-isolated", truncateDuration(elapsed), r.staleAfter)
	default:
		return api.StatusOffline, fmt.Sprintf("last heartbeat %s ago (offline threshold %s); cluster may be destroyed or network-isolated", truncateDuration(elapsed), r.offlineAfter)
	}
}

func truncateDuration(d time.Duration) time.Duration {
	if d < time.Second {
		return d
	}
	return d.Truncate(time.Second)
}

// Upsert applies an agent heartbeat. If the cluster_uid changed, the old
// record is replaced entirely and the new record starts as healthy.
func (r *Registry) Upsert(req api.HeartbeatRequest, now time.Time) (record Record, uidChanged bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, exists := r.clusters[req.ClusterName]
	if !exists || rec.ClusterUID != req.ClusterUID {
		uidChanged = exists
		rec = &Record{
			ClusterName:  req.ClusterName,
			ClusterUID:   req.ClusterUID,
			APIServer:    req.APIServer,
			Namespace:    req.Namespace,
			Labels:       copyLabels(req.Labels),
			Summary:      req.Summary,
			Capabilities: copyStrings(req.Capabilities),
			Kubeconfig:   req.Kubeconfig,
			SSHTargets:   make(map[string]*api.SSHTarget),
			CreatedAt:    now,
		}
		r.clusters[req.ClusterName] = rec
	} else {
		// SSH-only node agents send the same cluster metadata but no
		// kubeconfig. Preserve fields they omit so they cannot erase the
		// cluster agent's record.
		if req.APIServer != "" {
			rec.APIServer = req.APIServer
		}
		if req.Namespace != "" {
			rec.Namespace = req.Namespace
		}
		if len(req.Labels) > 0 {
			rec.Labels = copyLabels(req.Labels)
		}
		if req.Summary != "" {
			rec.Summary = req.Summary
		}
		if len(req.Capabilities) > 0 {
			rec.Capabilities = copyStrings(req.Capabilities)
		}
		if req.Kubeconfig != "" {
			rec.Kubeconfig = req.Kubeconfig
		}
	}
	if len(req.SSHTargets) > 0 {
		if rec.SSHTargets == nil {
			rec.SSHTargets = make(map[string]*api.SSHTarget)
		}
		for i := range req.SSHTargets {
			target := req.SSHTargets[i]
			target.ClusterName = req.ClusterName
			target.LastSeenAt = now
			target.Status, target.StatusReason = r.statusForLocked(now, now)
			rec.SSHTargets[target.Name] = &target
			delete(r.sshTargets, target.Name)
		}
	}
	rec.LastSeenAt = now
	rec.UpdatedAt = now
	rec.Status, rec.StatusReason = r.statusForLocked(rec.LastSeenAt, now)
	r.saveLocked(now)
	out := *rec
	out.Labels = copyLabels(rec.Labels)
	out.Capabilities = copyStrings(rec.Capabilities)
	out.SSHTargets = copySSHTargets(rec.SSHTargets)
	return out, uidChanged
}

// List returns a sorted discovery snapshot with statuses computed at now.
func (r *Registry) List(now time.Time) []api.Cluster {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]api.Cluster, 0, len(r.clusters))
	for _, rec := range r.clusters {
		status, reason := r.statusForLocked(rec.LastSeenAt, now)
		out = append(out, api.Cluster{
			ClusterName:  rec.ClusterName,
			ClusterUID:   rec.ClusterUID,
			Status:       status,
			StatusReason: reason,
			LastSeenAt:   rec.LastSeenAt,
			APIServer:    rec.APIServer,
			Namespace:    rec.Namespace,
			Labels:       copyLabels(rec.Labels),
			Summary:      rec.Summary,
			Capabilities: copyStrings(rec.Capabilities),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClusterName < out[j].ClusterName })
	return out
}

// Get returns a copy of a record with its status computed at now.
func (r *Registry) Get(name string, now time.Time) (Record, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.clusters[name]
	if !ok {
		return Record{}, false
	}
	out := *rec
	out.Labels = copyLabels(rec.Labels)
	out.Capabilities = copyStrings(rec.Capabilities)
	out.SSHTargets = copySSHTargets(rec.SSHTargets)
	out.Status, out.StatusReason = r.statusForLocked(rec.LastSeenAt, now)
	return out, true
}

// HealthyNames returns the sorted names of healthy clusters at now.
func (r *Registry) HealthyNames(now time.Time) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.clusters))
	for _, rec := range r.clusters {
		if status, _ := r.statusForLocked(rec.LastSeenAt, now); status == api.StatusHealthy {
			names = append(names, rec.ClusterName)
		}
	}
	sort.Strings(names)
	return names
}

// Sweep updates stored status fields and persists transitions. Status is also
// computed on every read, so this is primarily for observability and tests.
func (r *Registry) Sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, rec := range r.clusters {
		status, reason := r.statusForLocked(rec.LastSeenAt, now)
		if status != rec.Status {
			r.logger.Printf("cluster=%s uid=%s status transition %s -> %s", rec.ClusterName, rec.ClusterUID, rec.Status, status)
			rec.Status = status
			rec.StatusReason = reason
			changed = true
		}
		// Node targets outlive the offline window so operators can reach a
		// node whose agent is down (see allow_stale). They disappear once
		// they have been silent for the retention window.
		for name, target := range rec.SSHTargets {
			if age := now.Sub(target.LastSeenAt); age > r.sshTargetRetention {
				r.logger.Printf("cluster=%s ssh_target=%s removed after retention (last seen %s ago, retention %s)",
					rec.ClusterName, name, truncateDuration(age), r.sshTargetRetention)
				delete(rec.SSHTargets, name)
				changed = true
			}
		}
	}
	for name, target := range r.sshTargets {
		if age := now.Sub(target.LastSeenAt); age > r.sshTargetRetention {
			r.logger.Printf("standalone ssh_target=%s removed after retention (last seen %s ago, retention %s)",
				name, truncateDuration(age), r.sshTargetRetention)
			delete(r.sshTargets, name)
			changed = true
		}
	}
	if changed {
		r.saveLocked(now)
	}
}

// Snapshot returns a deep-ish copy of all records, primarily for tests.
func (r *Registry) Snapshot() []Record {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Record, 0, len(r.clusters))
	for _, rec := range r.clusters {
		copyRec := *rec
		copyRec.Labels = copyLabels(rec.Labels)
		copyRec.Capabilities = copyStrings(rec.Capabilities)
		copyRec.SSHTargets = copySSHTargets(rec.SSHTargets)
		out = append(out, copyRec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClusterName < out[j].ClusterName })
	return out
}

func (r *Registry) statusForLocked(lastSeen, now time.Time) (string, string) {
	return r.StatusFor(lastSeen, now)
}

type stateFile struct {
	Version    int              `json:"version"`
	UpdatedAt  time.Time        `json:"updated_at"`
	Clusters   []*Record        `json:"clusters"`
	SSHTargets []*api.SSHTarget `json:"ssh_targets,omitempty"`
}

func (r *Registry) load() error {
	data, err := os.ReadFile(r.stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read state file: %w", err)
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("parse state file %s: %w", r.stateFile, err)
	}
	if st.Version < minStateVersion || st.Version > stateVersion {
		return fmt.Errorf("unsupported state file version %d in %s", st.Version, r.stateFile)
	}
	for _, rec := range st.Clusters {
		if rec == nil || rec.ClusterName == "" {
			continue
		}
		if rec.SSHTargets == nil {
			rec.SSHTargets = make(map[string]*api.SSHTarget)
		}
		r.clusters[rec.ClusterName] = rec
	}
	for _, target := range st.SSHTargets {
		if target == nil || target.Name == "" {
			continue
		}
		r.sshTargets[target.Name] = target
	}
	return nil
}

func (r *Registry) saveLocked(now time.Time) {
	if r.stateFile == "" {
		return
	}
	st := stateFile{
		Version:    stateVersion,
		UpdatedAt:  now,
		Clusters:   make([]*Record, 0, len(r.clusters)),
		SSHTargets: make([]*api.SSHTarget, 0, len(r.sshTargets)),
	}
	for _, rec := range r.clusters {
		st.Clusters = append(st.Clusters, rec)
	}
	sort.Slice(st.Clusters, func(i, j int) bool { return st.Clusters[i].ClusterName < st.Clusters[j].ClusterName })
	for _, target := range r.sshTargets {
		st.SSHTargets = append(st.SSHTargets, target)
	}
	sort.Slice(st.SSHTargets, func(i, j int) bool { return st.SSHTargets[i].Name < st.SSHTargets[j].Name })
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		r.logger.Printf("failed to encode state: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.stateFile), 0o700); err != nil {
		r.logger.Printf("failed to create state directory: %v", err)
		return
	}
	tmp := fmt.Sprintf("%s.tmp.%d", r.stateFile, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		r.logger.Printf("failed to write state: %v", err)
		return
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		r.logger.Printf("failed to chmod state: %v", err)
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, r.stateFile); err != nil {
		r.logger.Printf("failed to replace state: %v", err)
		_ = os.Remove(tmp)
	}
}

// UpsertSSHTargets registers or refreshes standalone (non-cluster) SSH hosts
// without creating a cluster record. It rejects names already owned by a
// registered Kubernetes cluster.
func (r *Registry) UpsertSSHTargets(targets []api.SSHTarget, now time.Time) ([]api.SSHTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i := range targets {
		name := targets[i].Name
		for _, rec := range r.clusters {
			if _, exists := rec.SSHTargets[name]; exists {
				return nil, fmt.Errorf("ssh target %q is already registered under cluster %q", name, rec.ClusterName)
			}
		}
	}
	out := make([]api.SSHTarget, 0, len(targets))
	for i := range targets {
		target := targets[i]
		target.ClusterName = ""
		target.Labels = copyLabels(target.Labels)
		target.Users = copyStrings(target.Users)
		target.LastSeenAt = now
		target.Status, target.StatusReason = r.statusForLocked(now, now)
		stored := target
		r.sshTargets[target.Name] = &stored
		out = append(out, target)
	}
	r.saveLocked(now)
	return out, nil
}

// ListSSHTargets returns a sorted discovery snapshot of every SSH target,
// combining cluster-scoped nodes and standalone hosts. Status is computed
// from each target's own last-seen time.
func (r *Registry) ListSSHTargets(now time.Time) []api.SSHTarget {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]api.SSHTarget, 0, len(r.sshTargets))
	for _, rec := range r.clusters {
		for _, target := range rec.SSHTargets {
			copyTarget := *target
			copyTarget.Labels = copyLabels(target.Labels)
			copyTarget.Users = copyStrings(target.Users)
			copyTarget.Status, copyTarget.StatusReason = r.statusForLocked(target.LastSeenAt, now)
			out = append(out, copyTarget)
		}
	}
	for _, target := range r.sshTargets {
		copyTarget := *target
		copyTarget.Labels = copyLabels(target.Labels)
		copyTarget.Users = copyStrings(target.Users)
		copyTarget.Status, copyTarget.StatusReason = r.statusForLocked(target.LastSeenAt, now)
		out = append(out, copyTarget)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetSSHTarget returns a copy of one target with status computed at now.
func (r *Registry) GetSSHTarget(name string, now time.Time) (api.SSHTarget, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if target, ok := r.sshTargets[name]; ok {
		out := *target
		out.Labels = copyLabels(target.Labels)
		out.Users = copyStrings(target.Users)
		out.Status, out.StatusReason = r.statusForLocked(target.LastSeenAt, now)
		return out, true
	}
	for _, rec := range r.clusters {
		if target, ok := rec.SSHTargets[name]; ok {
			out := *target
			out.Labels = copyLabels(target.Labels)
			out.Users = copyStrings(target.Users)
			out.Status, out.StatusReason = r.statusForLocked(target.LastSeenAt, now)
			return out, true
		}
	}
	return api.SSHTarget{}, false
}

// HealthySSHTargets returns the sorted names of healthy SSH targets at now.
func (r *Registry) HealthySSHTargets(now time.Time) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0)
	for _, rec := range r.clusters {
		for name, target := range rec.SSHTargets {
			if status, _ := r.statusForLocked(target.LastSeenAt, now); status == api.StatusHealthy {
				names = append(names, name)
			}
		}
	}
	for name, target := range r.sshTargets {
		if status, _ := r.statusForLocked(target.LastSeenAt, now); status == api.StatusHealthy {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func copySSHTargets(in map[string]*api.SSHTarget) map[string]*api.SSHTarget {
	if in == nil {
		return nil
	}
	out := make(map[string]*api.SSHTarget, len(in))
	for k, v := range in {
		copyTarget := *v
		out[k] = &copyTarget
	}
	return out
}

func copyLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
