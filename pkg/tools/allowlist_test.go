package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const allowlistTestSecret = "s3cr3t-dsn-password"

func mustAllowlist(t *testing.T, raw string) *netguard.Allowlist {
	t.Helper()
	allowlist, err := netguard.ParseAllowedHosts(raw)
	if err != nil {
		t.Fatalf("ParseAllowedHosts(%q): %v", raw, err)
	}
	return allowlist
}

func toolResultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if result == nil {
		t.Fatal("nil tool result")
	}
	var parts []string
	for _, content := range result.Content {
		if text, ok := mcp.AsTextContent(content); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// TestReadWriteToolsBlockDisallowedDatabaseTarget proves that a client
// X-Database-URI pointing at a host outside the allowlist is rejected by the
// handler before any database connection is attempted, and that the error
// does not echo the DSN password.
func TestReadWriteToolsBlockDisallowedDatabaseTarget(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
	RegisterToolsWithConfig(s, Config{AllowedDBHosts: mustAllowlist(t, "allowed.example.com:26257")})
	registered := s.ListTools()

	disallowedDSN := "postgresql://dbuser:" + allowlistTestSecret + "@evil.example.com:26257/kwdb?sslmode=disable"

	cases := []struct {
		tool string
		args map[string]any
	}{
		{tool: "read-query", args: map[string]any{"sql": "SELECT 1"}},
		{tool: "write-query", args: map[string]any{"sql": "INSERT INTO t VALUES (1)"}},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			tool := registered[tc.tool]
			if tool == nil {
				t.Fatalf("tool %q not registered", tc.tool)
			}
			request := mcp.CallToolRequest{Header: http.Header{}}
			request.Header.Set(netguard.HeaderDatabaseURI, disallowedDSN)
			request.Params.Name = tc.tool
			request.Params.Arguments = tc.args

			result, err := tool.Handler(context.Background(), request)
			if err != nil {
				t.Fatalf("handler returned transport error before policy check: %v", err)
			}
			if !result.IsError {
				t.Fatalf("disallowed target was not rejected: %+v", result.Content)
			}
			text := toolResultText(t, result)
			if !strings.Contains(text, "not allowed") {
				t.Errorf("error text = %q, want an allowlist denial", text)
			}
			if !strings.Contains(text, "evil.example.com:26257") {
				t.Errorf("error text = %q, want the denied target host", text)
			}
			for _, leaked := range []string{allowlistTestSecret, "dbuser:"} {
				if strings.Contains(text, leaked) {
					t.Errorf("error text leaked DSN credential material %q: %q", leaked, text)
				}
			}
		})
	}
}

func TestAdminRequestErrorsRedactURLSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()

	const (
		usernameToken = "admin-user-token"
		adminPassword = "admin-url-secret-123"
		queryToken    = "admin-query-token"
		pathToken     = "admin-path-token"
		fragmentToken = "admin-fragment-token"
	)
	cases := []struct {
		name    string
		target  string
		secrets []string
	}{
		{
			name:    "username-only userinfo",
			target:  "http://" + usernameToken + "@" + host + "/" + pathToken + "/base?token=" + queryToken + "#" + fragmentToken,
			secrets: []string{usernameToken, queryToken, pathToken, fragmentToken},
		},
		{
			name:    "username and password userinfo",
			target:  "http://alice:" + adminPassword + "@" + host + "/" + pathToken + "/base?token=" + queryToken + "#" + fragmentToken,
			secrets: []string{"alice", adminPassword, queryToken, pathToken, fragmentToken},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := doAdminRequest(context.Background(), http.MethodPost, tc.target, []byte(`{}`), "", "", false)
			if err == nil {
				t.Fatal("doAdminRequest to closed server succeeded, want error")
			}
			message := err.Error()
			if !strings.HasPrefix(message, "admin request failed: ") {
				t.Fatalf("error = %q, want admin request failure", message)
			}
			for _, secret := range tc.secrets {
				if strings.Contains(message, secret) {
					t.Errorf("admin request error leaked %q: %s", secret, message)
				}
			}
		})
	}
}

func metricsRequest(headers map[string]string) mcp.CallToolRequest {
	request := mcp.CallToolRequest{Header: http.Header{}}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	request.Params.Name = "query-metrics"
	request.Params.Arguments = map[string]any{
		"metric_names": []string{"cr.node.sql.query.count"},
		"start_ms":     1000,
		"end_ms":       2000,
		"sample_ms":    500,
	}
	return request
}

