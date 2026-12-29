// Package netguard holds request-boundary guards shared by tools and
// resources: the configurable target-host allowlist and the HTTP client IP
// used as the tool rate-limit key.
//
// The allowlist is a defense-in-depth control for client-supplied targets
// (X-Database-URI, X-Admin-Base-URL, and admin URLs derived from a client
// DSN). It is not an authentication mechanism: authentication is delegated
// to the reverse proxy / gateway in front of the server.
package netguard

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
)

// Header names carrying client-supplied targets.
const (
	HeaderDatabaseURI  = "X-Database-URI"
	HeaderAdminBaseURL = "X-Admin-Base-URL"
)

// Allowlist is an immutable set of allowed target host patterns. A nil or
// empty Allowlist allows every target, preserving the historical behavior.
//
// Each entry is either a bare host (matches every port on that host) or an
// exact host:port pair. Host comparison is case-insensitive; IPv6 literals
// must be bracketed when a port is present ("[::1]:26257") and may be
// bracketed or bare when no port is present.
type Allowlist struct {
	entries []hostEntry
}

type hostEntry struct {
	host    string
	hasPort bool
	port    string
}

// ParseAllowedHosts parses a comma-separated allowlist flag value. An empty
// or whitespace-only value returns (nil, nil), which means allow-all. Any
// malformed entry, including an empty item between commas, is an error.
func ParseAllowedHosts(raw string) (*Allowlist, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	parts := strings.Split(raw, ",")
	entries := make([]hostEntry, 0, len(parts))
	seen := make(map[hostEntry]struct{}, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			return nil, fmt.Errorf("invalid allowed host entry: empty entry in comma-separated list")
		}
		entry, err := parseHostEntry(trimmed)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[entry]; duplicate {
			continue
		}
		seen[entry] = struct{}{}
		entries = append(entries, entry)
	}
	return &Allowlist{entries: entries}, nil
}

// Len reports the number of configured entries. A nil allowlist has length 0.
func (a *Allowlist) Len() int {
	if a == nil {
		return 0
	}
	return len(a.entries)
}

// Allows reports whether host:port is permitted. A nil or empty allowlist
// allows every target. A bare-host entry matches every port; a host:port
// entry matches only that exact port. An empty port matches only bare-host
// entries (used for URLs whose scheme has no default port).
func (a *Allowlist) Allows(host, port string) bool {
	if a == nil || len(a.entries) == 0 {
		return true
	}
	normalizedHost, ok := canonicalHost(host)
	if !ok {
		return false
	}
	normalizedPort := normalizeTargetPort(port)
	for _, entry := range a.entries {
		if entry.host != normalizedHost {
			continue
		}
		if !entry.hasPort {
			return true
		}
		if normalizedPort != "" && entry.port == normalizedPort {
			return true
		}
	}
	return false
}

// ValidateDatabaseURI parses a client-supplied database DSN and checks its
// host and port against the allowlist. Client-supplied DSNs must contain an
// explicit port: lib/pq otherwise applies its own default (5432) or PGPORT,
// which may differ from db.ParseDBURL's default and bypass a host:port rule.
// IPv6 hosts must be bracketed so net/url and lib/pq agree on where the host
// ends and the port begins. Query parameters that lib/pq would use to
// override the target (host, port, hostaddr) are rejected as well. Errors
// never echo the raw DSN or its credentials.
func (a *Allowlist) ValidateDatabaseURI(rawURI string) error {
	if a == nil || len(a.entries) == 0 {
		return nil
	}
	if strings.TrimSpace(rawURI) == "" {
		return fmt.Errorf("invalid %s: empty database URI", HeaderDatabaseURI)
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return fmt.Errorf("invalid %s: malformed database URI", HeaderDatabaseURI)
	}
	if _, _, splitErr := net.SplitHostPort(u.Host); splitErr != nil || u.Port() == "" {
		return fmt.Errorf("invalid %s: an explicit port is required and IPv6 hosts must be bracketed when the host allowlist is enabled", HeaderDatabaseURI)
	}
	for key := range u.Query() {
		switch strings.ToLower(key) {
		case "host", "port", "hostaddr":
			return fmt.Errorf("invalid %s: query parameters must not override host or port", HeaderDatabaseURI)
		}
	}
	info, err := db.ParseDBURL(rawURI)
	if err != nil {
		// db.ParseDBURL sanitizes parse errors so the raw URI, including
		// any embedded password, is never part of the error chain.
		return fmt.Errorf("invalid %s: %w", HeaderDatabaseURI, err)
	}
	port := strconv.Itoa(info.Port)
	if !a.Allows(info.Host, port) {
		return fmt.Errorf("%s target %s is not allowed by the configured host allowlist",
			HeaderDatabaseURI, formatTarget(info.Host, port))
	}
	return nil
}

