package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// TestRegisterToolsWithConfig verifies that RegisterToolsWithConfig registers
// the canonical tool set in a stable order, and that the removed
// query-metrics-history tool no longer appears in the registry.
func TestRegisterToolsWithConfig(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
	RegisterToolsWithConfig(s, Config{})

	registered := s.ListTools()

	wantTools := []string{"read-query", "write-query", "query-metrics", "query-slow-sql"}
	for _, name := range wantTools {
		if _, ok := registered[name]; !ok {
			t.Errorf("expected tool %q to be registered; registered=%v", name, toolNames(registered))
		}
	}

	if _, ok := registered["query-metrics-history"]; ok {
		t.Errorf("query-metrics-history must not be registered; registered=%v", toolNames(registered))
	}

	// Stable registration order: read-query, write-query, query-metrics, query-slow-sql.
	gotOrder := make([]string, 0, len(registered))
	for _, name := range wantTools {
		if _, ok := registered[name]; ok {
			gotOrder = append(gotOrder, name)
		}
	}
	if len(gotOrder) != len(wantTools) {
		t.Fatalf("registered tool count mismatch: got=%v want=%v", gotOrder, wantTools)
	}
	for i, name := range wantTools {
		if gotOrder[i] != name {
			t.Errorf("registration order mismatch at index %d: got=%q want=%q (full=%v)", i, gotOrder[i], name, gotOrder)
		}
	}
}

func toolNames(registered map[string]*mcpserver.ServerTool) []string {
	names := make([]string, 0, len(registered))
	for name := range registered {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func TestReadWriteToolsRequireTarget(t *testing.T) {
	const (
		defaultPassword = "default-pass"
		headerPassword  = "header-secret"
		emptyError      = "missing database target"
	)
	headerDSN := "postgresql://header-user:" + headerPassword + "@header.example.com:26257/kwdb?sslmode=disable"

	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
	// Configure legacy defaults to prove they are never used as fallbacks.
	RegisterToolsWithConfig(s, Config{
		DefaultDatabaseURI: "postgresql://default-user:" + defaultPassword + "@default.example.com:26257/kwdb?sslmode=disable",
	})
	registered := s.ListTools()

	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{name: "read-query", tool: "read-query", args: map[string]any{"sql": "SELECT 1"}},
		{name: "write-query", tool: "write-query", args: map[string]any{"sql": "INSERT INTO t VALUES (1)"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := registered[tc.tool]
			if tool == nil {
				t.Fatalf("tool %q not registered", tc.tool)
			}

			run := func(t *testing.T, ctx context.Context, header bool) {
				t.Helper()
				request := mcp.CallToolRequest{Header: http.Header{}}
				if header {
					// A raw header must never satisfy the target requirement.
					request.Header.Set("X-Database-URI", headerDSN)
				}
				request.Params.Name = tc.tool
				request.Params.Arguments = tc.args

				result, err := tool.Handler(ctx, request)
				if err != nil {
					t.Fatalf("handler returned transport error: %v", err)
				}
				if result == nil || !result.IsError {
					t.Fatalf("handler did not reject the request without a target: %+v", result)
				}
				var text strings.Builder
				for _, content := range result.Content {
					if tc, ok := mcp.AsTextContent(content); ok {
						text.WriteString(tc.Text)
					}
				}
				if !strings.Contains(text.String(), emptyError) {
					t.Errorf("error text = %q, want %q", text.String(), emptyError)
				}
				for _, secret := range []string{headerPassword, defaultPassword} {
					if strings.Contains(text.String(), secret) {
						t.Errorf("error text leaked credential material %q: %q", secret, text.String())
					}
				}
			}

			t.Run("no target in context", func(t *testing.T) {
				run(t, context.Background(), false)
			})
			t.Run("nil target in context", func(t *testing.T) {
				run(t, ctxutil.WithTarget(context.Background(), nil), false)
			})
			t.Run("empty DSN in target", func(t *testing.T) {
				run(t, ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: "", Request: true}), false)
			})
			t.Run("raw header without target context is ignored", func(t *testing.T) {
				run(t, context.Background(), true)
			})
			t.Run("legacy context URI without target is ignored", func(t *testing.T) {
				run(t, ctxutil.WithDatabaseURI(context.Background(), headerDSN), true)
			})
		})
	}
}

func TestIsSelectWithoutLimit(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "plain select without limit is auto-limited",
			sql:  "SELECT * FROM test_table",
			want: true,
		},
		{
			name: "select with explicit limit is left alone",
			sql:  "SELECT * FROM test_table LIMIT 10",
			want: false,
		},
		{
			name: "select with explicit limit on next line is left alone",
			sql:  "SELECT * FROM test_table\nLIMIT 10",
			want: false,
		},
		{
			name: "select with explicit limit after tab is left alone",
			sql:  "SELECT * FROM test_table\tLIMIT 10",
			want: false,
		},
		{
			name: "select with explicit limit and newline before count is left alone",
			sql:  "SELECT * FROM test_table LIMIT\n10",
			want: false,
		},
		{
			name: "select with fetch first clause is left alone",
			sql:  "SELECT * FROM test_table ORDER BY id FETCH FIRST 10 ROW ONLY",
			want: false,
		},
		{
			name: "select with offset fetch clause is left alone",
			sql:  "SELECT * FROM test_table ORDER BY id OFFSET 5 ROWS FETCH NEXT 10 ROWS ONLY",
			want: false,
		},
		{
			name: "select with fill clause is left alone",
			sql: `SELECT k_timestamp, data_int8 FROM test_fill_db.metric_numeric
WHERE device_id = 'device1' AND k_timestamp = '2025-12-19 10:00:03'
FILL(EXACT);`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSelectWithoutLimit(tt.sql)
			if got != tt.want {
				t.Fatalf("isSelectWithoutLimit(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

func TestAddLimitToQuery(t *testing.T) {
	sql := "SELECT * FROM test_table;"
	got := addLimitToQuery(sql, 20)

	if got != "SELECT * FROM test_table LIMIT 20;" {
		t.Fatalf("addLimitToQuery(%q, 20) = %q", sql, got)
	}
}

func TestReadQueryTool_NodeStatementStatisticsSerializes(t *testing.T) {
	dbURI := os.Getenv("KWDB_MCP_TEST_DATABASE_URI")
	if dbURI == "" {
		t.Skip("KWDB_MCP_TEST_DATABASE_URI is not set")
	}

	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
	RegisterTools(s)
	tool := s.ListTools()["read-query"]

	request := mcp.CallToolRequest{Header: http.Header{}}
	request.Params.Name = "read-query"
	request.Params.Arguments = map[string]interface{}{
		"sql": "SELECT * FROM kwdb_internal.node_statement_statistics LIMIT 50",
	}

	ctx := ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: dbURI, Request: true})
	result, err := tool.Handler(ctx, request)
	if err != nil {
		t.Fatalf("read-query should not return transport error: %v", err)
	}
	if result.IsError {
		t.Fatalf("read-query returned tool error: %+v", result.Content)
	}
	if _, err := json.Marshal(result.StructuredContent); err != nil {
		t.Fatalf("structured content should marshal as JSON: %v", err)
	}
}
