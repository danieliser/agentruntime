package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
)

const (
	policyNetworkPrefix = "agentruntime-policy-"
	policyProxyPrefix   = "agentruntime-proxy-"
)

const (
	policySessionLabelKey     = "agentruntime.policy_session"
	policyHashLabelKey        = "agentruntime.policy_hash"
	policyDiagnosticsLabelKey = "agentruntime.egress_diagnostics"
)

type policyEnsure struct {
	once      sync.Once
	err       error
	sessionID string
}

var sha256PolicyHashPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// PolicyNetworkSpec identifies one session-private, default-deny egress
// network and its exact-host proxy policy.
type PolicyNetworkSpec struct {
	PolicyHash   string
	SessionID    string
	AllowedHosts []string
	Diagnostics  bool
}

func (s PolicyNetworkSpec) Validate() error {
	if !sha256PolicyHashPattern.MatchString(s.PolicyHash) {
		return fmt.Errorf("policy hash must be a canonical SHA-256 digest")
	}
	if !safeRuntimeSessionID(s.SessionID) {
		return fmt.Errorf("policy network session ID is unsafe")
	}
	previous := ""
	for _, host := range s.AllowedHosts {
		if !CanonicalEgressHost(host) {
			return fmt.Errorf("egress host %q is not an exact lowercase DNS host", host)
		}
		if previous != "" && host <= previous {
			return fmt.Errorf("egress hosts must be unique and sorted")
		}
		previous = host
	}
	return nil
}

