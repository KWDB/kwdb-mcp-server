package target

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	defaultSQLPort          = 26257
	defaultAdminPort        = 8080
	maxConnectTimeoutSecond = 30
	maxCredentialsFileSize  = 1 << 20
	maxPolicyFileSize       = 4 << 20
	maxJSONDepth            = 32
)

// ---------------------------------------------------------------------------
// Host canonicalization and the allowed-db-hosts list
// ---------------------------------------------------------------------------

// canonicalHost normalizes a DNS name or IP literal for policy comparison:
// lower-case DNS labels with any trailing dot removed, and canonical IP text
// (IPv4-mapped IPv6 unmapped, IPv6 zones rejected).
func canonicalHost(host string) (string, bool) {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "" {
		return "", false
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		if ip.Zone() != "" {
			return "", false
		}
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

// parseStrictPort accepts only ASCII decimal digits and returns a canonical
// port in 1..65535.
func parseStrictPort(raw string) (int, bool) {
	if raw == "" || len(raw) > 5 {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// hostAllowlist is an immutable set of allowed target host patterns. A nil
// allowlist allows every target. Entries are either a bare host (any port) or
// an exact host:port pair, matching the historical --allowed-db-hosts syntax.
type hostAllowlist struct {
	entries []hostEntry
}

type hostEntry struct {
	host    string
	hasPort bool
	port    string
}

func parseAllowedDBHosts(raw string) (*hostAllowlist, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	entries := make([]hostEntry, 0, len(parts))
	seen := make(map[hostEntry]struct{}, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			return nil, errors.New("empty entry in allowed-db-hosts list")
		}
		entry, err := parseHostEntry(trimmed)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		entries = append(entries, entry)
	}
	return &hostAllowlist{entries: entries}, nil
}

func (a *hostAllowlist) Len() int {
	if a == nil {
		return 0
	}
	return len(a.entries)
}

func (a *hostAllowlist) Allows(host, port string) bool {
	if a == nil || len(a.entries) == 0 {
		return true
	}
	normalizedHost, ok := canonicalHost(host)
	if !ok {
		return false
	}
	portNum, ok := parseStrictPort(strings.TrimSpace(port))
	if !ok {
		return false
	}
	normalizedPort := strconv.Itoa(portNum)
	for _, entry := range a.entries {
		if entry.host != normalizedHost {
			continue
		}
		if !entry.hasPort || entry.port == normalizedPort {
			return true
		}
	}
	return false
}

func parseHostEntry(raw string) (hostEntry, error) {
	if raw == "" {
		return hostEntry{}, errors.New("empty allowed host entry")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return hostEntry{}, errors.New("whitespace is not permitted in an allowed host entry")
	}
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "/?#@") {
		return hostEntry{}, errors.New("allowed hosts must be bare host or host:port values")
	}

	var (
		host    string
		port    string
		hasPort bool
	)

	if strings.HasPrefix(raw, "[") {
		end := strings.Index(raw, "]")
		if end < 0 {
			return hostEntry{}, errors.New("missing closing ']' in allowed host entry")
		}
		host = raw[1:end]
		rest := raw[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || rest == ":" {
				return hostEntry{}, errors.New("expected :port after ']' in allowed host entry")
			}
			port = rest[1:]
			hasPort = true
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return hostEntry{}, errors.New("bracketed host in allowed host entry must be an IPv6 address")
		}
	} else if _, err := netip.ParseAddr(raw); err == nil {
		host = raw
	} else if idx := strings.LastIndex(raw, ":"); idx >= 0 {
		host = raw[:idx]
		port = raw[idx+1:]
		hasPort = true
		if strings.Contains(host, ":") {
			return hostEntry{}, errors.New("bracket IPv6 literals when specifying a port in allowed host entries")
		}
		if host == "" {
			return hostEntry{}, errors.New("missing host in allowed host entry")
		}
		if port == "" {
			return hostEntry{}, errors.New("missing port after ':' in allowed host entry")
		}
	} else {
		host = raw
	}

	canonical, ok := canonicalHost(host)
	if !ok {
		return hostEntry{}, errors.New("invalid host in allowed host entry")
	}
	if hasPort {
		portNum, ok := parseStrictPort(port)
		if !ok {
			return hostEntry{}, errors.New("port in allowed host entry must be an integer between 1 and 65535")
		}
		port = strconv.Itoa(portNum)
	}
	return hostEntry{host: canonical, hasPort: hasPort, port: port}, nil
}

// ---------------------------------------------------------------------------
// SQL DSN parsing and normalization
// ---------------------------------------------------------------------------

type parsedDSN struct {
	user           string
	password       string
	hasPassword    bool
	host           string
	port           int
	database       string
	sslmode        string
	connectTimeout string
	sslrootcert    string
	sslcert        string
	sslkey         string
}

// parseDSN validates a postgresql:// URI and returns its canonical components.
// In request (dynamic) mode the URI must carry an explicit port, may only use
// sslmode and connect_timeout, and may only use verify-full or disable as
// sslmode. In fixed mode the historical default port 26257 and the fixed
// connection parameters (including certificate paths) are preserved.
func parseDSN(raw string, dynamic bool) (*parsedDSN, error) {
	if raw == "" {
		return nil, errors.New("empty database URI")
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n") {
		return nil, errors.New("database URI must not contain unescaped whitespace")
	}
	if strings.ContainsAny(raw, "#") {
		return nil, errors.New("database URI must not contain a fragment")
	}
	if strings.ContainsRune(raw, 0) {
		return nil, errors.New("database URI contains a control character")
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Never wrap url.Error: it embeds the raw input, which may contain a
		// password.
		return nil, errors.New("malformed database URI")
	}
	if u.Scheme != "postgresql" {
		return nil, errors.New("database URI must start with postgresql://")
	}
	if u.Opaque != "" {
		return nil, errors.New("malformed database URI")
	}
	if u.Host == "" {
		return nil, errors.New("database URI is missing a host")
	}
	if strings.Contains(u.Host, "@") {
		return nil, errors.New("database URI has malformed authority")
	}
	if err := rejectUnencodedAt(raw); err != nil {
		return nil, err
	}
	if u.User == nil {
		return nil, errors.New("database URI is missing a user")
	}
	user := u.User.Username()
	if user == "" {
		return nil, errors.New("database URI is missing a user")
	}
	password, passwordSet := u.User.Password()
	if passwordSet && password == "" {
		// An empty password segment means "no password"; normalize it
		// away so the rebuilt URI cannot be confused with a real credential.
		passwordSet = false
	}

	if err := checkDSNAuthority(u.Host); err != nil {
		return nil, err
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("database URI is missing a host")
	}
	canonical, ok := canonicalHost(host)
	if !ok {
		return nil, errors.New("database URI has an invalid host")
	}

	portStr := u.Port()
	var port int
	if portStr == "" {
		if strings.HasSuffix(u.Host, ":") {
			return nil, errors.New("database URI has an empty port")
		}
		if dynamic {
			return nil, errors.New("a database URI requires an explicit port")
		}
		port = defaultSQLPort
	} else {
		port, ok = parseStrictPort(portStr)
		if !ok {
			return nil, errors.New("database URI has an invalid port")
		}
	}

	if len(u.Path) < 2 {
		return nil, errors.New("database URI is missing a database name")
	}
	database := u.Path[1:]
	if database == "" {
		return nil, errors.New("database URI is missing a database name")
	}
	if dynamic && strings.Contains(database, "/") {
		return nil, errors.New("database URI must contain a single database name")
	}

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("database URI contains malformed query parameters")
	}

	out := &parsedDSN{
		user:        user,
		password:    password,
		hasPassword: passwordSet,
		host:        canonical,
		port:        port,
		database:    database,
	}

	for key, values := range query {
		if len(values) != 1 {
			return nil, errors.New("database URI contains a duplicate query parameter")
		}
		value := values[0]
		switch key {
		case "sslmode":
			switch value {
			case "verify-full":
				out.sslmode = value
			case "disable":
				// Whether disable is acceptable is a policy decision made
				// during Resolve; the value itself is syntactically valid.
				out.sslmode = value
			case "require", "verify-ca":
				if dynamic {
					return nil, errors.New("request-mode database URIs do not accept sslmode " + value + "; use sslmode=verify-full")
				}
				out.sslmode = value
			default:
				if dynamic {
					return nil, errors.New("request-mode database URIs accept only sslmode=verify-full, or disable when explicitly approved")
				}
				return nil, errors.New("fixed database URI has an unsupported sslmode value")
			}
		case "connect_timeout":
			n, ok := parseStrictPort(value)
			if !ok || n > maxConnectTimeoutSecond {
				return nil, fmt.Errorf("connect_timeout must be an integer between 1 and %d seconds", maxConnectTimeoutSecond)
			}
			out.connectTimeout = strconv.Itoa(n)
		case "sslcert", "sslkey", "sslrootcert":
			if dynamic {
				return nil, errors.New("request-mode database URIs do not accept client certificate or CA path parameters")
			}
			if value == "" {
				return nil, errors.New("fixed database URI has an empty connection parameter value")
			}
			switch key {
			case "sslcert":
				out.sslcert = value
			case "sslkey":
				out.sslkey = value
			case "sslrootcert":
				out.sslrootcert = value
			}
		default:
			return nil, errors.New("database URI contains an unsupported connection parameter")
		}
	}

	if dynamic && out.sslmode == "" {
		out.sslmode = "verify-full"
	}
	return out, nil
}

// checkDSNAuthority enforces bracketed IPv6 literals in the DSN authority, as
// required for request-mode targets. url.Parse is lenient about hosts that
// contain several colons, so this is checked explicitly before Hostname/Port
// are used.
func checkDSNAuthority(authority string) error {
	if strings.HasPrefix(authority, "[") {
		end := strings.Index(authority, "]")
		if end < 0 {
			return errors.New("database URI has a missing closing bracket")
		}
		addr, err := netip.ParseAddr(authority[1:end])
		if err != nil || !addr.Is6() {
			return errors.New("bracketed host in database URI must be an IPv6 address")
		}
		rest := authority[end+1:]
		if rest != "" && (!strings.HasPrefix(rest, ":") || len(rest) == 1) {
			return errors.New("database URI has an invalid port")
		}
		return nil
	}
	if strings.ContainsAny(authority, "[]") {
		return errors.New("database URI has an invalid host")
	}
	if strings.Count(authority, ":") > 1 {
		return errors.New("IPv6 hosts in database URIs must be bracketed")
	}
	if addr, err := netip.ParseAddr(authority); err == nil && addr.Is6() {
		return errors.New("IPv6 hosts in database URIs must be bracketed")
	}
	return nil
}

// rejectUnencodedAt rejects an unencoded '@' inside the userinfo segment. The
// standard library accepts such input by splitting at the last '@'; rejecting
// it avoids silently mangling a password.
func rejectUnencodedAt(raw string) error {
	schemeEnd := strings.Index(raw, "://")
	if schemeEnd < 0 {
		return nil
	}
	rest := raw[schemeEnd+3:]
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return nil
	}
	if strings.Contains(rest[:at], "@") {
		return errors.New("database URI contains an unencoded '@' in the userinfo; URL-encode it as %40")
	}
	return nil
}

