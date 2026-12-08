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

const stateVersion = 1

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
	CreatedAt    time.Time         `json:"created_at"`
	UpdatedAt    time.Time         `json:"updated_at"`
}

// Registry stores cluster records in memory and optionally mirrors them to a
// JSON state file. All exported methods are safe for concurrent use.
type Registry struct {
	mu           sync.RWMutex
	clusters     map[string]*Record
	staleAfter   time.Duration
	offlineAfter time.Duration
	stateFile    string
	logger       *log.Logger
}

// NewRegistry creates an empty registry.
func NewRegistry(staleAfter, offlineAfter time.Duration, stateFile string, logger *log.Logger) (*Registry, error) {
	if staleAfter <= 0 || offlineAfter <= 0 {
		return nil, fmt.Errorf("stale-after and offline-after must be positive")
	}
	if offlineAfter <= staleAfter {
		return nil, fmt.Errorf("offline-after (%s) must be greater than stale-after (%s)", offlineAfter, staleAfter)
	}
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags|log.LUTC)
	}
	r := &Registry{
		clusters:     make(map[string]*Record),
		staleAfter:   staleAfter,
		offlineAfter: offlineAfter,
		stateFile:    stateFile,
		logger:       logger,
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
			CreatedAt:    now,
		}
		r.clusters[req.ClusterName] = rec
	} else {
		rec.APIServer = req.APIServer
		rec.Namespace = req.Namespace
		rec.Labels = copyLabels(req.Labels)
		rec.Summary = req.Summary
		rec.Capabilities = copyStrings(req.Capabilities)
		if req.Kubeconfig != "" {
			rec.Kubeconfig = req.Kubeconfig
		}
	}
	rec.LastSeenAt = now
	rec.UpdatedAt = now
	rec.Status, rec.StatusReason = r.statusForLocked(rec.LastSeenAt, now)
	r.saveLocked(now)
	return *rec, uidChanged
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
		out = append(out, copyRec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClusterName < out[j].ClusterName })
	return out
}

func (r *Registry) statusForLocked(lastSeen, now time.Time) (string, string) {
	return r.StatusFor(lastSeen, now)
}

type stateFile struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	Clusters  []*Record `json:"clusters"`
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
	if st.Version != stateVersion {
		return fmt.Errorf("unsupported state file version %d in %s", st.Version, r.stateFile)
	}
	for _, rec := range st.Clusters {
		if rec == nil || rec.ClusterName == "" {
			continue
		}
		r.clusters[rec.ClusterName] = rec
	}
	return nil
}

func (r *Registry) saveLocked(now time.Time) {
	if r.stateFile == "" {
		return
	}
	st := stateFile{
		Version:   stateVersion,
		UpdatedAt: now,
		Clusters:  make([]*Record, 0, len(r.clusters)),
	}
	for _, rec := range r.clusters {
		st.Clusters = append(st.Clusters, rec)
	}
	sort.Slice(st.Clusters, func(i, j int) bool { return st.Clusters[i].ClusterName < st.Clusters[j].ClusterName })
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
