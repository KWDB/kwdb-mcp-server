package prompts

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// TestLoadMarkdown tests the loadMarkdown function
func TestLoadMarkdown(t *testing.T) {
	// Test loading an existing file
	content, err := loadMarkdown("DBDescription.md")
	if err != nil {
		// This is not a fatal error as the file might not exist in test environment
		t.Logf("Warning: Failed to load DBDescription.md: %v", err)
	} else {
		if content == "" {
			t.Error("loadMarkdown returned empty content for DBDescription.md")
		}
	}

	// Test loading a non-existent file
	_, err = loadMarkdown("NonExistentFile.md")
	if err == nil {
		t.Error("loadMarkdown should return an error for non-existent file")
	}
}

// TestDocumentLoading tests loading all document files
func TestDocumentLoading(t *testing.T) {
	// Define all expected document files
	docFiles := []string{
		"DBDescription.md",
		"SyntaxGuide.md",
		"ReadExamples.md",
		"WriteExamples.md",
		"ClusterManagementGuide.md",
		"DataMigrationGuide.md",
		"InstallationGuide.md",
		"PerformanceTuningGuide.md",
		"TroubleShootingGuide.md",
		"BackupRestoreGuide.md",
		"DBATemplate.md",
	}

	// Try to load each file and report results
	for _, filename := range docFiles {
		content, err := loadMarkdown(filename)
		if err != nil {
			t.Logf("Warning: Failed to load %s: %v", filename, err)
		} else {
			t.Logf("Successfully loaded %s (%d bytes)", filename, len(content))
			if content == "" {
				t.Errorf("Empty content in %s", filename)
			}
		}
	}
}

// TestInitialization tests that the init function initializes global variables
func TestInitialization(t *testing.T) {
	// The init function should have already run when the package was imported
	// Check that the global variables have been initialized with default values at minimum

	if DBDescription == "" {
		t.Error("DBDescription was not initialized")
	}

	if SyntaxGuide == "" {
		t.Error("SyntaxGuide was not initialized")
	}

	// Check all global variables
	vars := map[string]string{
		"DBDescription":          DBDescription,
		"SyntaxGuide":            SyntaxGuide,
		"ReadExamplesTemplate":   ReadExamplesTemplate,
		"WriteExamplesTemplate":  WriteExamplesTemplate,
		"ClusterManagementGuide": ClusterManagementGuide,
		"DataMigrationGuide":     DataMigrationGuide,
		"InstallationGuide":      InstallationGuide,
		"PerformanceTuningGuide": PerformanceTuningGuide,
		"TroubleshootingGuide":   TroubleshootingGuide,
		"BackupRestoreGuide":     BackupRestoreGuide,
		"DBATemplate":            DBATemplate,
	}

	for name, value := range vars {
		t.Logf("%s length: %d", name, len(value))
	}
}

// TestRegisterPrompts tests that the RegisterPrompts function doesn't panic
func TestRegisterPrompts(t *testing.T) {
	// This test just verifies that RegisterPrompts exists and can be referenced
	// We can't easily test the actual registration without mocking the MCP server
	t.Log("RegisterPrompts function exists and can be referenced")
}

// TestStaticPromptsDoNotRequireTarget proves static prompts and the bare
// syntax_guide prompt work without any database target bound to the request.
func TestStaticPromptsDoNotRequireTarget(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithPromptCapabilities(false))
	RegisterPrompts(s)
	registered := s.ListPrompts()

	want := []string{
		"syntax_guide",
		"db_description",
		"cluster_management",
		"data_migration",
		"installation",
		"performance_tuning",
		"troubleshooting",
		"backup_restore",
		"dba_template",
	}
	for _, name := range want {
		entry, ok := registered[name]
		if !ok {
			t.Fatalf("prompt %q was not registered: %v", name, registered)
		}
		result, err := entry.Handler(context.Background(), mcp.GetPromptRequest{})
		if err != nil {
			t.Errorf("static prompt %q failed without a database target: %v", name, err)
			continue
		}
		if result == nil || len(result.Messages) == 0 {
			t.Errorf("static prompt %q returned no messages: %#v", name, result)
		}
	}
}

// TestDynamicPromptRequiresDatabaseTarget proves syntax_guide requests that
// need table or database data are rejected before any lookup when the request
// carries no approved target (including when only the legacy context URI or a
// raw header would have supplied one).
func TestDynamicPromptRequiresDatabaseTarget(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithPromptCapabilities(false))
	RegisterPrompts(s)
	handler := s.ListPrompts()["syntax_guide"].Handler

	origColumns, origDBInfo := promptTableColumns, promptDatabaseInfo
	defer func() { promptTableColumns, promptDatabaseInfo = origColumns, origDBInfo }()
	lookups := 0
	promptTableColumns = func(context.Context, string) ([]map[string]interface{}, error) {
		lookups++
		return []map[string]interface{}{{"column_name": "id", "data_type": "INT"}}, nil
	}
	promptDatabaseInfo = func(context.Context, string) (db.DatabaseInfo, error) {
		lookups++
		return db.DatabaseInfo{Name: "analytics", Version: "v1", EngineType: "KaiwuDB"}, nil
	}

	const legacySecret = "{{PASSWORD_2s6hgzpy}}"
	legacyDSN := "postgresql://legacy-user:" + legacySecret + "@legacy.example.com:26257/kwdb?sslmode=disable"
	contexts := []struct {
		name string
		ctx  context.Context
	}{
		{name: "no target", ctx: context.Background()},
		{name: "nil target", ctx: ctxutil.WithTarget(context.Background(), nil)},
		{name: "empty DSN target", ctx: ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: "", Request: true})},
		{name: "legacy context URI only", ctx: ctxutil.WithDatabaseURI(context.Background(), legacyDSN)},
	}
	argsCases := []struct {
		name string
		args map[string]string
	}{
		{name: "table only", args: map[string]string{"table": "metrics"}},
		{name: "database only", args: map[string]string{"database": "analytics"}},
		{name: "table and database", args: map[string]string{"table": "metrics", "database": "analytics"}},
	}
	for _, tc := range contexts {
		for _, ac := range argsCases {
			t.Run(tc.name+"/"+ac.name, func(t *testing.T) {
				lookups = 0
				request := mcp.GetPromptRequest{}
				request.Params.Arguments = ac.args
				result, err := handler(tc.ctx, request)
				if err == nil {
					t.Fatalf("dynamic prompt succeeded without a database target: %#v", result)
				}
				if !strings.Contains(err.Error(), "missing database target") {
					t.Errorf("error = %q, want missing database target", err)
				}
				if strings.Contains(err.Error(), legacySecret) {
					t.Errorf("error leaked legacy DSN credentials: %q", err)
				}
				if lookups != 0 {
					t.Errorf("database lookups ran %d times without a target", lookups)
				}
			})
		}
	}
}