// build renders the normalized URI. For request-mode targets, operator policy
// may inject the approved SQL CA, client certificate and client key paths;
// request input can never supply those paths itself.
func (d *parsedDSN) build(rule *policyRule) string {
	hostPort := net.JoinHostPort(d.host, strconv.Itoa(d.port))
	var userinfo *url.Userinfo
	if d.hasPassword {
		userinfo = url.UserPassword(d.user, d.password)
	} else {
		userinfo = url.User(d.user)
	}

	rootCert, certFile, keyFile := d.sslrootcert, d.sslcert, d.sslkey
	if rule != nil {
		if rule.SQLCAFile != "" {
			rootCert = rule.SQLCAFile
		}
		if rule.SQLCertFile != "" {
			certFile = rule.SQLCertFile
			keyFile = rule.SQLKeyFile
		}
	}

	query := url.Values{}
	if d.sslmode != "" {
		query.Set("sslmode", d.sslmode)
	}
	if d.connectTimeout != "" {
		query.Set("connect_timeout", d.connectTimeout)
	}
	if rootCert != "" {
		query.Set("sslrootcert", rootCert)
	}
	if certFile != "" {
		query.Set("sslcert", certFile)
	}
	if keyFile != "" {
		query.Set("sslkey", keyFile)
	}

	normalized := &url.URL{
		Scheme:   "postgresql",
		User:     userinfo,
		Host:     hostPort,
		Path:     "/" + d.database,
		RawQuery: query.Encode(),
	}
	return normalized.String()
}

