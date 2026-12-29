package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
)

// Limits enforced by the network entry guard. They are deliberately enforced
// before the request reaches the MCP dispatcher; the dispatch path still owns
// its own tool-level budgets and timeouts.
const (
	// guardMaxHeaderBytes caps the total size of the request line and headers.
	guardMaxHeaderBytes = 64 << 10
	// guardMaxRequestBodyBytes caps the buffered JSON-RPC request body.
	guardMaxRequestBodyBytes = 4 << 20
	// guardMaxConcurrentRequests caps requests (including long-lived SSE
	// streams) that are inside the protected handler at the same time.
	guardMaxConcurrentRequests = 64
	// guardMinTokenLength is the shortest encoded form of 32 random bytes
	// (43 characters for unpadded base64url). A token that is too short is
	// rejected at startup instead of silently accepting weak material.
	guardMinTokenLength = 43
	// guardMaxTokenLength bounds the allocation and header size for a token.
	guardMaxTokenLength = 4096
	// guardMaxTokenFileBytes leaves room for one trailing newline.
	guardMaxTokenFileBytes = guardMaxTokenLength + 2
)

// ServiceIdentityID is the single internal service identity attached to every
// authenticated network request. It is an internal value only; the original
// Authorization header is removed before the request reaches the dispatcher.
const ServiceIdentityID = "kwdb-mcp-service"

type serviceIdentityKey struct{}

// ServiceIdentityFromContext returns the authenticated service identity stored
// by the entry guard, or "" when the context did not pass through the guard.
func ServiceIdentityFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if identity, ok := ctx.Value(serviceIdentityKey{}).(string); ok {
		return identity
	}
	return ""
}

// guardHostRule is one explicit Host allowlist entry. An empty port matches
// the host on any port.
type guardHostRule struct {
	host string
	port string
}

// guardHostMatcher matches a normalized Host header against explicit rules or,
// when listening on loopback without explicit rules, against localhost and
// loopback IP literals.
type guardHostMatcher struct {
	rules           []guardHostRule
	defaultLoopback bool
}

