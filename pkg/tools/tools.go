package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Config controls tool registration defaults.
//
// The per-request target is resolved once by the transport layer and bound to
// the request context (ctxutil.Target). Tool handlers consume only that
// target; they never read raw target headers and never fall back to the
// fields below.
//
// DefaultAdminBaseURL, DefaultDatabaseURI and AllowedDBHosts are retained so
// existing registration call sites keep compiling during the migration to
// context-bound targets. They are not used as fallbacks by read-query,
// write-query or query-slow-sql.
type Config struct {
	DefaultAdminBaseURL string
	DefaultDatabaseURI  string
	AllowedDBHosts      *netguard.Allowlist
}

// requireDBTarget rejects SQL tool calls that do not carry an approved
// request-scoped database target. Missing targets are never satisfied from a
// raw header, a default pool, or process-wide configuration.
func requireDBTarget(ctx context.Context) error {
	target := ctxutil.Target(ctx)
	if target == nil || target.DSN == "" {
		return fmt.Errorf("missing database target: an approved database target is required for this request")
	}
	return nil
}

// RegisterTools registers all tools with the MCP server
func RegisterTools(s *server.MCPServer) {
	RegisterToolsWithConfig(s, Config{})
}

// RegisterToolsWithConfig registers all tools with the MCP server using default tool config.
//
// Tool registration order is part of the public contract: read-query,
// write-query, query-metrics, query-slow-sql. The previously shipped
// query-metrics-history tool has been removed. Targets and credentials come
// from the request-scoped context resolved by the transport layer.
func RegisterToolsWithConfig(s *server.MCPServer, config Config) {
	// Register read query tool
	registerReadQueryToolWithAllowlist(s, config.AllowedDBHosts)

	// Register write query tool
	registerWriteQueryToolWithAllowlist(s, config.AllowedDBHosts)

	// Register metrics inspection tool — only consumer of the admin base URL
	registerQueryMetricsToolWithAllowlist(s, config.DefaultAdminBaseURL, config.DefaultDatabaseURI, config.AllowedDBHosts)

	// Register slow SQL tool — SQL-only path using the request-scoped target.
	registerQuerySlowSqlToolWithAllowlist(s, config.DefaultDatabaseURI, config.AllowedDBHosts)
}

// validOutputSchema is a minimal JSON Schema so clients (e.g. Cursor) that validate
// tool schema do not reject tools due to empty or invalid outputSchema.
var validOutputSchema = []byte(`{"type":"object"}`)

func readOnlyToolAnnotations() mcp.ToolAnnotation {
	return mcp.ToolAnnotation{
		ReadOnlyHint:    mcp.ToBoolPtr(true),
		DestructiveHint: mcp.ToBoolPtr(false),
		IdempotentHint:  mcp.ToBoolPtr(true),
		OpenWorldHint:   mcp.ToBoolPtr(true),
	}
}

func mutatingToolAnnotations() mcp.ToolAnnotation {
	return mcp.ToolAnnotation{
		ReadOnlyHint:    mcp.ToBoolPtr(false),
		DestructiveHint: mcp.ToBoolPtr(true),
		IdempotentHint:  mcp.ToBoolPtr(false),
		OpenWorldHint:   mcp.ToBoolPtr(true),
	}
}

var (
	limitClausePattern = regexp.MustCompile(`(?is)\blimit\b`)
	fetchClausePattern = regexp.MustCompile(`(?is)\bfetch\s+(first|next)\b`)
)

// registerReadQueryTool registers read query tool with concurrency and timeout support
func registerReadQueryTool(s *server.MCPServer) {
	registerReadQueryToolWithAllowlist(s, nil)
}

// registerReadQueryToolWithAllowlist registers the read query tool. Targets
// are pre-validated by the transport layer and supplied through the request
// context; the allowlist parameter is retained for registration compatibility.
func registerReadQueryToolWithAllowlist(s *server.MCPServer, _ *netguard.Allowlist) {
	// Create read query tool
	readQueryTool := mcp.NewTool("read-query",
		mcp.WithDescription("Execute SELECT, SHOW, EXPLAIN and other read-only queries on KWDB (KaiwuDB). SELECT queries without a LIMIT clause will automatically have LIMIT 20 added to prevent large result sets."),
		mcp.WithString("sql",
			mcp.Required(),
			mcp.Description("SQL query to execute. Only read operations like SELECT, SHOW, EXPLAIN are allowed."),
		),
		// read-query is intended to be read-only, but ClassifyQuery only checks
		// the leading keyword, so stacked statements or data-modifying CTEs can
		// still mutate data. Do not advertise readOnlyHint until that is
		// enforced at the database boundary.
		mcp.WithToolAnnotation(mutatingToolAnnotations()),
		mcp.WithRawOutputSchema(json.RawMessage(validOutputSchema)),
	)

	// Add read query handler
	s.AddTool(readQueryTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		sql := request.GetString("sql", "")
		originalSQL := sql

		// The target is bound to the request context by the transport layer.
		// Never read raw target headers or fall back to a default connection.
		if err := requireDBTarget(ctx); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// Check if the query is a SELECT statement without LIMIT
		if isSelectWithoutLimit(sql) {
			// Add LIMIT 20 to the query
			sql = addLimitToQuery(sql, 20)
		}

		result, err := db.ExecuteQueryWithContext(ctx, sql)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("Query execution failed", err), nil
		}

		// Extract column names (if result is not empty)
		var columns []string
		if len(result) > 0 {
			columns = make([]string, 0, len(result[0]))
			for col := range result[0] {
				columns = append(columns, col)
			}
		}

		// Standardized success response
		response := map[string]interface{}{
			"status": "success",
			"type":   "query_result",
			"data": map[string]interface{}{
				"result_type": "table",
				"columns":     columns,
				"rows":        result,
				"metadata": map[string]interface{}{
					"affected_rows":  0,
					"row_count":      len(result),
					"query":          sql,
					"original_query": originalSQL,
					"auto_limited":   sql != originalSQL,
				},
			},
			"error": nil,
		}

		// Convert result to JSON for text fallback (backward compatible with clients
		// that only read content[].text).
		jsonResult, err := json.MarshalIndent(response, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("failed to serialize result: %v", err)
		}

		// When outputSchema is set, LangChain and other agents expect structuredContent
		// on success; NewToolResultStructured fills both structuredContent and content.
		return mcp.NewToolResultStructured(response, string(jsonResult)), nil
	})
}