// ---------------------------------------------------------------------------
// Admin base URL origins
// ---------------------------------------------------------------------------

type origin struct {
	scheme string // "http" or "https"
	host   string // canonical host
	port   int
}

func defaultPortForScheme(scheme string) int {
	if scheme == "http" {
		return 80
	}
	return 443
}

// String renders the origin without a default port (e.g. https://host:8443 or
// https://host), with IPv6 literals bracketed.
func (o origin) String() string {
	if o.port == defaultPortForScheme(o.scheme) {
		if strings.Contains(o.host, ":") {
			return o.scheme + "://[" + o.host + "]"
		}
		return o.scheme + "://" + o.host
	}
	return o.scheme + "://" + net.JoinHostPort(o.host, strconv.Itoa(o.port))
}

// key renders the canonical comparison form with an explicit port.
func (o origin) key() string {
	return o.scheme + "://" + net.JoinHostPort(o.host, strconv.Itoa(o.port))
}

// parseAdminOrigin accepts only an absolute HTTP(S) origin: no userinfo, no
// query/fragment, and an empty path or "/". Error text never includes the raw
// input (which could carry userinfo).
func parseAdminOrigin(raw string) (origin, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return origin{}, errors.New("empty admin base URL")
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return origin{}, errors.New("admin base URL contains whitespace or control characters")
		}
	}
	idx := strings.Index(s, "://")
	if idx <= 0 {
		return origin{}, errors.New("admin base URL must be an absolute HTTP(S) origin")
	}
	scheme := strings.ToLower(s[:idx])
	if scheme != "http" && scheme != "https" {
		return origin{}, errors.New("admin base URL scheme must be http or https")
	}
	rest := s[idx+3:]
	authority := rest
	if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
		authority = rest[:cut]
		tail := rest[cut:]
		if strings.ContainsAny(tail, "?#") || tail != "/" {
			return origin{}, errors.New("admin base URL must not contain a path, query or fragment")
		}
	}
	if authority == "" {
		return origin{}, errors.New("admin base URL is missing a host")
	}
	if strings.Contains(authority, "@") {
		return origin{}, errors.New("admin base URL must not contain userinfo")
	}
	host, portStr, err := splitOriginAuthority(authority)
	if err != nil {
		return origin{}, err
	}
	canonical, ok := canonicalHost(host)
	if !ok {
		return origin{}, errors.New("admin base URL has an invalid host")
	}
	port := defaultPortForScheme(scheme)
	if portStr != "" {
		port, ok = parseStrictPort(portStr)
		if !ok {
			return origin{}, errors.New("admin base URL has an invalid port")
		}
	}
	return origin{scheme: scheme, host: canonical, port: port}, nil
}