// ValidateAdminBaseURL checks a client-supplied admin base URL against the
// allowlist. The URL host is compared as an exact host (or host:port) entry;
// when the URL omits a port, the scheme default (80 for http, 443 for https)
// is used, so an entry such as "admin.example.com:8080" only matches URLs
// that actually address port 8080. Bare host or host:port values without a
// scheme are accepted for validation because resolveAdminBaseURL preserves
// explicit values verbatim. Errors never echo URL credentials.
func (a *Allowlist) ValidateAdminBaseURL(rawURL string) error {
	if a == nil || len(a.entries) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("invalid %s: empty admin base URL", HeaderAdminBaseURL)
	}

	// Bare host[:port] without a scheme: validate the literal target. The
	// actual HTTP request will still fail later if no scheme is supplied.
	if !strings.Contains(trimmed, "://") {
		entry, err := parseHostEntry(trimmed)
		if err != nil {
			return fmt.Errorf("invalid %s: malformed admin base URL", HeaderAdminBaseURL)
		}
		allowed := false
		if entry.hasPort {
			allowed = a.Allows(entry.host, entry.port)
		} else {
			allowed = a.allowsBareHost(entry.host)
		}
		if !allowed {
			return fmt.Errorf("%s target %s is not allowed by the configured host allowlist",
				HeaderAdminBaseURL, formatTarget(entry.host, entry.port))
		}
		return nil
	}

	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		// Do not wrap err: url.Parse may echo the raw URL (with credentials).
		return fmt.Errorf("invalid %s: malformed admin base URL", HeaderAdminBaseURL)
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if !a.Allows(host, port) {
		return fmt.Errorf("%s target %s is not allowed by the configured host allowlist",
			HeaderAdminBaseURL, formatTarget(host, port))
	}
	return nil
}

// allowsBareHost reports whether a bare-host entry (without port) matches.
// Used when a helper value lacks port information altogether.
func (a *Allowlist) allowsBareHost(host string) bool {
	if a == nil || len(a.entries) == 0 {
		return true
	}
	normalizedHost, ok := canonicalHost(host)
	if !ok {
		return false
	}
	for _, entry := range a.entries {
		if entry.host == normalizedHost && !entry.hasPort {
			return true
		}
	}
	return false
}

// parseHostEntry parses one allowlist entry or bare host[:port] helper value.
func parseHostEntry(raw string) (hostEntry, error) {
	if raw == "" {
		return hostEntry{}, fmt.Errorf("invalid allowed host entry: empty entry")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return hostEntry{}, fmt.Errorf("invalid allowed host entry: whitespace is not permitted")
	}
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "/?#@") {
		return hostEntry{}, fmt.Errorf("invalid allowed host entry: use a bare host or host:port")
	}

	var (
		host    string
		port    string
		hasPort bool
	)

	if strings.HasPrefix(raw, "[") {
		end := strings.Index(raw, "]")
		if end < 0 {
			return hostEntry{}, fmt.Errorf("invalid allowed host entry: missing closing ']'")
		}
		host = raw[1:end]
		rest := raw[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || rest == ":" {
				return hostEntry{}, fmt.Errorf("invalid allowed host entry: expected :port after ']'")
			}
			port = rest[1:]
			hasPort = true
		}
		if _, err := netip.ParseAddr(host); err != nil {
			return hostEntry{}, fmt.Errorf("invalid allowed host entry: bracketed host must be an IPv6 address")
		}
	} else if _, err := netip.ParseAddr(raw); err == nil {
		// Bare IPv4 or IPv6 literal, host-only entry.
		host = raw
	} else if idx := strings.LastIndex(raw, ":"); idx >= 0 {
		host = raw[:idx]
		port = raw[idx+1:]
		hasPort = true
		if strings.Contains(host, ":") {
			return hostEntry{}, fmt.Errorf("invalid allowed host entry: bracket IPv6 literals when specifying a port")
		}
		if host == "" {
			return hostEntry{}, fmt.Errorf("invalid allowed host entry: missing host")
		}
		if port == "" {
			return hostEntry{}, fmt.Errorf("invalid allowed host entry: missing port after ':'")
		}
	} else {
		host = raw
	}

	canonical, ok := canonicalHost(host)
	if !ok {
		return hostEntry{}, fmt.Errorf("invalid allowed host entry: invalid host")
	}

	if hasPort {
		normalizedPort, err := normalizeEntryPort(port)
		if err != nil {
			return hostEntry{}, fmt.Errorf("invalid allowed host entry: %v", err)
		}
		port = normalizedPort
	}
	return hostEntry{host: canonical, hasPort: hasPort, port: port}, nil
}

func canonicalHost(host string) (string, bool) {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "" {
		return "", false
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().String(), true
	}
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if h == "" || len(h) > 253 {
		return "", false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 {
			return "", false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return "", false
		}
	}
	return h, true
}

func normalizeEntryPort(port string) (string, error) {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("port must be an integer between 1 and 65535")
	}
	return strconv.Itoa(n), nil
}

func normalizeTargetPort(port string) string {
	port = strings.TrimSpace(port)
	if port == "" {
		return ""
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return ""
	}
	return strconv.Itoa(n)
}

func formatTarget(host, port string) string {
	if host == "" {
		return "<empty>"
	}
	if port == "" {
		return host
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return net.JoinHostPort(host, port)
	}
	return host + ":" + port
}