// registerWriteQueryTool 注册写查询工具，支持并发和超时
func registerWriteQueryTool(s *server.MCPServer) {
	registerWriteQueryToolWithAllowlist(s, nil)
}

// registerWriteQueryToolWithAllowlist registers the write query tool. Targets
// are pre-validated by the transport layer and supplied through the request
// context; the allowlist parameter is retained for registration compatibility.
func registerWriteQueryToolWithAllowlist(s *server.MCPServer, _ *netguard.Allowlist) {
	// Create write query tool
	writeQueryTool := mcp.NewTool("write-query",
		mcp.WithDescription("Execute data modification queries including DML and DDL operations on KWDB (KaiwuDB)"),
		mcp.WithString("sql",
			mcp.Required(),
			mcp.Description("SQL query to execute. Supports all write operations including INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, etc."),
		),
		mcp.WithToolAnnotation(mutatingToolAnnotations()),
		mcp.WithRawOutputSchema(json.RawMessage(validOutputSchema)),
	)

	// Add write query handler
	s.AddTool(writeQueryTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		sql := request.GetString("sql", "")

		// The target is bound to the request context by the transport layer.
		// Never read raw target headers or fall back to a default connection.
		if err := requireDBTarget(ctx); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		rowsAffected, err := db.ExecuteWriteQueryWithContext(ctx, sql)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("Write operation failed", err), nil
		}

		// Standardized success response
		response := map[string]interface{}{
			"status": "success",
			"type":   "write_result",
			"data": map[string]interface{}{
				"result_type":   "write",
				"affected_rows": rowsAffected,
				"metadata": map[string]interface{}{
					"query": sql,
				},
			},
			"error": nil,
		}

		// Convert result to JSON for text fallback
		jsonResult, err := json.MarshalIndent(response, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("failed to serialize result: %v", err)
		}

		return mcp.NewToolResultStructured(response, string(jsonResult)), nil
	})
}

// isSelectWithoutLimit checks if a SQL query is a SELECT statement without a LIMIT clause
func isSelectWithoutLimit(sql string) bool {
	// Convert to uppercase for case-insensitive comparison
	sqlUpper := strings.ToUpper(sql)
	sqlUpperTrimmed := strings.TrimSpace(sqlUpper)

	// Check if it's a SELECT statement
	if !strings.HasPrefix(sqlUpperTrimmed, "SELECT") {
		return false
	}

	// Check if it already has a LIMIT clause
	if limitClausePattern.MatchString(sql) {
		return false
	}

	// SQL-standard FETCH pagination is already an explicit row limit.
	if fetchClausePattern.MatchString(sql) {
		return false
	}

	// KWDB FILL clauses must remain the final clause in the statement.
	if strings.Contains(sqlUpper, "FILL(") {
		return false
	}

	// Check if it's a special case like EXPLAIN or SHOW
	if strings.HasPrefix(sqlUpperTrimmed, "EXPLAIN") ||
		strings.HasPrefix(sqlUpperTrimmed, "SHOW") {
		return false
	}

	return true
}

// addLimitToQuery adds a LIMIT clause to a SQL query
func addLimitToQuery(sql string, limit int) string {
	// Check if the query ends with a semicolon
	endsWithSemicolon := strings.TrimSpace(sql)[len(strings.TrimSpace(sql))-1] == ';'

	// Remove the semicolon if present
	if endsWithSemicolon {
		sql = strings.TrimSpace(sql)[:len(strings.TrimSpace(sql))-1]
	}

	// Add the LIMIT clause
	sql = fmt.Sprintf("%s LIMIT %d", sql, limit)

	// Add back the semicolon if it was present
	if endsWithSemicolon {
		sql = sql + ";"
	}

	return sql
}
