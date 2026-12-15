package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/dinoallo/sagax/internal/api"
	"github.com/dinoallo/sagax/internal/sshca"
)

// DefaultSSHHostKeyFile is the usual OpenSSH host key location on a node.
const DefaultSSHHostKeyFile = "/etc/ssh/ssh_host_ed25519_key.pub"

// SSHHost describes one SSH target reported by an agent. Empty fields are
// filled from the standard SSH_* environment variables, which lets both the
// Helm DaemonSet and standalone VM agents configure a host without a JSON file.
type SSHHost struct {
	Name        string            `json:"name,omitempty"`
	Group       string            `json:"group,omitempty"`
	Host        string            `json:"host,omitempty"`
	Port        int               `json:"port,omitempty"`
	Users       []string          `json:"users,omitempty"`
	HostKeyFile string            `json:"host_key_file,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	NodeName    string            `json:"node_name,omitempty"`
}

type sshResolveOptions struct {
	ClusterName   string
	HostGroup     string
	BrokerURL     string
	Interface     string
	AutoHostIP    bool
	DefaultLabels map[string]string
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

// resolve turns a configured host into a cluster-scoped heartbeat target,
// applying environment defaults. A missing host key is not fatal: the target
// is still discoverable, and the broker refuses to sign until a key is reported.
func (h SSHHost) resolve(clusterName string) (api.SSHTarget, error) {
	return h.resolveWithOptions(sshResolveOptions{ClusterName: clusterName})
}

func (h SSHHost) resolveWithOptions(opts sshResolveOptions) (api.SSHTarget, error) {
	clusterName := strings.TrimSpace(opts.ClusterName)
	node := strings.TrimSpace(h.NodeName)
	if node == "" {
		node = envString("SSH_NODE_NAME", envString("NODE_NAME", ""))
	}
	if node == "" {
		if host, err := os.Hostname(); err == nil {
			node = strings.TrimSpace(host)
		}
	}
	group := strings.TrimSpace(h.Group)
	if group == "" && clusterName == "" {
		group = strings.TrimSpace(opts.HostGroup)
	}
	name := strings.TrimSpace(h.Name)
	if name == "" {
		if node == "" {
			return api.SSHTarget{}, errors.New("ssh target requires a name or node name")
		}
		switch {
		case clusterName != "":
			name = clusterName + "/" + node
		case group != "":
			name = group + "/" + node
		default:
			name = node
		}
	}
	if clusterName != "" {
		if !strings.HasPrefix(name, clusterName+"/") {
			return api.SSHTarget{}, fmt.Errorf("ssh target %q must be prefixed with cluster name %q", name, clusterName)
		}
	} else if strings.Contains(name, "/") {
		prefix, suffix, _ := strings.Cut(name, "/")
		if prefix == "" || suffix == "" || strings.Contains(suffix, "/") {
			return api.SSHTarget{}, fmt.Errorf("ssh target %q must be <node> or <group>/<node>", name)
		}
		if group == "" {
			group = prefix
		} else if group != prefix {
			return api.SSHTarget{}, fmt.Errorf("ssh target %q does not match host group %q", name, group)
		}
		if node == "" {
			node = suffix
		}
	}
	if strings.ContainsAny(name, " \t\r\n") {
		return api.SSHTarget{}, fmt.Errorf("ssh target name %q contains whitespace", name)
	}
	host := strings.TrimSpace(h.Host)
	if host == "" {
		host = envString("SSH_HOST", envString("STATUS_HOST_IP", envString("NODE_IP", "")))
	}
	if strings.EqualFold(host, "auto") || (host == "" && opts.AutoHostIP) {
		iface := strings.TrimSpace(opts.Interface)
		if iface == "" {
			iface = envString("SSH_INTERFACE", "")
		}
		detected, err := detectHostIP(opts.BrokerURL, iface)
		if err != nil {
			return api.SSHTarget{}, fmt.Errorf("ssh target %q: detect host IP: %w", name, err)
		}
		host = detected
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
	labels := mergeLabels(opts.DefaultLabels, h.Labels)
	return api.SSHTarget{
		Name:        name,
		ClusterName: clusterName,
		Group:       group,
		NodeName:    node,
		Host:        host,
		Port:        port,
		Users:       users,
		HostKey:     hostKey,
		Labels:      labels,
	}, nil
}

func resolveSSHHosts(clusterName string, hosts []SSHHost, logger interface{ Printf(string, ...any) }) []api.SSHTarget {
	return resolveSSHHostsWithOptions(sshResolveOptions{ClusterName: clusterName}, hosts, logger)
}

func resolveSSHHostsWithOptions(opts sshResolveOptions, hosts []SSHHost, logger interface{ Printf(string, ...any) }) []api.SSHTarget {
	targets := make([]api.SSHTarget, 0, len(hosts))
	for _, host := range hosts {
		target, err := host.resolveWithOptions(opts)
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

// defaultStandaloneSubject computes a sensible CSR CommonName for standalone
// agent enrollment (for example "pve/vm-101" or the local hostname).
func defaultStandaloneSubject(cfg Config) string {
	node := envString("SSH_NODE_NAME", envString("NODE_NAME", ""))
	if node == "" {
		if host, err := os.Hostname(); err == nil {
			node = strings.TrimSpace(host)
		}
	}
	if len(cfg.SSHHosts) == 1 {
		if n := strings.TrimSpace(cfg.SSHHosts[0].Name); n != "" {
			return n
		}
		if n := strings.TrimSpace(cfg.SSHHosts[0].NodeName); n != "" {
			node = n
		}
	}
	group := strings.TrimSpace(cfg.HostGroup)
	if group != "" && node != "" {
		return group + "/" + node
	}
	if node != "" {
		return node
	}
	return "sagax-agent"
}

// detectHostIP finds the host IP address used to reach brokerURL (or on a
// specific network interface when ifaceName is set).
func detectHostIP(brokerURL, ifaceName string) (string, error) {
	if ifaceName != "" {
		iface, err := net.InterfaceByName(ifaceName)
		if err != nil {
			return "", fmt.Errorf("lookup interface %q: %w", ifaceName, err)
		}
		ip, err := firstInterfaceIP(iface)
		if err != nil {
			return "", fmt.Errorf("interface %q: %w", ifaceName, err)
		}
		return ip, nil
	}
	if ip, ok := outboundIPForURL(brokerURL); ok {
		return ip, nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var fallbackV6 string
	for i := range ifaces {
		iface := &ifaces[i]
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip := extractIP(addr)
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			if v4 := ip.To4(); v4 != nil {
				return v4.String(), nil
			}
			if fallbackV6 == "" && ip.IsGlobalUnicast() {
				fallbackV6 = ip.String()
			}
		}
	}
	if fallbackV6 != "" {
		return fallbackV6, nil
	}
	return "", errors.New("no non-loopback IP address found; set SSH_HOST explicitly")
}

func outboundIPForURL(rawURL string) (string, bool) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", false
	}
	host := u.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		port := "443"
		if strings.EqualFold(u.Scheme, "http") {
			port = "80"
		}
		host = net.JoinHostPort(host, port)
	}
	conn, err := net.Dial("udp", host)
	if err != nil {
		return "", false
	}
	defer func() { _ = conn.Close() }()
	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || udpAddr.IP == nil {
		return "", false
	}
	if udpAddr.IP.IsLoopback() {
		// Allow loopback only if the broker itself is on loopback (e.g. local tests).
		destHost, _, _ := net.SplitHostPort(host)
		if destIP := net.ParseIP(destHost); destIP == nil || !destIP.IsLoopback() {
			if !strings.EqualFold(destHost, "localhost") {
				return "", false
			}
		}
	}
	return udpAddr.IP.String(), true
}

func firstInterfaceIP(iface *net.Interface) (string, error) {
	addrs, err := iface.Addrs()
	if err != nil {
		return "", err
	}
	var fallbackV6 string
	for _, addr := range addrs {
		ip := extractIP(addr)
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), nil
		}
		if fallbackV6 == "" && ip.IsGlobalUnicast() {
			fallbackV6 = ip.String()
		}
	}
	if fallbackV6 != "" {
		return fallbackV6, nil
	}
	return "", errors.New("no usable IP address")
}

func extractIP(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	default:
		return nil
	}
}

func mergeLabels(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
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