// CanonicalEgressHost reports whether host is a lowercase exact DNS host with no
// scheme, port, wildcard, leading dot or IP literal. Execution policy and
// provider-permission allowlists both use this rule.
func CanonicalEgressHost(host string) bool {
	if host == "" || len(host) > 253 || host != strings.ToLower(host) || strings.ContainsAny(host, "*:/") || net.ParseIP(host) != nil {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	// inet_aton shorthands (127.1, 0x7f000001, 2852039166) end in a non-letter label.
	if top := labels[len(labels)-1]; top[0] < 'a' || top[0] > 'z' {
		return false
	}
	if _, reserved := reservedEgressNames[host]; reserved {
		return false
	}
	for _, suffix := range reservedEgressSuffixes {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	return true
}

// reservedEgressNames resolve to this host, the Docker host gateway or loopback,
// never to a public service.
var reservedEgressNames = map[string]struct{}{
	"localhost":            {},
	"host.docker.internal": {},
	"host-gateway":         {},
}

// reservedEgressSuffixes cover local, internal, metadata and reverse-lookup
// namespaces that the public proxy must never grant.
var reservedEgressSuffixes = []string{".localhost", ".local", ".internal", ".arpa"}

func (s PolicyNetworkSpec) suffix() string {
	hash := strings.TrimPrefix(s.PolicyHash, "sha256:")
	return hash[:8] + "-" + sessionIDPrefix(s.SessionID)
}

func (s PolicyNetworkSpec) NetworkName() string {
	return policyNetworkPrefix + s.suffix()
}

func (s PolicyNetworkSpec) ProxyContainerName() string {
	return policyProxyPrefix + s.suffix()
}

// providerEgressGrant is the hash-covered identity of a provider-permission
// allowlist. It records the effective proxy hosts, including provider endpoints.
type providerEgressGrant struct {
	Agent       string   `json:"agent"`
	Hosts       []string `json:"egress_allowlist"`
	Diagnostics bool     `json:"egress_diagnostics"`
}

func policyNetworkSpec(cfg SpawnConfig) (PolicyNetworkSpec, error) {
	hosts, diagnostics, ok := policyGrantHosts(cfg.Request)
	if !ok {
		return PolicyNetworkSpec{}, fmt.Errorf("egress policy is required")
	}
	hash := cfg.ExecutionPolicyHash
	if hash == "" {
		var err error
		if hash, err = policyGrantHash(cfg.Request, hosts, diagnostics); err != nil {
			return PolicyNetworkSpec{}, err
		}
	}
	spec := PolicyNetworkSpec{
		PolicyHash: hash, SessionID: cfg.SessionID, AllowedHosts: hosts, Diagnostics: diagnostics,
	}
	if err := spec.Validate(); err != nil {
		return PolicyNetworkSpec{}, err
	}
	return spec, nil
}

// privateDestinationACL lists address ranges a policy proxy must never tunnel to.
const privateDestinationACL = "0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16 224.0.0.0/4 ::1/128 fc00::/7 fe80::/10"

// RenderPolicyProxyConfig builds a non-logging CONNECT-only Squid policy.
// Exact host tokens deliberately omit Squid's leading-dot subdomain syntax.
func RenderPolicyProxyConfig(hosts []string, diagnosticMode ...bool) (string, error) {
	canonical := append([]string(nil), hosts...)
	sort.Strings(canonical)
	spec := PolicyNetworkSpec{
		PolicyHash:   "sha256:" + strings.Repeat("0", 64),
		SessionID:    "config-render",
		AllowedHosts: canonical,
	}
	if err := spec.Validate(); err != nil {
		return "", err
	}
	var builder strings.Builder
	builder.WriteString("http_port 3128\n")
	if len(diagnosticMode) > 0 && diagnosticMode[0] {
		builder.WriteString("logformat agentd_egress %ts.%03tu\\t%>rd\n")
		builder.WriteString("access_log stdio:/var/log/squid/agentd-egress.log agentd_egress\n")
	} else {
		builder.WriteString("access_log none\n")
	}
	builder.WriteString("cache_log /dev/null\ncache_store_log none\nlogfile_rotate 0\n")
	builder.WriteString("cache deny all\ncache_dir null /tmp\n")
	builder.WriteString("acl SSL_ports port 443\nacl CONNECT method CONNECT\n")
	builder.WriteString("http_access deny !CONNECT\nhttp_access deny CONNECT !SSL_ports\n")
	// Private, loopback, link-local and reserved destinations are refused before
	// any allow rule. An allowlisted public-looking name that resolves inward must
	// not tunnel to the Docker bridge, the host gateway or the LAN.
	builder.WriteString("acl private_dst dst " + privateDestinationACL + "\n")
	builder.WriteString("http_access deny CONNECT private_dst\n")
	for index, host := range canonical {
		fmt.Fprintf(&builder, "acl allowed_host_%d dstdomain %s\n", index, host)
		fmt.Fprintf(&builder, "http_access allow CONNECT allowed_host_%d\n", index)
	}
	builder.WriteString("http_access deny all\n")
	return builder.String(), nil
}

func (m *NetworkManager) writePolicyProxyConfig(spec PolicyNetworkSpec) (string, error) {
	config, err := RenderPolicyProxyConfig(spec.AllowedHosts, spec.Diagnostics)
	if err != nil {
		return "", err
	}
	root := m.DataDir
	if root == "" {
		root = os.TempDir()
	}
	dir := filepath.Join(root, "network-policies", strings.TrimPrefix(spec.PolicyHash, "sha256:"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create policy proxy config directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("harden policy proxy config directory: %w", err)
	}
	path := filepath.Join(dir, "squid.conf")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		return "", fmt.Errorf("write policy proxy config: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("harden policy proxy config: %w", err)
	}
	return path, nil
}

// policyGrantHosts returns the exact proxy allowlist and diagnostics opt-in for
// the one egress grant a request carries. ok is false when the request needs no
// policy network. An execution policy lists its own provider endpoints; a
// provider-permission allowlist has the selected agent's endpoints added here.
func policyGrantHosts(request *apischema.SessionRequest) (hosts []string, diagnostics bool, ok bool) {
	if request == nil {
		return nil, false, false
	}
	if request.ExecutionPolicy != nil {
		return sortedUniqueHosts(request.ExecutionPolicy.EgressAllowlist), request.ExecutionPolicy.EgressDiagnostics, true
	}
	permissions := request.ProviderPermissions
	if permissions == nil || len(permissions.EgressAllowlist) == 0 {
		return nil, false, false
	}
	combined := append(append([]string(nil), apischema.ProviderEgressEndpoints[request.Agent]...), permissions.EgressAllowlist...)
	return sortedUniqueHosts(combined), permissions.EgressDiagnostics, true
}

// policyGrantHash digests the canonical grant identity used when the caller
// supplied no execution-policy hash.
func policyGrantHash(request *apischema.SessionRequest, hosts []string, diagnostics bool) (string, error) {
	var identity any = request.ExecutionPolicy
	if request.ExecutionPolicy == nil {
		identity = providerEgressGrant{Agent: request.Agent, Hosts: hosts, Diagnostics: diagnostics}
	}
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode egress policy: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

// EgressGrant is the effective egress contract for one session request.
type EgressGrant struct {
	Hosts       []string
	Diagnostics bool
	Hash        string
}

// EgressGrantFor returns the effective egress contract for a request. ok is
// false when the request carries no egress grant.
func EgressGrantFor(request *apischema.SessionRequest) (EgressGrant, bool, error) {
	hosts, diagnostics, ok := policyGrantHosts(request)
	if !ok {
		return EgressGrant{}, false, nil
	}
	hash, err := policyGrantHash(request, hosts, diagnostics)
	if err != nil {
		return EgressGrant{}, false, err
	}
	return EgressGrant{Hosts: hosts, Diagnostics: diagnostics, Hash: hash}, true, nil
}

// PolicyNetworkRequired reports whether a session must join its hash-scoped
// policy network. Callers cannot select the network; the grant alone decides.
func PolicyNetworkRequired(request *apischema.SessionRequest) bool {
	_, _, ok := policyGrantHosts(request)
	return ok
}

func sortedUniqueHosts(hosts []string) []string {
	seen := make(map[string]struct{}, len(hosts))
	result := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if _, duplicate := seen[host]; duplicate {
			continue
		}
		seen[host] = struct{}{}
		result = append(result, host)
	}
	sort.Strings(result)
	return result
}

func (m *NetworkManager) EnsurePolicyProxy(ctx context.Context, spec PolicyNetworkSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	key := spec.ProxyContainerName()
	value, _ := m.policyEnsures.LoadOrStore(key, &policyEnsure{sessionID: spec.SessionID})
	ensure := value.(*policyEnsure)
	ensure.once.Do(func() {
		ensure.err = m.ensurePolicyProxyOnce(ctx, spec)
	})
	if ensure.err != nil {
		m.policyEnsures.Delete(key)
	}
	return ensure.err
}

func (m *NetworkManager) ensurePolicyProxyOnce(ctx context.Context, spec PolicyNetworkSpec) error {
	if err := m.EnsureNetwork(ctx); err != nil {
		return err
	}
	if !dockerNetworkExists(ctx, m.dockerHost(), spec.NetworkName()) {
		if _, err := dockerOutputHost(ctx, m.dockerHost(),
			"network", "create", "--driver", "bridge", "--internal",
			"--label", policySessionLabelKey+"="+spec.SessionID,
			"--label", policyHashLabelKey+"="+spec.PolicyHash,
			spec.NetworkName(),
		); err != nil && !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("create policy network %q: %w", spec.NetworkName(), err)
		}
	}

	configPath, err := m.writePolicyProxyConfig(spec)
	if err != nil {
		return err
	}
	proxyName := spec.ProxyContainerName()
	running, inspectErr := dockerInspectRunningHost(ctx, m.dockerHost(), proxyName)
	if inspectErr == nil && running {
		return m.preparePolicyProxy(ctx, spec)
	}
	if inspectErr == nil {
		if err := dockerRemoveContainerHost(ctx, m.dockerHost(), proxyName); err != nil {
			return err
		}
	} else if !dockerObjectMissing(inspectErr) {
		return fmt.Errorf("inspect policy proxy %q: %w", proxyName, inspectErr)
	}
	if _, err := dockerOutputHost(ctx, m.dockerHost(),
		"run", "-d", "--name", proxyName,
		"--network", m.networkName(),
		"--read-only",
		"--tmpfs", "/run:rw,nosuid,nodev,size=1m",
		"--tmpfs", "/var/log/squid:rw,nosuid,nodev,size=1m,mode=1777",
		"--tmpfs", "/var/spool/squid:rw,nosuid,nodev,size=8m",
		"--log-driver", "none",
		"--label", policySessionLabelKey+"="+spec.SessionID,
		"--label", policyHashLabelKey+"="+spec.PolicyHash,
		"--label", policyDiagnosticsLabelKey+"="+strconv.FormatBool(spec.Diagnostics && m.DiagnosticDir != ""),
		"--volume", configPath+":"+"/etc/squid/squid.conf:ro",
		m.proxyImage(),
	); err != nil {
		if !strings.Contains(err.Error(), "already in use") {
			return fmt.Errorf("start policy proxy %q: %w", proxyName, err)
		}
	}
	return m.preparePolicyProxy(ctx, spec)
}

func (m *NetworkManager) preparePolicyProxy(ctx context.Context, spec PolicyNetworkSpec) error {
	_, err := dockerOutputHost(ctx, m.dockerHost(), "network", "connect", "--alias", dockerProxyContainerName, spec.NetworkName(), spec.ProxyContainerName())
	if err != nil && !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "already connected") {
		return fmt.Errorf("connect policy proxy to session network: %w", err)
	}
	return m.waitForNamedProxyReady(ctx, spec.ProxyContainerName())
}

func (m *NetworkManager) ReleasePolicySession(ctx context.Context, sessionID string) error {
	if !safeRuntimeSessionID(sessionID) {
		return fmt.Errorf("release policy session: unsafe session ID")
	}
	m.forgetPolicyEnsures(sessionID)
	return m.cleanupPolicyNetworks(ctx, sessionID)
}

// forgetPolicyEnsures drops cached ensure results for one session. Otherwise a
// later spawn with the same session ID would skip recreating its network and proxy.
func (m *NetworkManager) forgetPolicyEnsures(sessionID string) {
	m.policyEnsures.Range(func(key, value any) bool {
		if ensure, ok := value.(*policyEnsure); ok && ensure.sessionID == sessionID {
			m.policyEnsures.Delete(key)
		}
		return true
	})
}

func (m *NetworkManager) cleanupPolicyNetworks(ctx context.Context, sessionID string) error {
	filter := "label=" + policySessionLabelKey
	if sessionID != "" {
		filter += "=" + sessionID
	}
	var errs []error
	containers, err := dockerOutputHost(ctx, m.dockerHost(), "ps", "-aq", "--no-trunc", "--filter", filter)
	if err != nil && !dockerObjectMissing(err) {
		errs = append(errs, fmt.Errorf("list policy proxies: %w", err))
	} else {
		for _, containerID := range strings.Fields(containers) {
			if sessionID != "" {
				diagnostic, inspectErr := dockerOutputHost(ctx, m.dockerHost(), "inspect", "--format", "{{ index .Config.Labels \""+policyDiagnosticsLabelKey+"\" }}", containerID)
				if inspectErr != nil && !dockerObjectMissing(inspectErr) {
					errs = append(errs, fmt.Errorf("inspect policy proxy diagnostics %q: %w", containerID, inspectErr))
				} else if strings.TrimSpace(diagnostic) == "true" {
					logs, logsErr := m.policyProxyLogs(ctx, containerID)
					if logsErr != nil {
						errs = append(errs, fmt.Errorf("read policy proxy diagnostics %q: %w", containerID, logsErr))
					} else if _, writeErr := m.writePolicyEgressDiagnostics(sessionID, logs); writeErr != nil {
						errs = append(errs, writeErr)
					}
				}
			}
			if _, removeErr := dockerOutputHost(ctx, m.dockerHost(), "rm", "-f", containerID); removeErr != nil && !dockerObjectMissing(removeErr) {
				errs = append(errs, fmt.Errorf("remove policy proxy %q: %w", containerID, removeErr))
			}
		}
	}
	networks, err := dockerOutputHost(ctx, m.dockerHost(), "network", "ls", "-q", "--filter", filter)
	if err != nil && !dockerObjectMissing(err) {
		errs = append(errs, fmt.Errorf("list policy networks: %w", err))
	} else {
		for _, networkID := range strings.Fields(networks) {
			if _, removeErr := dockerOutputHost(ctx, m.dockerHost(), "network", "rm", networkID); removeErr != nil && !dockerObjectMissing(removeErr) {
				errs = append(errs, fmt.Errorf("remove policy network %q: %w", networkID, removeErr))
			}
		}
	}
	return errors.Join(errs...)
}

type policyEgressDiagnosticRecord struct {
	Timestamp   string `json:"timestamp"`
	ConnectHost string `json:"connect_host"`
}

// writePolicyEgressDiagnostics accepts only Squid's deliberately minimal
// timestamp/CONNECT-host format and drops every other proxy/container line.
func (m *NetworkManager) writePolicyEgressDiagnostics(sessionID, raw string) (string, error) {
	if m == nil || m.DiagnosticDir == "" {
		return "", nil
	}
	if !safeRuntimeSessionID(sessionID) {
		return "", fmt.Errorf("write policy egress diagnostics: unsafe session ID")
	}
	if err := os.MkdirAll(m.DiagnosticDir, 0o700); err != nil {
		return "", fmt.Errorf("create policy diagnostic directory: %w", err)
	}
	if err := os.Chmod(m.DiagnosticDir, 0o700); err != nil {
		return "", fmt.Errorf("harden policy diagnostic directory: %w", err)
	}
	path := filepath.Join(m.DiagnosticDir, sessionID+".egress.ndjson")
	temporary, err := os.CreateTemp(m.DiagnosticDir, ".egress-*")
	if err != nil {
		return "", fmt.Errorf("create policy diagnostic file: %w", err)
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		_ = temporary.Close()
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return "", fmt.Errorf("harden policy diagnostic file: %w", err)
	}
	encoder := json.NewEncoder(temporary)
	if err := encodePolicyEgressDiagnosticRecords(encoder, parsePolicyEgressDiagnosticRecords(raw)); err != nil {
		return "", fmt.Errorf("encode policy diagnostic record: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		return "", fmt.Errorf("sync policy diagnostic file: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close policy diagnostic file: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return "", fmt.Errorf("publish policy diagnostic file: %w", err)
	}
	committed = true
	return path, nil
}

func parseSquidDiagnosticTimestamp(raw string) (string, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || len(parts[1]) != 3 {
		return "", false
	}
	seconds, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return "", false
	}
	milliseconds, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || milliseconds < 0 || milliseconds > 999 {
		return "", false
	}
	return time.Unix(seconds, milliseconds*int64(time.Millisecond)).UTC().Format(time.RFC3339Nano), true
}
