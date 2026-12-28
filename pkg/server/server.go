package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/prompts"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/resources"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/tools"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/version"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	defaultHTTPHeartbeatInterval = 25 * time.Second
	httpHeartbeatIntervalEnvKey  = "KWDB_HTTP_HEARTBEAT_INTERVAL"
	cacheableListTTLMs           = int64(5 * 60 * 1000)
)

// ServerConfig controls database and admin endpoint defaults used by the server.
//
// Admin endpoint URLs follow a three-level per-request fallback inside the
// admin tools (X-Admin-Base-URL header → --admin-base-url flag → DB URL
// derivation). DefaultAdminBaseURL seeds the flag tier for single-DB mode.
//
// DefaultDatabaseURI mirrors ConnectionString into the tool-registration
// config so per-request X-Database-URI headers can fall back to it when the
// header is omitted (single-DB mode); without this, admin tools would not
// have access to the DSN credentials needed to sign Basic Auth against a
// TLS admin endpoint.
//
// AllowedDBHosts is the comma-separated allowlist flag value (--allowed-db-hosts).
// It restricts client-supplied X-Database-URI and X-Admin-Base-URL targets,
// including admin URLs derived from a client DSN. It never restricts the
// operator-provided ConnectionString, DefaultDatabaseURI or
// DefaultAdminBaseURL. Empty means allow-all and logs a startup warning.
//
// RateLimitRPS is the sustained per-client tools/call rate limit in requests
// per second. Zero (the library default) disables rate limiting; the CLI
// defaults to DefaultRateLimitRPS (20). When non-zero, RateLimitBurst must be
// at least 1 (CLI default DefaultRateLimitBurst = 40).
type ServerConfig struct {
	ConnectionString    string
	DefaultAdminBaseURL string
	DefaultDatabaseURI  string
	AllowedDBHosts      string
	RateLimitRPS        float64
	RateLimitBurst      int
}

// CreateServer creates MCP server.
// If connectionString is non-empty, a default database pool is initialized for
// resources/prompts and for tools when X-Database-URI is not provided (single-DB mode).
// If connectionString is empty, the server runs in stateless multi-tenant mode and
// tools must use X-Database-URI to select the target database.
func CreateServer(connectionString string) (*server.MCPServer, error) {
	return CreateServerWithConfig(ServerConfig{ConnectionString: connectionString})
}

// CreateServerWithConfig creates MCP server with optional default database and admin endpoints.
func CreateServerWithConfig(config ServerConfig) (*server.MCPServer, error) {
	allowlist, err := netguard.ParseAllowedHosts(config.AllowedDBHosts)
	if err != nil {
		return nil, fmt.Errorf("invalid allowed DB hosts: %w", err)
	}
	if err := ValidateRateLimit(config.RateLimitRPS, config.RateLimitBurst); err != nil {
		return nil, fmt.Errorf("invalid rate limit configuration: %w", err)
	}

	if config.ConnectionString != "" {
		if err := db.InitDB(config.ConnectionString); err != nil {
			return nil, err
		}
	}

	if allowlist == nil || allowlist.Len() == 0 {
		log.Printf("WARNING: database/admin host allowlist is empty; all client-supplied target hosts are allowed. Set --allowed-db-hosts to restrict X-Database-URI and X-Admin-Base-URL targets")
	} else {
		log.Printf("Database/admin host allowlist enabled with %d entries", allowlist.Len())
	}

	// Create an MCP 2026-07-28 dual-era server. Lists and resource reads are
	// served by both the modern stateless path and legacy initialize sessions.
	// No listChanged/subscribe capabilities are advertised because the server
	// never emits corresponding update notifications.
	serverOpts := []server.ServerOption{
		server.WithResourceCapabilities(false, false),
		server.WithPromptCapabilities(false),
		server.WithToolCapabilities(false),
		server.WithCacheHints(0, mcp.CacheScopePrivate),
		server.WithMethodCacheHints(mcp.MethodServerDiscover, cacheableListTTLMs, mcp.CacheScopePublic),
		server.WithMethodCacheHints(mcp.MethodToolsList, cacheableListTTLMs, mcp.CacheScopePublic),
		server.WithMethodCacheHints(mcp.MethodPromptsList, cacheableListTTLMs, mcp.CacheScopePublic),
		server.WithMethodCacheHints(mcp.MethodResourcesList, cacheableListTTLMs, mcp.CacheScopePublic),
		server.WithMethodCacheHints(mcp.MethodResourcesTemplatesList, cacheableListTTLMs, mcp.CacheScopePublic),
		server.WithMethodCacheHints(mcp.MethodResourcesRead, 0, mcp.CacheScopePrivate),
		server.WithInstructions("This server allows you to interact with KWDB (KaiwuDB) databases using SQL."),
	}
	if config.RateLimitRPS > 0 {
		serverOpts = append(serverOpts, rateLimitServerOption(config.RateLimitRPS, config.RateLimitBurst))
		log.Printf("Tool-call rate limit enabled: %g requests/second per client key, burst %d", config.RateLimitRPS, config.RateLimitBurst)
	}
	s := server.NewMCPServer(
		"KWDB (KaiwuDB) MCP Server",
		version.Version[1:],
		serverOpts...,
	)

	// Register resources with lazy loading - don't fetch table info at startup
	if err := registerLazyResources(s, allowlist); err != nil {
		return nil, err
	}

	// Register prompts - basic prompts without table schemas
	prompts.RegisterPrompts(s)

	// Register tools
	tools.RegisterToolsWithConfig(s, tools.Config{
		DefaultAdminBaseURL: config.DefaultAdminBaseURL,
		DefaultDatabaseURI:  config.DefaultDatabaseURI,
		AllowedDBHosts:      allowlist,
	})

	log.Println("KWDB (KaiwuDB) MCP Server initialized successfully (database connection will be established on demand)")
	return s, nil
}