// TestMetricsToolAllowlist covers all client-controlled target paths of
// query-metrics: the DB DSN header, an explicit admin header, an admin URL
// derived from the client DSN, and the trusted operator-provided defaults.
func TestMetricsToolAllowlist(t *testing.T) {
	t.Run("disallowed client DSN is denied before any admin call", func(t *testing.T) {
		var calls atomic.Int32
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"desc":""}`))
		}))
		defer admin.Close()

		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		registerQueryMetricsToolWithAllowlist(s, "", "", mustAllowlist(t, "allowed.example.com:26257,127.0.0.1:"+portFromURL(t, admin.URL)))
		handler := s.ListTools()["query-metrics"].Handler

		dsn := "postgresql://dbuser:" + allowlistTestSecret + "@evil.example.com:26257/kwdb?sslmode=disable"
		result, err := handler(context.Background(), metricsRequest(map[string]string{
			netguard.HeaderDatabaseURI:  dsn,
			netguard.HeaderAdminBaseURL: admin.URL,
		}))
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if !result.IsError {
			t.Fatalf("disallowed DSN was accepted: %+v", result.Content)
		}
		text := toolResultText(t, result)
		if !strings.Contains(text, "not allowed") || !strings.Contains(text, "evil.example.com:26257") {
			t.Errorf("error text = %q, want X-Database-URI allowlist denial", text)
		}
		if strings.Contains(text, allowlistTestSecret) {
			t.Errorf("error text leaked DSN password: %q", text)
		}
		if calls.Load() != 0 {
			t.Fatalf("admin endpoint was called %d times for a denied DSN", calls.Load())
		}
	})

	t.Run("disallowed explicit admin header is denied even with allowed DSN", func(t *testing.T) {
		var calls atomic.Int32
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"desc":""}`))
		}))
		defer admin.Close()

		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		registerQueryMetricsToolWithAllowlist(s, "", "", mustAllowlist(t, "allowed.example.com:26257"))
		handler := s.ListTools()["query-metrics"].Handler

		result, err := handler(context.Background(), metricsRequest(map[string]string{
			netguard.HeaderDatabaseURI:  "postgresql://dbuser:" + allowlistTestSecret + "@allowed.example.com:26257/kwdb?sslmode=disable",
			netguard.HeaderAdminBaseURL: admin.URL,
		}))
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if !result.IsError {
			t.Fatalf("disallowed admin URL was accepted: %+v", result.Content)
		}
		text := toolResultText(t, result)
		if !strings.Contains(text, "X-Admin-Base-URL") || !strings.Contains(text, "not allowed") {
			t.Errorf("error text = %q, want X-Admin-Base-URL allowlist denial", text)
		}
		if calls.Load() != 0 {
			t.Fatalf("admin endpoint was called %d times for a denied admin URL", calls.Load())
		}
	})

	t.Run("allowed admin header and DSN reach the admin endpoint", func(t *testing.T) {
		var calls atomic.Int32
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != "/restapi/ts/query" {
				t.Errorf("path = %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok","results":[]}`))
		}))
		defer admin.Close()

		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		allowlist := mustAllowlist(t, "allowed.example.com:26257,127.0.0.1:"+portFromURL(t, admin.URL))
		registerQueryMetricsToolWithAllowlist(s, "", "", allowlist)
		handler := s.ListTools()["query-metrics"].Handler

		result, err := handler(context.Background(), metricsRequest(map[string]string{
			netguard.HeaderDatabaseURI:  "postgresql://dbuser:" + allowlistTestSecret + "@allowed.example.com:26257/kwdb?sslmode=disable",
			netguard.HeaderAdminBaseURL: admin.URL,
		}))
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if result.IsError {
			t.Fatalf("allowed targets were rejected: %s", toolResultText(t, result))
		}
		if calls.Load() != 1 {
			t.Fatalf("admin endpoint calls = %d, want 1", calls.Load())
		}
	})

	t.Run("admin URL derived from allowed client DSN is checked as host:port", func(t *testing.T) {
		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		// The DB target db.example.com:26257 is allowed, but the admin URL
		// derived from it is http://db.example.com:8080, which this
		// host:port allowlist does not permit.
		registerQueryMetricsToolWithAllowlist(s, "", "", mustAllowlist(t, "db.example.com:26257"))
		handler := s.ListTools()["query-metrics"].Handler

		result, err := handler(context.Background(), metricsRequest(map[string]string{
			netguard.HeaderDatabaseURI: "postgresql://dbuser:" + allowlistTestSecret + "@db.example.com:26257/kwdb?sslmode=disable",
		}))
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if !result.IsError {
			t.Fatalf("derived admin URL was accepted: %+v", result.Content)
		}
		text := toolResultText(t, result)
		if !strings.Contains(text, "X-Admin-Base-URL") || !strings.Contains(text, "db.example.com:8080") || !strings.Contains(text, "not allowed") {
			t.Errorf("error text = %q, want derived admin URL denial", text)
		}
	})

	t.Run("operator-provided default admin URL is trusted", func(t *testing.T) {
		var calls atomic.Int32
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok","results":[]}`))
		}))
		defer admin.Close()

		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		// The allowlist only covers the trusted default DSN; the operator's
		// --admin-base-url is not required to be listed.
		registerQueryMetricsToolWithAllowlist(s, admin.URL,
			"postgresql://dbuser:"+allowlistTestSecret+"@allowed.example.com:26257/kwdb?sslmode=disable",
			mustAllowlist(t, "allowed.example.com:26257"))
		handler := s.ListTools()["query-metrics"].Handler

		result, err := handler(context.Background(), metricsRequest(nil))
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if result.IsError {
			t.Fatalf("operator defaults were rejected: %s", toolResultText(t, result))
		}
		if calls.Load() != 1 {
			t.Fatalf("admin endpoint calls = %d, want 1", calls.Load())
		}
	})
}