func splitOriginAuthority(authority string) (host, port string, err error) {
	if strings.HasPrefix(authority, "[") {
		end := strings.Index(authority, "]")
		if end < 0 {
			return "", "", errors.New("admin base URL has a missing closing bracket")
		}
		host = authority[1:end]
		rest := authority[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || len(rest) == 1 {
				return "", "", errors.New("admin base URL has an invalid port")
			}
			port = rest[1:]
		}
		addr, parseErr := netip.ParseAddr(host)
		if parseErr != nil || !addr.Is6() {
			return "", "", errors.New("bracketed host in admin base URL must be an IPv6 address")
		}
		return host, port, nil
	}
	if strings.ContainsAny(authority, "[]") {
		return "", "", errors.New("admin base URL has an invalid host")
	}
	if strings.Count(authority, ":") > 1 {
		return "", "", errors.New("IPv6 hosts in admin base URLs must be bracketed")
	}
	if i := strings.Index(authority, ":"); i >= 0 {
		host = authority[:i]
		port = authority[i+1:]
		if host == "" || port == "" {
			return "", "", errors.New("admin base URL has an invalid host or port")
		}
		return host, port, nil
	}
	return authority, "", nil
}

// ---------------------------------------------------------------------------
// Strict JSON helpers
// ---------------------------------------------------------------------------