func (m guardHostMatcher) allows(host, port string) bool {
	for _, rule := range m.rules {
		if rule.host == host && (rule.port == "" || rule.port == port) {
			return true
		}
	}
	if !m.defaultLoopback {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// newGuard validates the network entry configuration and returns a middleware
// that enforces, in order: response no-store, header/body/concurrency limits,
// Host and Origin checks, CORS preflight, Bearer authentication, removal of the
// Authorization header, and attachment of the internal service identity and
// direct peer IP to the request context. Target headers (X-Database-URI and
// X-Admin-Base-URL) are left for the target middleware.
//
// The token and all configuration are fixed at construction time. Rotating a
// token or changing the allowlists requires constructing a new listener.
func newGuard(addr string, opts HTTPOptions) (func(http.Handler) http.Handler, error) {
	loopback, err := guardIsLoopbackListenAddr(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid HTTP listen address %q: %w", addr, err)
	}
	if err := opts.TLS.Validate(); err != nil {
		return nil, fmt.Errorf("invalid HTTP TLS configuration: %w", err)
	}
	if !loopback && !opts.TLS.Enabled() {
		return nil, fmt.Errorf("HTTP listener %q is not a loopback address; configure both --tls-cert and --tls-key", addr)
	}

	allowedOrigins, err := normalizeOrigins(opts.AllowedOrigins)
	if err != nil {
		return nil, fmt.Errorf("invalid allowed origins: %w", err)
	}
	originSet := make(map[string]struct{}, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		originSet[origin] = struct{}{}
	}

	hostRules, err := guardParseAllowedHosts(opts.AllowedHosts)
	if err != nil {
		return nil, fmt.Errorf("invalid allowed hosts: %w", err)
	}
	if !loopback && len(hostRules) == 0 {
		return nil, fmt.Errorf("HTTP listener %q is not a loopback address; configure --allowed-hosts with the exact Host names clients will use", addr)
	}
	hostMatcher := guardHostMatcher{rules: hostRules}
	if len(hostRules) == 0 {
		// guard only reaches this branch for a loopback listener: a
		// non-loopback listener without explicit hosts was rejected above.
		hostMatcher.defaultLoopback = true
	}

	tokenHash, err := guardLoadToken(opts.AuthTokenFile)
	if err != nil {
		return nil, err
	}

	// One semaphore per constructed guard, shared by every request handled by
	// that listener. Preflight and unauthenticated requests never hold it.
	semaphore := make(chan struct{}, guardMaxConcurrentRequests)

	return func(next http.Handler) http.Handler {
		if next == nil {
			next = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
			})
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writer := &guardNoStoreWriter{ResponseWriter: w}
			// Set the header before any branch can write, including the
			// implicit 200 written when a handler returns without writing.
			writer.commitHeaders()

			if guardRequestHeaderBytes(r) > guardMaxHeaderBytes {
				http.Error(writer, http.StatusText(http.StatusRequestHeaderFieldsTooLarge), http.StatusRequestHeaderFieldsTooLarge)
				return
			}

			host, port, err := guardParseRequestHost(r.Host)
			if err != nil || !hostMatcher.allows(host, port) {
				http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}

			origins := r.Header.Values("Origin")
			if len(origins) > 1 {
				http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			if len(origins) == 1 {
				origin := strings.TrimSpace(origins[0])
				normalizedOrigin, err := normalizeOrigin(origin)
				if err != nil {
					http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
					return
				}
				if _, ok := originSet[normalizedOrigin]; !ok {
					http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
					return
				}
				// Echo the approved request origin (never "*") so browser
				// clients can read both successful and error responses.
				writer.corsOrigin = origin
				writer.Header().Set("Access-Control-Allow-Origin", origin)
				guardAddVary(writer.Header(), "Origin")
			}

			if len(origins) == 1 && r.Method == http.MethodOptions && len(r.Header.Values("Access-Control-Request-Method")) > 0 {
				guardWritePreflight(writer, r)
				return
			}

			// Authenticate before reading or buffering the request body.
			if !guardAuthorizationMatches(r, tokenHash) {
				writer.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(writer, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
				return
			}
			// The raw credential must not reach MCP handlers, SDK logging, or
			// target execution. Only the internal identity below is passed on.
			r.Header.Del("Authorization")

			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			default:
				writer.Header().Set("Retry-After", "1")
				http.Error(writer, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
				return
			}

			if r.ContentLength > guardMaxRequestBodyBytes {
				http.Error(writer, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
				return
			}
			if r.Body != nil {
				body, err := io.ReadAll(io.LimitReader(r.Body, guardMaxRequestBodyBytes+1))
				_ = r.Body.Close()
				if err != nil {
					http.Error(writer, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
					return
				}
				if len(body) > guardMaxRequestBodyBytes {
					http.Error(writer, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				r.ContentLength = int64(len(body))
			}

			ctx := netguard.WithClientIP(r.Context(), netguard.ClientIPFromRemoteAddr(r.RemoteAddr))
			ctx = context.WithValue(ctx, serviceIdentityKey{}, ServiceIdentityID)
			r = r.WithContext(ctx)
			next.ServeHTTP(writer, r)
			// Commit headers if the handler returned without writing so an
			// implicit 200 cannot carry CORS headers added after our earlier
			// commit (for example an SDK wildcard default).
			if !writer.committed {
				writer.WriteHeader(http.StatusOK)
			}
		})
	}, nil
}

// guardNoStoreWriter forces Cache-Control: no-store and the guard's CORS
// decision at the moment headers are committed. Resetting them in WriteHeader
// and Write defeats SDK handlers that overwrite the headers (for example with
// "no-cache" or a wildcard origin on an SSE stream) after the guard has set
// them. Flush and Unwrap preserve streaming behavior.
type guardNoStoreWriter struct {
	http.ResponseWriter
	// corsOrigin is the approved request Origin, or "" when the request had
	// no Origin header. It is set once the Origin check succeeds.
	corsOrigin string
	// committed records that header-writing has begun on the wrapped writer.
	committed bool
}

func (w *guardNoStoreWriter) commitHeaders() {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	if w.corsOrigin == "" {
		// No approved Origin: remove every CORS response header a handler may
		// have added, including an SDK wildcard default on an SSE stream.
		for key := range header {
			if strings.HasPrefix(http.CanonicalHeaderKey(key), "Access-Control-") {
				delete(header, key)
			}
		}
		return
	}
	// An approved Origin is echoed exactly; a wildcard or different value set
	// by a downstream handler is overwritten.
	header.Set("Access-Control-Allow-Origin", w.corsOrigin)
	header.Del("Access-Control-Allow-Credentials")
	guardAddVary(header, "Origin")
}

func (w *guardNoStoreWriter) WriteHeader(statusCode int) {
	w.commitHeaders()
	w.committed = true
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *guardNoStoreWriter) Write(p []byte) (int, error) {
	w.commitHeaders()
	w.committed = true
	return w.ResponseWriter.Write(p)
}

// Flush implements http.Flusher for SSE handlers that type-assert the
// ResponseWriter. Some transports flush before the first body write, so the
// cache and CORS headers are committed before flushing as well.
func (w *guardNoStoreWriter) Flush() {
	w.commitHeaders()
	w.committed = true
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController discover interfaces implemented by the
// wrapped writer, such as http.Flusher.
func (w *guardNoStoreWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func guardRequestHeaderBytes(r *http.Request) int {
	total := len(r.Method) + len(r.RequestURI) + len(r.Proto) + len(r.Host) + 32
	for name, values := range r.Header {
		for _, value := range values {
			total += len(name) + len(value) + 4
		}
	}
	return total
}

func guardAddVary(header http.Header, value string) {
	for _, existing := range header.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}

var guardCORSMethods = map[string]struct{}{
	http.MethodGet:    {},
	http.MethodPost:   {},
	http.MethodDelete: {},
}

// guardCORSHeaderAllowed lists the request headers a browser preflight may
// ask for: MCP standard headers, the two per-request target headers, and the
// Bearer/Content-Type headers needed to call the endpoints.
func guardCORSHeaderAllowed(lowerName string) bool {
	switch lowerName {
	case "accept", "authorization", "content-type", "last-event-id",
		"mcp-method", "mcp-name", "mcp-protocol-version", "mcp-session-id",
		"x-database-uri", "x-admin-base-url":
		return true
	}
	return strings.HasPrefix(lowerName, "mcp-param-") && len(lowerName) > len("mcp-param-")
}

func guardIsHeaderToken(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '!' || c == '#' || c == '$' || c == '%' || c == '&' || c == '\'' ||
			c == '*' || c == '+' || c == '-' || c == '.' || c == '^' || c == '_' ||
			c == '`' || c == '|' || c == '~':
		default:
			return false
		}
	}
	return true
}

// guardWritePreflight answers a standard CORS preflight without executing MCP
// or creating a session. Origin was already validated and echoed by the caller.
func guardWritePreflight(w http.ResponseWriter, r *http.Request) {
	methods := r.Header.Values("Access-Control-Request-Method")
	if len(methods) != 1 {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	method := strings.ToUpper(strings.TrimSpace(methods[0]))
	if _, ok := guardCORSMethods[method]; !ok {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	seenHeaders := make(map[string]struct{})
	allowHeaders := make([]string, 0, 4)
	for _, line := range r.Header.Values("Access-Control-Request-Headers") {
		for _, raw := range strings.Split(line, ",") {
			name := strings.TrimSpace(raw)
			if !guardIsHeaderToken(name) {
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			lower := strings.ToLower(name)
			if !guardCORSHeaderAllowed(lower) {
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			if _, ok := seenHeaders[lower]; ok {
				continue
			}
			seenHeaders[lower] = struct{}{}
			allowHeaders = append(allowHeaders, name)
		}
	}

	w.Header().Set("Access-Control-Allow-Methods", method)
	if len(allowHeaders) > 0 {
		w.Header().Set("Access-Control-Allow-Headers", strings.Join(allowHeaders, ", "))
	}
	w.WriteHeader(http.StatusNoContent)
}

func guardAuthorizationMatches(r *http.Request, expectedHash [32]byte) bool {
	const schemePrefix = "Bearer "

	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	header := values[0]
	if len(header) <= len(schemePrefix) || !strings.EqualFold(header[:len(schemePrefix)], schemePrefix) {
		return false
	}
	presented := header[len(schemePrefix):]
	sum := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(sum[:], expectedHash[:]) == 1
}

func guardIsBearerTokenChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '-', '.', '_', '~', '+', '/':
		return true
	}
	return false
}

// guardParseToken accepts one line of printable RFC 6750 bearer material,
// stripping a single trailing newline (LF or CRLF). It never echoes the token
// in an error.
func guardParseToken(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("token file is empty")
	}
	if raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
	}
	if len(raw) == 0 {
		return "", errors.New("token file is empty")
	}
	if len(raw) < guardMinTokenLength {
		return "", fmt.Errorf("token is too short: at least %d printable characters are required", guardMinTokenLength)
	}
	if len(raw) > guardMaxTokenLength {
		return "", fmt.Errorf("token is too long: at most %d characters are allowed", guardMaxTokenLength)
	}
	token := string(raw)
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c == '=' {
			// Padding is only valid at the end of the token.
			for j := i; j < len(token); j++ {
				if token[j] != '=' {
					return "", errors.New("token must be a single line of printable RFC 6750 bearer characters")
				}
			}
			break
		}
		if !guardIsBearerTokenChar(c) {
			return "", errors.New("token must be a single line of printable RFC 6750 bearer characters")
		}
	}
	return token, nil
}

func guardLoadToken(path string) ([32]byte, error) {
	var zero [32]byte
	if strings.TrimSpace(path) == "" {
		return zero, errors.New("HTTP auth token file is required; configure --auth-token-file")
	}
	file, err := os.Open(path)
	if err != nil {
		return zero, fmt.Errorf("cannot open HTTP auth token file: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return zero, fmt.Errorf("cannot stat HTTP auth token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return zero, errors.New("HTTP auth token file must be a regular file")
	}
	// 0400/0600 or the read-only group variants used by mounted Secrets.
	// Reject world-accessible files, group-write, and executable bits.
	perm := info.Mode().Perm()
	if perm&0o400 == 0 || perm&^0o640 != 0 {
		return zero, fmt.Errorf("HTTP auth token file permissions must be 0400, 0440, 0600, or 0640, got %04o", perm)
	}

	raw, err := io.ReadAll(io.LimitReader(file, guardMaxTokenFileBytes+1))
	if err != nil {
		return zero, errors.New("cannot read HTTP auth token file")
	}
	if len(raw) > guardMaxTokenFileBytes {
		return zero, errors.New("HTTP auth token file is too large")
	}
	token, err := guardParseToken(raw)
	if err != nil {
		return zero, fmt.Errorf("invalid HTTP auth token file: %w", err)
	}
	return sha256.Sum256([]byte(token)), nil
}

func guardNormalizePort(raw string, allowZero bool) (string, error) {
	if raw == "" {
		return "", errors.New("port is empty")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return "", errors.New("port must be numeric")
		}
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 0 || port > 65535 {
		return "", errors.New("port must be between 0 and 65535")
	}
	if port == 0 && !allowZero {
		return "", errors.New("port must be between 1 and 65535")
	}
	return strconv.Itoa(port), nil
}

// guardNormalizeHost canonicalizes a hostname or IP literal used in a Host
// allowlist entry. IP literals are unmapped and rendered canonically; DNS-style
// names are lowercased. Wildcards, zones, schemes, and paths are rejected by
// the callers before this helper runs.
func guardNormalizeHost(host string) (string, error) {
	if host == "" {
		return "", errors.New("host is empty")
	}
	if strings.ContainsAny(host, " \t\r\n/\\?#@[]\"'<>,") {
		return "", errors.New("host contains invalid characters")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", errors.New("host must not contain an IPv6 zone")
		}
		return ip.Unmap().String(), nil
	}
	host = strings.ToLower(host)
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return "", errors.New("host is empty or too long")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return "", errors.New("host contains an empty or oversized label")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return "", errors.New("host contains invalid characters")
		}
	}
	return host, nil
}

// guardParseAllowedHosts parses exact Host allowlist entries. Each entry is a
// host or host:port; IPv6 literals may be bare ("::1") or bracketed ("[::1]").
func guardParseAllowedHosts(entries []string) ([]guardHostRule, error) {
	rules := make([]guardHostRule, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			return nil, errors.New("allowed hosts contain an empty entry")
		}
		if strings.Contains(trimmed, "*") {
			return nil, errors.New("allowed hosts must be exact names without wildcards")
		}
		if strings.Contains(trimmed, "://") {
			return nil, errors.New("allowed hosts must not include a URL scheme")
		}
		host, port, err := guardSplitHostPortEntry(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed host entry %q: %w", trimmed, err)
		}
		normalized, err := guardNormalizeHost(host)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed host entry %q: %w", trimmed, err)
		}
		if port != "" {
			port, err = guardNormalizePort(port, false)
			if err != nil {
				return nil, fmt.Errorf("invalid allowed host entry %q: %w", trimmed, err)
			}
		}
		key := normalized + "\x00" + port
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		rules = append(rules, guardHostRule{host: normalized, port: port})
	}
	return rules, nil
}