// TestSlowSQLToolAllowlist proves query-slow-sql rejects a disallowed
// client-supplied DSN before invoking the SQL executor, and that an allowed
// client DSN still reaches the executor.
func TestSlowSQLToolAllowlist(t *testing.T) {
	original := slowSQLExecuteQueryFn
	defer func() { slowSQLExecuteQueryFn = original }()

	var calls atomic.Int32
	slowSQLExecuteQueryFn = func(context.Context, string, string, ...interface{}) ([]map[string]interface{}, error) {
		calls.Add(1)
		return nil, nil
	}

	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
	registerQuerySlowSqlToolWithAllowlist(s, "", mustAllowlist(t, "allowed.example.com:26257"))
	handler := s.ListTools()["query-slow-sql"].Handler

	request := func(dsn string) mcp.CallToolRequest {
		req := mcp.CallToolRequest{Header: http.Header{}}
		req.Header.Set(netguard.HeaderDatabaseURI, dsn)
		req.Params.Name = "query-slow-sql"
		req.Params.Arguments = map[string]any{}
		return req
	}

	disallowedDSN := "postgresql://dbuser:" + allowlistTestSecret + "@evil.example.com:26257/kwdb?sslmode=disable"
	result, err := handler(context.Background(), request(disallowedDSN))
	if err != nil {
		t.Fatalf("handler transport error: %v", err)
	}
	if !result.IsError {
		t.Fatalf("disallowed slow-sql DSN was accepted: %+v", result.Content)
	}
	text := toolResultText(t, result)
	if !strings.Contains(text, "not allowed") || !strings.Contains(text, "evil.example.com:26257") {
		t.Errorf("error text = %q, want allowlist denial", text)
	}
	if strings.Contains(text, allowlistTestSecret) {
		t.Errorf("error text leaked DSN password: %q", text)
	}
	if calls.Load() != 0 {
		t.Fatalf("SQL executor was invoked %d times for a denied DSN", calls.Load())
	}

	allowedDSN := "postgresql://dbuser:" + allowlistTestSecret + "@allowed.example.com:26257/kwdb?sslmode=disable"
	result, err = handler(context.Background(), request(allowedDSN))
	if err != nil {
		t.Fatalf("handler transport error: %v", err)
	}
	if result.IsError {
		t.Fatalf("allowed slow-sql DSN was rejected: %s", toolResultText(t, result))
	}
	if calls.Load() != 1 {
		t.Fatalf("SQL executor calls = %d, want 1", calls.Load())
	}
}

// TestResolveAdminBaseURLIPv6Derivation pins the IPv6-safe admin URL
// derivation (host:port must be bracketed with net.JoinHostPort).
func TestResolveAdminBaseURLIPv6Derivation(t *testing.T) {
	got, tls, err := resolveAdminBaseURL("", "", "postgresql://root:"+allowlistTestSecret+"@[::1]:26257/kwdb?sslmode=require")
	if err != nil {
		t.Fatalf("resolveAdminBaseURL: %v", err)
	}
	if got != "https://[::1]:8080" {
		t.Errorf("derived admin URL = %q, want https://[::1]:8080", got)
	}
	if !tls {
		t.Error("derived admin URL should be marked TLS for sslmode=require")
	}
}

func portFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	// httptest URLs are always http://127.0.0.1:<port>.
	idx := strings.LastIndex(rawURL, ":")
	if idx < 0 || idx == len(rawURL)-1 {
		t.Fatalf("cannot extract port from %q", rawURL)
	}
	return rawURL[idx+1:]
}
