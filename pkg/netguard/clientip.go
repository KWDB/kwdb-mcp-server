package netguard

import (
	"context"
	"net"
	"net/netip"
	"strings"
)

// ctxKey is unexported so other packages cannot collide with these values.
type ctxKey string

const clientIPKey ctxKey = "netguard.client-ip"

// WithClientIP stores the direct HTTP peer IP in ctx. The value is used only
// as the tool rate-limit bucket key; an empty or malformed value stores
// nothing, so the request falls back to the shared bucket.
func WithClientIP(ctx context.Context, ip string) context.Context {
	normalized := normalizeClientIP(ip)
	if normalized == "" {
		return ctx
	}
	return context.WithValue(ctx, clientIPKey, normalized)
}

// ClientIPFromContext returns the direct HTTP peer IP stored by
// WithClientIP, or "" when the request has no usable key (for example stdio).
func ClientIPFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if value := ctx.Value(clientIPKey); value != nil {
		if ip, ok := value.(string); ok {
			return ip
		}
	}
	return ""
}

// ClientIPFromRemoteAddr extracts the direct peer IP from an http.Request
// RemoteAddr (host:port). It deliberately never inspects forwarding headers:
// X-Forwarded-For and X-Real-IP are client-controlled unless a trusted proxy
// sets them, and this server has no trusted-proxy configuration.
func ClientIPFromRemoteAddr(remoteAddr string) string {
	raw := strings.TrimSpace(remoteAddr)
	if raw == "" {
		return ""
	}
	host := raw
	if parsedHost, _, err := net.SplitHostPort(raw); err == nil {
		host = parsedHost
	}
	return normalizeClientIP(host)
}

func normalizeClientIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		raw = raw[1 : len(raw)-1]
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}