// guardSplitHostPortEntry splits "host", "host:port", "[v6]", or "[v6]:port"
// without requiring a port. It rejects bare IPv6 addresses with a trailing
// port; those must use brackets.
func guardSplitHostPortEntry(entry string) (host, port string, err error) {
	if strings.ContainsAny(entry, " \t\r\n/\\?#@\"'<>,") {
		return "", "", errors.New("entry contains invalid characters")
	}
	// A bare IP literal (including "::1") has no port.
	if ip, parseErr := netip.ParseAddr(entry); parseErr == nil {
		if ip.Zone() != "" {
			return "", "", errors.New("entry must not contain an IPv6 zone")
		}
		return entry, "", nil
	}
	if strings.HasPrefix(entry, "[") {
		if strings.HasSuffix(entry, "]") {
			return entry[1 : len(entry)-1], "", nil
		}
		host, port, err := net.SplitHostPort(entry)
		if err != nil {
			return "", "", errors.New("malformed bracketed IPv6 entry")
		}
		if port == "" {
			return "", "", errors.New("port is empty")
		}
		return host, port, nil
	}
	switch strings.Count(entry, ":") {
	case 0:
		return entry, "", nil
	case 1:
		host, port, err := net.SplitHostPort(entry)
		if err != nil || port == "" {
			return "", "", errors.New("malformed host:port entry")
		}
		return host, port, nil
	default:
		return "", "", errors.New("IPv6 addresses with a port must use brackets")
	}
}

