package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/server"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	var c server.ServerConfig
	var opts server.HTTPOptions
	var transport, host, origins, hosts, dsnFile string
	var port int
	var showVersion bool
	tls := &server.HTTPTLSConfig{}
	opts.TLS = tls
	f := flag.NewFlagSet("kwdb-mcp-server", flag.ContinueOnError)
	f.StringVar(&transport, "t", "stdio", "Transport: stdio, http or sse")
	f.StringVar(&transport, "transport", "stdio", "Transport: stdio, http or sse")
	f.IntVar(&port, "p", 8080, "HTTP/SSE port")
	f.IntVar(&port, "port", 8080, "HTTP/SSE port")
	f.StringVar(&host, "host", "127.0.0.1", "HTTP/SSE bind address; non-loopback requires TLS and allowed-hosts")
	f.StringVar(&hosts, "allowed-hosts", "", "Comma-separated accepted HTTP Host names or host:port entries")
	f.StringVar(&origins, "allowed-origins", "", "Exact comma-separated browser origins; empty denies requests with Origin")
	f.StringVar(&opts.AuthTokenFile, "auth-token-file", "", "HTTP/SSE Bearer token file (or KWDB_MCP_AUTH_TOKEN_FILE)")
	f.StringVar(&tls.CertFile, "tls-cert", "", "MCP TLS certificate file")
	f.StringVar(&tls.KeyFile, "tls-key", "", "MCP TLS private key file")
	f.StringVar(&dsnFile, "dsn-file", "", "Fixed PostgreSQL URI file instead of positional DSN")
	f.StringVar(&c.TargetMode, "target-mode", "fixed", "Database target: fixed or request")
	f.StringVar(&c.TargetAuthorization, "target-authorization", "", "Request target approval: allowlist (default) or delegated (dedicated trusted backend only)")
	f.StringVar(&c.AllowedDBHosts, "allowed-db-hosts", "", "Comma-separated SQL and admin hosts or host:port entries; required for allowlist")
	f.StringVar(&c.TargetPolicyFile, "target-policy-file", "", "Request SQL/admin pairing and TLS policy JSON")
	f.StringVar(&c.DefaultAdminBaseURL, "admin-base-url", "", "Fixed admin origin; defaults to HTTPS on SQL host port 8080")
	f.StringVar(&c.AdminCAFile, "admin-ca-file", "", "Trusted admin CA bundle (PEM)")
	f.StringVar(&c.AdminCredentialsFile, "admin-credentials-file", "", "Fixed HTTPS admin credential JSON file")
	f.BoolVar(&c.AdminUseDBCredentials, "admin-use-db-credentials", false, "Explicitly allow fixed SQL credentials for the bound HTTPS admin origin")
	f.Float64Var(&c.RateLimitRPS, "rate-limit-rps", server.DefaultRateLimitRPS, "Client IP tools/call requests per second; zero disables")
	f.IntVar(&c.RateLimitBurst, "rate-limit-burst", server.DefaultRateLimitBurst, "Tool request burst per client IP")
	f.BoolVar(&showVersion, "v", false, "Print version")
	f.BoolVar(&showVersion, "version", false, "Print version")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errors.New("invalid arguments")
	}
	if showVersion {
		fmt.Printf("KWDB MCP Server %s\n", version.Version)
		return nil
	}
	var invalid string
	f.Visit(func(v *flag.Flag) {
		if strings.TrimSpace(v.Value.String()) == "" && v.Name != "allowed-origins" {
			invalid = v.Name
		}
	})
	if invalid != "" {
		return fmt.Errorf("--%s must not be empty", invalid)
	}
	transport = strings.ToLower(transport)
	switch transport {
	case "stdio":
		if c.TargetMode != "fixed" {
			return errors.New("stdio requires --target-mode=fixed")
		}
		if opts.AuthTokenFile != "" || tls.CertFile != "" || tls.KeyFile != "" || hosts != "" || origins != "" {
			return errors.New("network options require http or sse")
		}
	case "http", "sse":
		if opts.AuthTokenFile == "" {
			opts.AuthTokenFile = os.Getenv("KWDB_MCP_AUTH_TOKEN_FILE")
		}
		if hosts != "" {
			opts.AllowedHosts = strings.Split(hosts, ",")
		}
		var err error
		opts.AllowedOrigins, err = server.ParseAllowedOrigins(origins)
		if err != nil {
			return errors.New("invalid --allowed-origins")
		}
	default:
		return errors.New("use stdio, http or sse")
	}
	if port < 0 || port > 65535 {
		return errors.New("invalid port")
	}
	if f.NArg() > 1 || (f.NArg() > 0 && dsnFile != "") {
		return errors.New("use one positional DSN or --dsn-file after all other flags, not both")
	}
	if c.TargetMode != "fixed" && (f.NArg() > 0 || dsnFile != "") {
		return errors.New("request mode does not accept startup DSNs")
	}
	if dsnFile != "" {
		dsn, err := readDSN(dsnFile)
		if err != nil {
			return err
		}
		c.ConnectionString = dsn
	} else {
		c.ConnectionString = f.Arg(0)
	}
	s, err := server.CreateServerWithConfig(c)
	if err != nil {
		return err
	}
	defer server.Cleanup()
	defer s.Close()
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	switch transport {
	case "stdio":
		return server.ServeStdio(s)
	case "sse":
		return server.ServeSSEWithOptions(s, addr, opts)
	default:
		return server.ServeHTTPWithOptions(s, addr, opts)
	}
}

func readDSN(path string) (string, error) {
	bad := errors.New("--dsn-file requires a restricted regular file containing one database URI")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0037 != 0 {
		return "", bad
	}
	f, err := os.Open(path)
	if err != nil {
		return "", bad
	}
	defer f.Close()
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	line := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if err != nil || len(raw) > limit || line == "" || strings.ContainsAny(line, "\r\n\x00") || line != strings.TrimSpace(line) {
		return "", bad
	}
	return line, nil
}