// registerLazyResources registers resources with lazy loading
func registerLazyResources(s *server.MCPServer, allowlist *netguard.Allowlist) error {
	// Register basic resources
	resources.RegisterStaticResourcesWithAllowlist(s, allowlist)

	// Register dynamic resource templates without preloading data
	resources.RegisterDynamicResourceTemplatesWithAllowlist(s, allowlist)

	return nil
}

// ServeStdio starts the server using stdio
func ServeStdio(s *server.MCPServer) error {
	return server.ServeStdio(s)
}

// ServeSSE starts the server using SSE over HTTP
func ServeSSE(s *server.MCPServer, addr string, baseURL string) error {
	sseServer := server.NewSSEServer(s, server.WithBaseURL(baseURL))
	log.Printf("SSE server listening on %s", addr)
	return sseServer.Start(addr)
}

// HTTPTLSConfig controls TLS for HTTP transport.
// When both CertFile and KeyFile are set, ServeHTTP uses mcp-go's WithTLSCert
// so StreamableHTTPServer starts with ListenAndServeTLS.
type HTTPTLSConfig struct {
	CertFile string
	KeyFile  string
}

// HTTPOptions controls the Streamable HTTP transport.
type HTTPOptions struct {
	TLS            *HTTPTLSConfig
	AllowedOrigins []string
}

// Enabled returns true when both certificate and private key are configured.
func (c *HTTPTLSConfig) Enabled() bool {
	return c != nil && c.CertFile != "" && c.KeyFile != ""
}

// Validate checks whether the TLS configuration is internally consistent.
// Only when both are empty, or both are non-empty, is the config valid.
func (c *HTTPTLSConfig) Validate() error {
	if c == nil {
		return nil
	}
	if c.CertFile == "" && c.KeyFile == "" {
		return nil
	}
	if c.CertFile == "" {
		return errors.New("tls certificate file is required when tls key file is set")
	}
	if c.KeyFile == "" {
		return errors.New("tls key file is required when tls certificate file is set")
	}
	return nil
}

// ServeHTTP starts the server using HTTP (streamable-http) mode.
// If tlsConfig is enabled, mcp-go's StreamableHTTPServer is started with
// server.WithTLSCert (TLS validation and ListenAndServeTLS are handled inside mcp-go).
func ServeHTTP(s *server.MCPServer, addr string, tlsConfig *HTTPTLSConfig) error {
	return ServeHTTPWithOptions(s, addr, HTTPOptions{TLS: tlsConfig})
}

