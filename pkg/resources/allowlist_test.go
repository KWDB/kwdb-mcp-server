package resources

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const resourceAllowlistTestSecret = "testsecretvalue"

func mustResourceAllowlist(t *testing.T, raw string) *netguard.Allowlist {
	t.Helper()
	allowlist, err := netguard.ParseAllowedHosts(raw)
	if err != nil {
		t.Fatalf("ParseAllowedHosts(%q): %v", raw, err)
	}
	return allowlist
}

// TestProductInfoResourceAllowlist proves the HTTP resource path that reads
// X-Database-URI from context rejects a disallowed target before any database
// call and does not echo DSN credentials.
func TestProductInfoResourceAllowlist(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithResourceCapabilities(false, false))
	RegisterStaticResourcesWithAllowlist(s, mustResourceAllowlist(t, "allowed.example.com:26257"))

	resource, ok := s.ListResources()["kwdb://product_info"]
	if !ok {
		t.Fatal("kwdb://product_info resource not registered")
	}

	dsn := "postgresql://dbuser:" + resourceAllowlistTestSecret + "@evil.example.com:26257/kwdb?sslmode=disable"
	ctx := ctxutil.WithDatabaseURI(context.Background(), dsn)
	_, err := resource.Handler(ctx, mcp.ReadResourceRequest{})
	if err == nil {
		t.Fatal("disallowed resource DSN was accepted")
	}
	message := err.Error()
	if !strings.Contains(message, "not allowed") || !strings.Contains(message, "evil.example.com:26257") {
		t.Errorf("error = %q, want allowlist denial", message)
	}
	for _, leaked := range []string{resourceAllowlistTestSecret, "dbuser:"} {
		if strings.Contains(message, leaked) {
			t.Errorf("error leaked DSN credential material %q: %q", leaked, message)
		}
	}
	if strings.Contains(message, "connection refused") || strings.Contains(message, "no such host") {
		t.Errorf("error indicates a network attempt happened before allowlist validation: %q", message)
	}
}

// TestDBInfoResourceTemplateAllowlist exercises the resources/read dispatcher
// for the db_info template and verifies the context-supplied X-Database-URI is
// checked against the allowlist configured at registration time.
func TestDBInfoResourceTemplateAllowlist(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithResourceCapabilities(false, false))
	RegisterDynamicResourceTemplatesWithAllowlist(s, mustResourceAllowlist(t, "allowed.example.com:26257"))

	dsn := "postgresql://dbuser:" + resourceAllowlistTestSecret + "@evil.example.com:26257/kwdb?sslmode=disable"
	ctx := ctxutil.WithDatabaseURI(context.Background(), dsn)

	rawRequest, err := json.Marshal(modernRequest(1, "resources/read", map[string]any{"uri": "kwdb://db_info/mydb"}))
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	response := s.HandleMessage(ctx, rawRequest)
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var decoded struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode response %q: %v", encoded, err)
	}
	if decoded.Error == nil {
		t.Fatalf("disallowed template resource read succeeded: %s", encoded)
	}
	if !strings.Contains(decoded.Error.Message, "not allowed") || !strings.Contains(decoded.Error.Message, "evil.example.com:26257") {
		t.Errorf("error message = %q, want allowlist denial", decoded.Error.Message)
	}
	if strings.Contains(decoded.Error.Message, resourceAllowlistTestSecret) {
		t.Errorf("error message leaked DSN credentials: %q", decoded.Error.Message)
	}
}
