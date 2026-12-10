package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/sshca"
)

// DefaultSSHHostKeyFile is the usual OpenSSH host key location on a node.
const DefaultSSHHostKeyFile = "/etc/ssh/ssh_host_ed25519_key.pub"

// SSHHost describes one SSH target reported by an agent. Empty fields are
// filled from the standard SSH_* environment variables, which lets the Helm
// DaemonSet configure a node without a JSON file.
type SSHHost struct {
	Name        string            `json:"name,omitempty"`
	Host        string            `json:"host,omitempty"`
	Port        int               `json:"port,omitempty"`
	Users       []string          `json:"users,omitempty"`
	HostKeyFile string            `json:"host_key_file,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	NodeName    string            `json:"node_name,omitempty"`
}

// ParseSSHHosts accepts either a JSON array or a path to a file containing
// one. An empty value means no targets.
func ParseSSHHosts(value string) ([]SSHHost, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	data := []byte(value)
	if !strings.HasPrefix(value, "[") {
		var err error
		data, err = os.ReadFile(value)
		if err != nil {
			return nil, fmt.Errorf("read SSH hosts file: %w", err)
		}
	}
	var hosts []SSHHost
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&hosts); err != nil {
		return nil, fmt.Errorf("parse SSH hosts: %w", err)
	}
	return hosts, nil
}

// resolve turns a configured host into a heartbeat target, applying
// environment defaults. A missing host key is not fatal: the target is still
// discoverable, and the broker refuses to sign until a key is reported.
func (h SSHHost) resolve(clusterName string) (api.SSHTarget, error) {
	node := strings.TrimSpace(h.NodeName)
	if node == "" {
		node = envString("SSH_NODE_NAME", envString("NODE_NAME", ""))
	}
	if node == "" {
		if host, err := os.Hostname(); err == nil {
			node = host
		}
	}
	name := strings.TrimSpace(h.Name)
	if name == "" {
		if node == "" {
			return api.SSHTarget{}, errors.New("ssh target requires a name or node name")
		}
		name = clusterName + "/" + node
	}
	host := strings.TrimSpace(h.Host)
	if host == "" {
		host = envString("SSH_HOST", envString("STATUS_HOST_IP", envString("NODE_IP", "")))
	}
	if !strings.HasPrefix(name, clusterName+"/") {
		return api.SSHTarget{}, fmt.Errorf("ssh target %q must be prefixed with cluster name %q", name, clusterName)
	}
	if strings.ContainsAny(name, " \t\r\n") {
		return api.SSHTarget{}, fmt.Errorf("ssh target name %q contains whitespace", name)
	}
	if host == "" {
		return api.SSHTarget{}, fmt.Errorf("ssh target %q: host is required", name)
	}
	port := h.Port
	if port == 0 {
		port = envInt("SSH_PORT", 22)
	}
	users := append([]string(nil), h.Users...)
	if len(users) == 0 {
		users = parseCommaList(envString("SSH_USERS", "root"))
	}
	hostKeyFile := strings.TrimSpace(h.HostKeyFile)
	if hostKeyFile == "" {
		hostKeyFile = envString("SSH_HOST_KEY_FILE", DefaultSSHHostKeyFile)
	}
	hostKey := ""
	if data, err := os.ReadFile(hostKeyFile); err == nil {
		if _, normalized, err := sshca.ParseHostKey(string(data)); err == nil {
			hostKey = normalized
		}
	}
	return api.SSHTarget{
		Name:        name,
		ClusterName: clusterName,
		NodeName:    node,
		Host:        host,
		Port:        port,
		Users:       users,
		HostKey:     hostKey,
		Labels:      h.Labels,
	}, nil
}

func resolveSSHHosts(clusterName string, hosts []SSHHost, logger interface{ Printf(string, ...any) }) []api.SSHTarget {
	targets := make([]api.SSHTarget, 0, len(hosts))
	for _, host := range hosts {
		target, err := host.resolve(clusterName)
		if err != nil {
			logger.Printf("warning: skip SSH target: %v", err)
			continue
		}
		if target.HostKey == "" {
			logger.Printf("warning: SSH target %s has no host key; SSH signing will stay unavailable", target.Name)
		}
		targets = append(targets, target)
	}
	return targets
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func parseCommaList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