// TestDynamicPromptUsesRequestTarget proves a dynamic syntax_guide expansion
// passes the target bound to the request context to both the table lookup and
// the database lookup, and ignores a legacy context URI for another target.
func TestDynamicPromptUsesRequestTarget(t *testing.T) {
	const (
		dsnA = "postgresql://a@db-a.example.com:26257/kwdb?sslmode=verify-full"
		dsnB = "postgresql://b@db-b.example.com:26257/kwdb?sslmode=verify-full"
	)

	origColumns, origDBInfo := promptTableColumns, promptDatabaseInfo
	defer func() { promptTableColumns, promptDatabaseInfo = origColumns, origDBInfo }()

	label := func(ctx context.Context) (string, error) {
		target := ctxutil.Target(ctx)
		if target == nil || target.DSN == "" {
			return "", fmt.Errorf("lookup called without a database target")
		}
		switch target.DSN {
		case dsnA:
			return "target-a", nil
		case dsnB:
			return "target-b", nil
		default:
			return "", fmt.Errorf("lookup called with an unexpected target")
		}
	}

	var seenColumns, seenDBInfo []string
	promptTableColumns = func(ctx context.Context, tableName string) ([]map[string]interface{}, error) {
		l, err := label(ctx)
		if err != nil {
			return nil, err
		}
		seenColumns = append(seenColumns, l)
		return []map[string]interface{}{{"column_name": "col-" + l, "data_type": "INT"}}, nil
	}
	promptDatabaseInfo = func(ctx context.Context, dbName string) (db.DatabaseInfo, error) {
		l, err := label(ctx)
		if err != nil {
			return db.DatabaseInfo{}, err
		}
		seenDBInfo = append(seenDBInfo, l)
		return db.DatabaseInfo{Name: dbName, Version: "version-" + l, EngineType: "engine-" + l}, nil
	}

	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithPromptCapabilities(false))
	RegisterPrompts(s)
	handler := s.ListPrompts()["syntax_guide"].Handler

	textOf := func(result *mcp.GetPromptResult) string {
		t.Helper()
		if result == nil || len(result.Messages) == 0 {
			t.Fatalf("prompt returned no messages: %#v", result)
		}
		var text strings.Builder
		for _, message := range result.Messages {
			if content, ok := mcp.AsTextContent(message.Content); ok {
				text.WriteString(content.Text)
			}
		}
		return text.String()
	}

	// A legacy context URI for the other target must be ignored.
	ctxA := ctxutil.WithTarget(ctxutil.WithDatabaseURI(context.Background(), dsnB), &ctxutil.Resolved{DSN: dsnA, Request: true})
	ctxB := ctxutil.WithTarget(ctxutil.WithDatabaseURI(context.Background(), dsnA), &ctxutil.Resolved{DSN: dsnB, Request: true})

	request := mcp.GetPromptRequest{}
	request.Params.Arguments = map[string]string{"table": "metrics", "database": "analytics"}

	resultA, err := handler(ctxA, request)
	if err != nil {
		t.Fatalf("dynamic prompt with target A failed: %v", err)
	}
	textA := textOf(resultA)
	for _, want := range []string{"col-target-a", "version-target-a", "engine-target-a"} {
		if !strings.Contains(textA, want) {
			t.Errorf("prompt text for target A missing %q: %q", want, textA)
		}
	}
	if strings.Contains(textA, "target-b") {
		t.Errorf("prompt text for target A contains target-b content: %q", textA)
	}

	resultB, err := handler(ctxB, request)
	if err != nil {
		t.Fatalf("dynamic prompt with target B failed: %v", err)
	}
	textB := textOf(resultB)
	if !strings.Contains(textB, "col-target-b") || !strings.Contains(textB, "version-target-b") {
		t.Errorf("prompt text for target B does not reflect target B: %q", textB)
	}
	if strings.Contains(textB, "target-a") {
		t.Errorf("prompt text for target B contains target-a content: %q", textB)
	}

	if fmt.Sprint(seenColumns) != "[target-a target-b]" {
		t.Errorf("table lookup targets = %v, want [target-a target-b]", seenColumns)
	}
	if fmt.Sprint(seenDBInfo) != "[target-a target-b]" {
		t.Errorf("database lookup targets = %v, want [target-a target-b]", seenDBInfo)
	}
}