// decodeStrictJSON decodes a single UTF-8 JSON value, rejecting duplicate
// object keys, invalid UTF-8, excessive nesting and trailing content. Error
// messages identify structural problems only; they never quote the input.
func decodeStrictJSON(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("content is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	value, err := decodeStrictValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, errors.New("malformed JSON")
		}
		_ = tok
		return nil, errors.New("unexpected trailing content after JSON value")
	}
	return value, nil
}

func decodeStrictValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, errors.New("JSON nesting is too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("malformed JSON")
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, errors.New("malformed JSON")
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("malformed JSON object key")
			}
			if _, dup := obj[key]; dup {
				return nil, fmt.Errorf("duplicate JSON object key %q", key)
			}
			value, err := decodeStrictValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = value
		}
		end, err := dec.Token()
		if err != nil {
			return nil, errors.New("malformed JSON")
		}
		if end != json.Delim('}') {
			return nil, errors.New("malformed JSON object")
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			value, err := decodeStrictValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, value)
		}
		end, err := dec.Token()
		if err != nil {
			return nil, errors.New("malformed JSON")
		}
		if end != json.Delim(']') {
			return nil, errors.New("malformed JSON array")
		}
		return arr, nil
	default:
		return nil, errors.New("malformed JSON")
	}
}

// ---------------------------------------------------------------------------
// Static target policy file
// ---------------------------------------------------------------------------

type policyRule struct {
	index            int
	SQLKey           string
	SQLHost          string
	SQLPort          string
	originList       []origin
	allowedOrigins   map[string]origin
	AllowInsecureSQL bool
	AllowPlainAdmin  bool
	SQLCAFile        string
	AdminCA          *x509.CertPool
	SQLCertFile      string
	SQLKeyFile       string
	SQLUser          string
	mtls             bool
}

func (r *policyRule) adminAllowed(o origin) bool {
	if r == nil || r.allowedOrigins == nil {
		return false
	}
	_, ok := r.allowedOrigins[o.key()]
	return ok
}

type policyFile struct {
	byKey map[string]*policyRule
	list  []*policyRule
}

func loadPolicyFile(path string) (*policyFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("unable to read target policy file")
	}
	if len(data) > maxPolicyFileSize {
		return nil, errors.New("target policy file is too large")
	}
	root, err := decodeStrictJSON(data)
	if err != nil {
		return nil, fmt.Errorf("invalid target policy file: %v", err)
	}
	items, ok := root.([]any)
	if !ok {
		return nil, errors.New("invalid target policy file: top-level value must be a JSON array")
	}

	file := &policyFile{
		byKey: make(map[string]*policyRule, len(items)),
		list:  make([]*policyRule, 0, len(items)),
	}
	mtlsRules := 0
	for i, item := range items {
		index := i + 1
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid target policy entry %d: must be a JSON object", index)
		}
		rule, err := parsePolicyRule(obj, index)
		if err != nil {
			return nil, err
		}
		if _, dup := file.byKey[rule.SQLKey]; dup {
			return nil, fmt.Errorf("invalid target policy entry %d: duplicate sql target", index)
		}
		file.byKey[rule.SQLKey] = rule
		file.list = append(file.list, rule)
		if rule.mtls {
			mtlsRules++
		}
	}
	if mtlsRules > 0 && len(file.list) != 1 {
		return nil, errors.New("invalid target policy: a policy with SQL client certificate settings must contain exactly one rule")
	}
	return file, nil
}