// guardParseRequestHost validates and normalizes the inbound Host header.
// Exactly one host name or IP literal, optionally followed by a valid port, is
// accepted; userinfo, paths, whitespace, and malformed brackets are rejected.
func guardParseRequestHost(raw string) (host, port string, err error) {
	if raw == "" {
		return "", "", errors.New("Host header is empty")
	}
	if raw != strings.TrimSpace(raw) {
		return "", "", errors.New("Host header contains surrounding whitespace")
	}
	if strings.ContainsAny(raw, " \t\r\n/\\?#@\"'<>,;") {
		return "", "", errors.New("Host header contains invalid characters")
	}
	if strings.HasPrefix(raw, "[") {
		if strings.HasSuffix(raw, "]") {
			host = raw[1 : len(raw)-1]
		} else {
			h, p, splitErr := net.SplitHostPort(raw)
			if splitErr != nil || p == "" {
				return "", "", errors.New("Host header has malformed bracketed IPv6")
			}
			host, port = h, p
		}
	} else {
		switch strings.Count(raw, ":") {
		case 0:
			host = raw
		case 1:
			h, p, splitErr := net.SplitHostPort(raw)
			if splitErr != nil || p == "" {
				return "", "", errors.New("Host header has a malformed port")
			}
			host, port = h, p
		default:
			return "", "", errors.New("Host header has too many colons")
		}
	}
	normalized, err := guardNormalizeHost(host)
	if err != nil {
		return "", "", err
	}
	if port != "" {
		port, err = guardNormalizePort(port, false)
		if err != nil {
			return "", "", err
		}
	}
	return normalized, port, nil
}

// guardIsLoopbackListenAddr reports whether a listen address is provably
// loopback: an IP literal in 127.0.0.0/8 or ::1. Empty hosts, all-interfaces
// bindings, and hostnames (including "localhost") are treated as non-loopback.
func guardIsLoopbackListenAddr(addr string) (bool, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false, errors.New("address must be host:port")
	}
	if _, err := guardNormalizePort(port, true); err != nil {
		return false, err
	}
	if host == "" {
		return false, nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false, nil
	}
	return ip.WithZone("").Unmap().IsLoopback(), nil
}