// ServeHTTPWithOptions starts the Streamable HTTP transport with explicit
// Origin validation. Only exact origins listed in AllowedOrigins may send an
// Origin header; requests without an Origin header are unaffected.
func ServeHTTPWithOptions(s *server.MCPServer, addr string, opts HTTPOptions) error {
	tlsConfig := opts.TLS
	if err := tlsConfig.Validate(); err != nil {
		return err
	}
	allowedOrigins, err := normalizeOrigins(opts.AllowedOrigins)
	if err != nil {
		return err
	}

	// 通过自定义 http.Server 设置超时，然后交给 mcp-go 的 StreamableHTTPServer 托管。
	// ReadHeaderTimeout: 防止慢速客户端长时间占用连接；
	// IdleTimeout: 关闭空闲 keep-alive 连接，避免 fd 耗尽导致一段时间后拒绝新连接。
	baseHTTPServer := &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	// WithHTTPContextFunc: 在 HTTP 模式下把 X-Database-URI 写入 context，供 resources 实现多租户。
	httpOpts := []server.StreamableHTTPOption{
		server.WithStreamableHTTPServer(baseHTTPServer),
		server.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			ctx = ctxutil.WithDatabaseURI(ctx, r.Header.Get(netguard.HeaderDatabaseURI))
			// Key the tool rate limiter by the direct peer IP. Forwarding
			// headers such as X-Forwarded-For are deliberately ignored.
			return netguard.WithClientIP(ctx, netguard.ClientIPFromRemoteAddr(r.RemoteAddr))
		}),
	}
	heartbeatInterval := resolveHTTPHeartbeatInterval()
	if heartbeatInterval > 0 {
		httpOpts = append(httpOpts, server.WithHeartbeatInterval(heartbeatInterval))
		log.Printf("HTTP announcement heartbeat interval set to %s", heartbeatInterval)
	} else {
		log.Printf("HTTP announcement heartbeat disabled")
	}
	if tlsConfig != nil && tlsConfig.Enabled() {
		httpOpts = append(httpOpts, server.WithTLSCert(tlsConfig.CertFile, tlsConfig.KeyFile))
		log.Printf("HTTPS server listening on %s/mcp", addr)
	} else {
		log.Printf("HTTP server listening on %s/mcp", addr)
	}

	// mcp-go 在使用 WithStreamableHTTPServer 时不会帮我们注册路由，这里显式挂载 /mcp。
	streamable := server.NewStreamableHTTPServer(s, httpOpts...)
	mux := http.NewServeMux()
	mux.Handle("/mcp", withOriginGuard(streamable, allowedOrigins))
	baseHTTPServer.Handler = mux
	if len(allowedOrigins) == 0 {
		log.Printf("HTTP Origin allowlist is empty; requests carrying an Origin header will be rejected")
	} else {
		log.Printf("HTTP Origin allowlist: %s", strings.Join(allowedOrigins, ", "))
	}

	return streamable.Start(addr)
}

func resolveHTTPHeartbeatInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv(httpHeartbeatIntervalEnvKey))
	if raw == "" {
		return defaultHTTPHeartbeatInterval
	}

	interval, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf(
			"Invalid %s=%q, using default %s",
			httpHeartbeatIntervalEnvKey,
			raw,
			defaultHTTPHeartbeatInterval,
		)
		return defaultHTTPHeartbeatInterval
	}

	if interval < 0 {
		log.Printf(
			"Invalid %s=%q, using default %s",
			httpHeartbeatIntervalEnvKey,
			raw,
			defaultHTTPHeartbeatInterval,
		)
		return defaultHTTPHeartbeatInterval
	}

	return interval
}

// Cleanup performs cleanup operations
func Cleanup() {
	db.Close()
}

// GetConnectionStats 获取连接池统计信息
func GetConnectionStats() interface{} {
	stats := db.GetConnectionStats()
	return map[string]interface{}{
		"max_open_connections": stats.MaxOpenConnections,
		"open_connections":     stats.OpenConnections,
		"in_use":               stats.InUse,
		"idle":                 stats.Idle,
		"wait_count":           stats.WaitCount,
		"wait_duration":        stats.WaitDuration.String(),
		"max_idle_closed":      stats.MaxIdleClosed,
		"max_idle_time_closed": stats.MaxIdleTimeClosed,
		"max_lifetime_closed":  stats.MaxLifetimeClosed,
	}
}
