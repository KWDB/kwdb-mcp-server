package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/target"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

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

// metricsRequest builds a query-metrics MCP request with the given headers.
// The admin tool must ignore these headers; they are only populated to prove
// that request-controlled values cannot steer the target.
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

// TestAdminTargetErrorsNeverEchoSecrets verifies that rejected admin target
// URLs and sanitized transport failures never echo userinfo, query tokens,
// fragments, custom path segments, or credentials. Admin URLs with those
// components are rejected before any request is attempted; no allowlist or
// derivation is involved because the executor only accepts a validated origin.
func TestAdminTargetErrorsNeverEchoSecrets(t *testing.T) {
	const (
		usernameToken = "admin-user-token"
		adminPassword = "admin-url-secret-123"
		queryToken    = "admin-query-token"
		pathToken     = "admin-path-token"
		fragmentToken = "admin-fragment-token"
	)
	cases := []struct {
		name        string
		target      string
		wantErr     string
		secretParts []string
	}{
		{
			name:        "username-only userinfo",
			target:      "https://" + usernameToken + "@admin.example.com:8443/" + pathToken + "?token=" + queryToken,
			wantErr:     "userinfo is not permitted",
			secretParts: []string{usernameToken, queryToken, pathToken},
		},
		{
			name:        "username and password userinfo",
			target:      "https://alice:" + adminPassword + "@admin.example.com:8443/api?token=" + queryToken + "#" + fragmentToken,
			wantErr:     "userinfo is not permitted",
			secretParts: []string{"alice", adminPassword, queryToken, pathToken, fragmentToken},
		},
		{
			name:        "query token without userinfo",
			target:      "https://admin.example.com:8443/?token=" + queryToken,
			wantErr:     "query strings and fragments are not permitted",
			secretParts: []string{queryToken},
		},
		{
			name:        "fragment without userinfo",
			target:      "https://admin.example.com:8443/#" + fragmentToken,
			wantErr:     "query strings and fragments are not permitted",
			secretParts: []string{fragmentToken},
		},
		{
			name:        "custom path token",
			target:      "https://admin.example.com:8443/" + pathToken + "/base",
			wantErr:     "a custom path is not permitted",
			secretParts: []string{pathToken},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tgt := &target.Resolved{
				AdminURL:      tc.target,
				AdminUser:     "ops",
				AdminPassword: adminPassword,
			}
			_, err := executeMetricsQuery(ctxutil.WithTarget(context.Background(), tgt), metricsInput{
				MetricNames: []string{"cr.node.sql.query.count"},
				Start:       1000,
				End:         2000,
				Sample:      500,
			})
			if err == nil {
				t.Fatal("executeMetricsQuery succeeded with a non-origin admin URL, want rejection")
			}
			message := err.Error()
			if !strings.Contains(message, tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", message, tc.wantErr)
			}
			for _, secret := range tc.secretParts {
				if strings.Contains(message, secret) {
					t.Errorf("admin target error leaked %q: %s", secret, message)
				}
			}
		})
	}

	t.Run("transport failure does not leak credentials", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		tgt := &target.Resolved{
			AdminURL:      srv.URL,
			AdminUser:     "ops",
			AdminPassword: "admin-url-secret-123",
			AdminCA:       serverCertPool(t, srv),
		}
		srv.Close()

		_, err := executeMetricsQuery(ctxutil.WithTarget(context.Background(), tgt), metricsInput{
			MetricNames: []string{"cr.node.sql.query.count"},
			Start:       1000,
			End:         2000,
			Sample:      500,
		})
		if err == nil {
			t.Fatal("executeMetricsQuery to closed server succeeded, want error")
		}
		message := err.Error()
		if !strings.HasPrefix(message, "admin request failed: ") {
			t.Fatalf("error = %q, want admin request failure", message)
		}
		for _, secret := range []string{"ops", "admin-url-secret-123", "ops:"} {
			if strings.Contains(message, secret) {
				t.Errorf("admin request error leaked %q: %s", secret, message)
			}
		}
	})
}

// TestMetricsToolIgnoresLegacyTargetInputs proves the query-metrics handler no
// longer reads X-Admin-Base-URL, X-Database-URI, startup defaults, or the
// allowlist argument. Target approval happens once in pkg/target before
// ctxutil.WithTarget is called; the tool trusts only that context target.
func TestMetricsToolIgnoresLegacyTargetInputs(t *testing.T) {
	t.Run("ctx target is used even when headers and allowlist disagree", func(t *testing.T) {
		var (
			approvedCalls atomic.Int32
			legacyCalls   atomic.Int32
		)
		approved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			approvedCalls.Add(1)
			if r.URL.Path != adminTSQueryPath {
				t.Errorf("path = %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok","results":[]}`))
		}))
		defer approved.Close()
		legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			legacyCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"desc":"legacy","results":[]}`))
		}))
		defer legacy.Close()

		allowlist, err := netguard.ParseAllowedHosts("only.example.com:1234")
		if err != nil {
			t.Fatalf("ParseAllowedHosts: %v", err)
		}
		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		// Every legacy input disagrees with the approved ctx target.
		registerQueryMetricsToolWithAllowlist(s, legacy.URL,
			"postgresql://dbuser:s3cr3t-dsn-password@legacy.example.com:26257/kwdb?sslmode=disable", allowlist)
		handler := s.ListTools()["query-metrics"].Handler

		ctx := ctxutil.WithTarget(context.Background(), &target.Resolved{AdminURL: approved.URL})
		req := metricsRequest(map[string]string{
			netguard.HeaderAdminBaseURL: legacy.URL,
			netguard.HeaderDatabaseURI:  "postgresql://dbuser:s3cr3t-dsn-password@legacy.example.com:26257/kwdb?sslmode=disable",
		})
		result, err := handler(ctx, req)
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if result.IsError {
			t.Fatalf("approved ctx target was rejected: %s", toolResultText(t, result))
		}
		if approvedCalls.Load() != 1 {
			t.Fatalf("approved target calls = %d, want 1", approvedCalls.Load())
		}
		if legacyCalls.Load() != 0 {
			t.Fatalf("legacy/header target calls = %d, want 0", legacyCalls.Load())
		}
	})

	t.Run("no ctx target denies despite allowed headers and permissive allowlist", func(t *testing.T) {
		var calls atomic.Int32
		legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer legacy.Close()

		s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		registerQueryMetricsToolWithAllowlist(s, legacy.URL,
			"postgresql://dbuser:s3cr3t-dsn-password@legacy.example.com:26257/kwdb?sslmode=disable", nil)
		handler := s.ListTools()["query-metrics"].Handler

		req := metricsRequest(map[string]string{
			netguard.HeaderAdminBaseURL: legacy.URL,
			netguard.HeaderDatabaseURI:  "postgresql://dbuser:s3cr3t-dsn-password@legacy.example.com:26257/kwdb?sslmode=disable",
		})
		result, err := handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler transport error: %v", err)
		}
		if !result.IsError {
			t.Fatalf("handler succeeded without a ctx target: %+v", result.Content)
		}
		text := toolResultText(t, result)
		if !strings.Contains(text, "admin target is not") {
			t.Errorf("error text = %q, want missing-target denial", text)
		}
		if calls.Load() != 0 {
			t.Fatalf("legacy endpoint was called %d times, want 0", calls.Load())
		}
	})
}