func parsePolicyRule(obj map[string]any, index int) (*policyRule, error) {
	known := map[string]bool{
		"sql":              true,
		"adminOrigins":     true,
		"sqlCAFile":        true,
		"adminCAFile":      true,
		"allowInsecureSQL": true,
		"allowPlainAdmin":  true,
		"sqlCertFile":      true,
		"sqlKeyFile":       true,
		"sqlUser":          true,
	}
	for key := range obj {
		if !known[key] {
			return nil, fmt.Errorf("invalid target policy entry %d: unknown field %q", index, key)
		}
	}

	sqlRaw, ok := obj["sql"]
	if !ok {
		return nil, fmt.Errorf("invalid target policy entry %d: missing required field \"sql\"", index)
	}
	sqlText, ok := sqlRaw.(string)
	if !ok {
		return nil, fmt.Errorf("invalid target policy entry %d: field \"sql\" must be a string", index)
	}
	sqlHost, sqlPort, sqlKey, err := parseSQLTargetKey(sqlText)
	if err != nil {
		return nil, fmt.Errorf("invalid target policy entry %d: %v", index, err)
	}

	originsRaw, ok := obj["adminOrigins"]
	if !ok {
		return nil, fmt.Errorf("invalid target policy entry %d: missing required field \"adminOrigins\"", index)
	}
	originItems, ok := originsRaw.([]any)
	if !ok {
		return nil, fmt.Errorf("invalid target policy entry %d: field \"adminOrigins\" must be an array of strings", index)
	}

	rule := &policyRule{
		index:          index,
		SQLKey:         sqlKey,
		SQLHost:        sqlHost,
		SQLPort:        sqlPort,
		allowedOrigins: make(map[string]origin, len(originItems)),
	}

	if v, ok := obj["allowInsecureSQL"]; ok {
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("invalid target policy entry %d: field \"allowInsecureSQL\" must be a boolean", index)
		}
		rule.AllowInsecureSQL = b
	}
	if v, ok := obj["allowPlainAdmin"]; ok {
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("invalid target policy entry %d: field \"allowPlainAdmin\" must be a boolean", index)
		}
		rule.AllowPlainAdmin = b
	}

	var fieldErr error
	readOptionalPath := func(name string) string {
		v, ok := obj[name]
		if !ok {
			return ""
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" || strings.ContainsRune(s, 0) {
			if fieldErr == nil {
				fieldErr = fmt.Errorf("invalid target policy entry %d: field %q must be a non-empty path string", index, name)
			}
			return ""
		}
		return s
	}

	rule.SQLCAFile = readOptionalPath("sqlCAFile")
	adminCAFile := readOptionalPath("adminCAFile")
	rule.SQLCertFile = readOptionalPath("sqlCertFile")
	rule.SQLKeyFile = readOptionalPath("sqlKeyFile")
	rule.SQLUser = readOptionalPath("sqlUser")
	if fieldErr != nil {
		return nil, fieldErr
	}

	certParts := 0
	for _, present := range []bool{rule.SQLCertFile != "", rule.SQLKeyFile != "", rule.SQLUser != ""} {
		if present {
			certParts++
		}
	}
	if certParts != 0 && certParts != 3 {
		return nil, fmt.Errorf("invalid target policy entry %d: sqlCertFile, sqlKeyFile and sqlUser must be provided together", index)
	}
	if certParts == 3 {
		rule.mtls = true
		if rule.AllowInsecureSQL {
			return nil, fmt.Errorf("invalid target policy entry %d: a SQL client certificate target must enforce sslmode=verify-full and cannot set allowInsecureSQL", index)
		}
	}

	for _, item := range originItems {
		text, ok := item.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("invalid target policy entry %d: adminOrigins must contain non-empty strings", index)
		}
		o, err := parseAdminOrigin(text)
		if err != nil {
			return nil, fmt.Errorf("invalid target policy entry %d: adminOrigins contains an invalid origin: %v", index, err)
		}
		if o.scheme == "http" && !rule.AllowPlainAdmin {
			return nil, fmt.Errorf("invalid target policy entry %d: a plain HTTP admin origin requires allowPlainAdmin=true", index)
		}
		if _, dup := rule.allowedOrigins[o.key()]; dup {
			continue
		}
		rule.allowedOrigins[o.key()] = o
		rule.originList = append(rule.originList, o)
	}

	if rule.SQLCAFile != "" {
		if _, err := loadCertPool(rule.SQLCAFile); err != nil {
			return nil, fmt.Errorf("invalid target policy entry %d: invalid sqlCAFile: %v", index, err)
		}
	}
	if adminCAFile != "" {
		pool, err := loadCertPool(adminCAFile)
		if err != nil {
			return nil, fmt.Errorf("invalid target policy entry %d: invalid adminCAFile: %v", index, err)
		}
		rule.AdminCA = pool
	}
	if rule.mtls {
		if _, err := tls.LoadX509KeyPair(rule.SQLCertFile, rule.SQLKeyFile); err != nil {
			return nil, fmt.Errorf("invalid target policy entry %d: sqlCertFile and sqlKeyFile are not a valid certificate/key pair", index)
		}
	}
	return rule, nil
}

