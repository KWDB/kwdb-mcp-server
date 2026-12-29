package server

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/prompts"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/resources"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/target"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/tools"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/version"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Server binds the protocol dispatcher to exactly one operator policy. A
// transport cannot change its target mode or supply a different default DSN.
type Server struct {
	*server.MCPServer
	policy *target.Policy
}

type ServerConfig struct {
	ConnectionString      string
	DefaultAdminBaseURL   string
	DefaultDatabaseURI    string // Deprecated: only accepted if identical to ConnectionString.
	AllowedDBHosts        string
	TargetMode            string
	TargetAuthorization   string
	TargetPolicyFile      string
	AdminCAFile           string
	AdminCredentialsFile  string
	AdminUseDBCredentials bool
	RateLimitRPS          float64
	RateLimitBurst        int
}

// CreateServer creates a fixed-target server; dynamic targets require explicit configuration.
func CreateServer(connectionString string) (*Server, error) {
	return CreateServerWithConfig(ServerConfig{ConnectionString: connectionString})
}

func CreateServerWithConfig(c ServerConfig) (*Server, error) {
	if err := ValidateRateLimit(c.RateLimitRPS, c.RateLimitBurst); err != nil {
		return nil, err
	}
	if c.DefaultDatabaseURI != "" && c.DefaultDatabaseURI != c.ConnectionString {
		return nil, errors.New("set only ConnectionString for the fixed database")
	}
	policy, err := target.New(target.Config{
		Mode: c.TargetMode, Authorization: c.TargetAuthorization,
		DSN: c.ConnectionString, AdminBaseURL: c.DefaultAdminBaseURL,
		AllowedDBHosts: c.AllowedDBHosts, PolicyFile: c.TargetPolicyFile,
		AdminCAFile: c.AdminCAFile, AdminCredentialsFile: c.AdminCredentialsFile,
		AdminUseDBCredentials: c.AdminUseDBCredentials,
	})
	if err != nil {
		return nil, err
	}
	// No process-wide default pool: only a resolved target may open a connection.
	opts := []server.ServerOption{
		server.WithResourceCapabilities(false, false),
		server.WithPromptCapabilities(false),
		server.WithToolCapabilities(false),
		server.WithCacheHints(0, mcp.CacheScopePrivate),
		server.WithInstructions("This server allows you to interact with KWDB (KaiwuDB) databases using SQL."),
	}
	if c.RateLimitRPS > 0 {
		opts = append(opts, rateLimitServerOption(c.RateLimitRPS, c.RateLimitBurst))
	}
	s := server.NewMCPServer("KWDB (KaiwuDB) MCP Server", strings.TrimPrefix(version.Version, "v"), opts...)
	resources.RegisterStaticResourcesWithAllowlist(s, nil)
	resources.RegisterDynamicResourceTemplatesWithAllowlist(s, nil)
	prompts.RegisterPrompts(s)
	tools.RegisterToolsWithConfig(s, tools.Config{})
	return &Server{MCPServer: s, policy: policy}, nil
}

func ServeStdio(s *Server) error {
	if s == nil || s.policy == nil || s.MCPServer == nil {
		return errors.New("server policy required")
	}
	t, err := s.policy.Resolve(nil)
	if err != nil || t.Request || t.DSN == "" {
		return errors.New("stdio requires a fixed database")
	}
	return server.ServeStdio(s.MCPServer, server.WithStdioContextFunc(func(ctx context.Context) context.Context { return ctxutil.WithTarget(ctx, t) }))
}

const (
	defaultHTTPHeartbeatInterval = 25 * time.Second
	httpHeartbeatIntervalEnvKey  = "KWDB_HTTP_HEARTBEAT_INTERVAL"
)

func resolveHTTPHeartbeatInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv(httpHeartbeatIntervalEnvKey))
	if raw == "" {
		return defaultHTTPHeartbeatInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		log.Printf("Invalid %s, using default %s", httpHeartbeatIntervalEnvKey, defaultHTTPHeartbeatInterval)
		return defaultHTTPHeartbeatInterval
	}
	return d
}

func Cleanup() { db.Close() }

func GetConnectionStats() interface{} {
	stats := db.GetConnectionStats()
	return map[string]interface{}{
		"target_pools":         db.GetMultiPoolManager().Stats(),
		"max_open_connections": stats.MaxOpenConnections,
		"open_connections":     stats.OpenConnections,
		"in_use":               stats.InUse,
		"idle":                 stats.Idle,
		"wait_count":           stats.WaitCount,
		"wait_duration":        stats.WaitDuration.String(),
		"max_idle_closed":      stats.MaxIdleClosed,
		"max_lifetime_closed":  stats.MaxLifetimeClosed,
	}
}
