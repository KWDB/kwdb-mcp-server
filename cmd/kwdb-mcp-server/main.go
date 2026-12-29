package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/server"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/version"
)

func main() {
	// Define command line parameters
	var transport string
	var port string
	var tlsCertFile string
	var tlsKeyFile string
	var adminBaseURL string
	var host string
	var allowedOrigins string
	var allowedDBHosts string
	var rateLimitRPS float64
	var rateLimitBurst int
	var showVersion bool

	flag.StringVar(&transport, "t", "stdio", "Transport type (stdio, sse, or http)")
	flag.StringVar(&transport, "transport", "stdio", "Transport type (stdio, sse, or http)")
	flag.StringVar(&port, "p", "8080", "Port to listen on for HTTP/SSE mode")
	flag.StringVar(&port, "port", "8080", "Port to listen on for HTTP/SSE mode")
	flag.StringVar(&host, "host", "127.0.0.1", "Host or interface to bind for HTTP/SSE mode (use 0.0.0.0 to listen on all interfaces)")
	flag.StringVar(&allowedOrigins, "allowed-origins", "", "Comma-separated exact Origins allowed to call the HTTP endpoint (e.g. http://localhost:3000); empty rejects every request carrying an Origin header")
	flag.StringVar(&allowedDBHosts, "allowed-db-hosts", "", "Comma-separated exact target hosts (or host:port) allowed for client-supplied X-Database-URI/X-Admin-Base-URL and admin URLs derived from client DSNs (e.g. db.example.com,admin.example.com:8080,[::1]:26257); empty allows all hosts and logs a warning. Does not restrict operator-provided DSNs/flags")
	flag.Float64Var(&rateLimitRPS, "rate-limit-rps", server.DefaultRateLimitRPS, "Sustained tools/call rate limit per client IP in requests per second; 0 disables rate limiting")
	flag.IntVar(&rateLimitBurst, "rate-limit-burst", server.DefaultRateLimitBurst, "Maximum burst of tools/call requests per client IP (must be >= 1 when --rate-limit-rps > 0)")
	flag.StringVar(&tlsCertFile, "tls-cert", "", "TLS certificate file for HTTP mode (requires --tls-key)")
	flag.StringVar(&tlsKeyFile, "tls-key", "", "TLS private key file for HTTP mode (requires --tls-cert)")
	flag.StringVar(&adminBaseURL, "admin-base-url", "", "Default KWDB admin HTTP base URL for query-metrics (e.g. http://10.180.153.130:8081). Lower priority than per-request X-Admin-Base-URL header; higher priority than DB URL derivation.")
	flag.BoolVar(&showVersion, "v", false, "Show version information")
	flag.BoolVar(&showVersion, "version", false, "Show version information")

	// Parse command line parameters
	flag.Parse()

	// Check if version flag is set
	if showVersion {
		fmt.Printf("KWDB MCP Server %s\n", version.Version)
		os.Exit(0)
	}

	// Check if port is valid
	portNum, err := strconv.Atoi(port)
	if err != nil || port == "" || port[0] == '-' || portNum < 0 || portNum > 65535 {
		log.Fatalf("Invalid port: %s (must be 0-65535)", port)
	}
	if strings.TrimSpace(host) == "" {
		log.Fatalf("Invalid host: must not be empty")
	}
	addr := net.JoinHostPort(host, port)
	if err := server.ValidateRateLimit(rateLimitRPS, rateLimitBurst); err != nil {
		log.Fatalf("Invalid rate limit configuration: %v", err)
	}

	// Get remaining non-flag arguments (optional connection string)
	args := flag.Args()
	var connectionString string
	if len(args) > 0 {
		connectionString = args[0]
	}

	// Create server - if connectionString is empty, tools must use X-Database-URI
	s, err := server.CreateServerWithConfig(server.ServerConfig{
		ConnectionString:    connectionString,
		DefaultAdminBaseURL: adminBaseURL,
		DefaultDatabaseURI:  connectionString,
		AllowedDBHosts:      allowedDBHosts,
		RateLimitRPS:        rateLimitRPS,
		RateLimitBurst:      rateLimitBurst,
	})
	if err != nil {
		log.Fatalf("Failed to create server: %v", err)
	}
	// Stop any rate-limit reaper goroutine owned by the MCP server.
	defer func() { _ = s.Close() }()
	defer server.Cleanup()

	// Start server based on transport type
	transport = strings.ToLower(transport)
	httpTLSConfig := &server.HTTPTLSConfig{
		CertFile: tlsCertFile,
		KeyFile:  tlsKeyFile,
	}

	switch transport {
	case "stdio":
		log.Println("Starting MCP server with stdio transport...")
		if err := server.ServeStdio(s); err != nil {
			log.Fatalf("Failed to start stdio server: %v", err)
		}
	case "sse":
		baseURL := os.Getenv("BASE_URL")
		if baseURL == "" {
			baseURL = "http://" + net.JoinHostPort("localhost", port)
		}
		log.Printf("Starting MCP server with SSE transport on %s...", addr)
		if err := server.ServeSSE(s, addr, baseURL); err != nil {
			log.Fatalf("Failed to start SSE server: %v", err)
		}
	case "http":
		// TLS flags only apply to HTTP transport; validate here so stdio/sse are unaffected.
		if err := httpTLSConfig.Validate(); err != nil {
			log.Fatalf("Invalid HTTP TLS configuration: %v", err)
		}
		protocol := "HTTP"
		if httpTLSConfig.Enabled() {
			protocol = "HTTPS"
		}
		origins, err := server.ParseAllowedOrigins(allowedOrigins)
		if err != nil {
			log.Fatalf("Invalid allowed origins: %v", err)
		}
		log.Printf("Starting MCP server with %s transport on %s...", protocol, addr)
		if err := server.ServeHTTPWithOptions(s, addr, server.HTTPOptions{
			TLS:            httpTLSConfig,
			AllowedOrigins: origins,
		}); err != nil {
			log.Fatalf("Failed to start HTTP server: %v", err)
		}
	default:
		log.Fatalf("Unknown transport type: %s. Use 'stdio', 'sse', or 'http'", transport)
	}
}