// parseSQLTargetKey validates an exact, non-wildcard SQL host:port key used in
// a static policy rule.
func parseSQLTargetKey(raw string) (host, port, key string, err error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", "", "", errors.New("field \"sql\" must be a non-empty host:port value")
	}
	if strings.ContainsAny(raw, " \t\r\n/?#@*\\") {
		return "", "", "", errors.New("field \"sql\" must be an exact host:port without a scheme, path or wildcard")
	}
	h, p, splitErr := net.SplitHostPort(raw)
	if splitErr != nil || h == "" || p == "" {
		return "", "", "", errors.New("field \"sql\" must be an exact host:port value")
	}
	canonical, ok := canonicalHost(h)
	if !ok {
		return "", "", "", errors.New("field \"sql\" has an invalid host")
	}
	portNum, ok := parseStrictPort(p)
	if !ok {
		return "", "", "", errors.New("field \"sql\" has an invalid port")
	}
	portText := strconv.Itoa(portNum)
	return canonical, portText, net.JoinHostPort(canonical, portText), nil
}

// ---------------------------------------------------------------------------
// PEM CA files and admin credentials JSON
// ---------------------------------------------------------------------------

// loadCertPool reads a PEM trust bundle containing only certificates. It
// rejects empty bundles, non-certificate PEM blocks, invalid certificates and
// data outside certificate blocks.
func loadCertPool(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("unable to read CA file")
	}
	if len(data) > maxCredentialsFileSize {
		return nil, errors.New("CA file is too large")
	}
	pool := x509.NewCertPool()
	count := 0
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, errors.New("CA file contains a PEM block that is not a certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("CA file contains an invalid certificate")
		}
		pool.AddCert(cert)
		count++
	}
	if count == 0 {
		return nil, errors.New("CA file contains no valid PEM certificate")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("CA file contains data outside PEM certificate blocks")
	}
	return pool, nil
}

// loadAdminCredentials reads the fixed-mode admin credentials file: a UTF-8
// JSON object with exactly the non-empty string fields "username" and
// "password". Duplicate keys, unknown keys, wrong types, empty values
// and trailing content are rejected. Error messages never include file
// contents.
func loadAdminCredentials(path string) (string, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", errors.New("unable to read admin credentials file")
	}
	if len(data) > maxCredentialsFileSize {
		return "", "", errors.New("admin credentials file is too large")
	}
	const generic = "invalid admin credentials file: must be a UTF-8 JSON object with required non-empty string fields \"username\" and \"password\" and no duplicate or unknown fields"
	root, err := decodeStrictJSON(data)
	if err != nil {
		return "", "", errors.New(generic)
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return "", "", errors.New(generic)
	}
	if len(obj) != 2 {
		return "", "", errors.New(generic)
	}
	for key := range obj {
		if key != "username" && key != "password" {
			return "", "", errors.New(generic)
		}
	}
	usernameRaw, uok := obj["username"]
	passwordRaw, pok := obj["password"]
	username, uok2 := usernameRaw.(string)
	password, pok2 := passwordRaw.(string)
	if !uok || !pok || !uok2 || !pok2 || strings.TrimSpace(username) == "" || strings.TrimSpace(password) == "" {
		return "", "", errors.New(generic)
	}
	return username, password, nil
}
