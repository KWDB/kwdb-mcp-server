package server

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

const e2eAllowlistSecret = "testsecretvalue"

// TestAllowlistEndToEndHTTP proves the ServerConfig allowlist is wired
// through both tool handlers and HTTP resource handlers: a disallowed
// X-Database-URI is rejected before any database call, and credentials are
// not echoed in the response.
func TestAllowlistEndToEndHTTP(t *testing.T) {
	s, err := CreateServerWithConfig(ServerConfig{AllowedDBHosts: "allowed.example.com:26257"})
	if err != nil {
		t.Fatalf("CreateServerWithConfig: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	addr := reserveLocalAddress(t)
	go func() {
		if err := ServeHTTPWithOptions(s, addr, HTTPOptions{}); err != nil && !strings.Contains(err.Error(), "Server closed") {
			t.Errorf("ServeHTTPWithOptions: %v", err)
		}
	}()
	url := waitForHTTPServer(t, addr) + "/mcp"

	dsn := "postgresql://dbuser:" + e2eAllowlistSecret + "@evil.example.com:26257/kwdb?sslmode=disable"
	headers := modernHeaders("tools/call", "read-query")
	headers["X-Database-URI"] = dsn
	status, _, toolResponse := postJSONRPC(t, url, modernRequest(1, "tools/call", map[string]any{
		"name":      "read-query",
		"arguments": map[string]any{"sql": "SELECT 1"},
	}), headers)
	if status != http.StatusOK {
		t.Fatalf("tools/call HTTP status = %d, want 200: %#v", status, toolResponse)
	}
	if _, hasError := toolResponse["error"]; hasError {
		t.Fatalf("tool allowlist denial should be a tool error result, got JSON-RPC error: %#v", toolResponse)
	}
	result, ok := toolResponse["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/call has no result: %#v", toolResponse)
	}
	if isError, _ := result["isError"].(bool); !isError {
		t.Fatalf("disallowed X-Database-URI was not rejected: %#v", toolResponse)
	}
	toolJSON := marshalResponse(t, toolResponse)
	for _, want := range []string{"not allowed", "evil.example.com:26257"} {
		if !strings.Contains(toolJSON, want) {
			t.Errorf("tool response = %s, want %q", toolJSON, want)
		}
	}
	if strings.Contains(toolJSON, e2eAllowlistSecret) {
		t.Errorf("tool response leaked DSN credentials: %s", toolJSON)
	}

	resourceHeaders := modernHeaders("resources/read", "kwdb://product_info")
	resourceHeaders["X-Database-URI"] = dsn
	_, _, resourceResponse := postJSONRPC(t, url, modernRequest(2, "resources/read", map[string]any{
		"uri": "kwdb://product_info",
	}), resourceHeaders)
	resourceJSON := marshalResponse(t, resourceResponse)
	for _, want := range []string{"not allowed", "evil.example.com:26257"} {
		if !strings.Contains(resourceJSON, want) {
			t.Errorf("resource response = %s, want %q", resourceJSON, want)
		}
	}
	if strings.Contains(resourceJSON, e2eAllowlistSecret) {
		t.Errorf("resource response leaked DSN credentials: %s", resourceJSON)
	}
}

func marshalResponse(t *testing.T, response map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	return string(encoded)
}

// TestDocsDocumentGatewayDelegatedAuth guards the documented security
// contract: no built-in auth, gateway-delegated auth, allowlist/rate-limit
// flags, peer-IP keying caveat and the application-defined denial code.
func TestDocsDocumentGatewayDelegatedAuth(t *testing.T) {
	docs := []struct {
		path string
		want []string
	}{
		{
			path: "../../README.md",
			want: []string{
				"No built-in authentication",
				"delegated to an authenticated reverse proxy or API gateway",
				"--allowed-db-hosts",
				"--rate-limit-rps",
				"--rate-limit-burst",
				"RemoteAddr",
				"X-Forwarded-For",
				"4290",
			},
		},
		{
			path: "../../README_zh.md",
			want: []string{
				"无内置认证",
				"反向代理或 API 网关",
				"--allowed-db-hosts",
				"--rate-limit-rps",
				"--rate-limit-burst",
				"RemoteAddr",
				"X-Forwarded-For",
				"4290",
			},
		},
	}
	for _, doc := range docs {
		body, err := os.ReadFile(doc.path)
		if err != nil {
			t.Fatalf("read %s: %v", doc.path, err)
		}
		text := string(body)
		for _, want := range doc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s is missing documented security text %q", doc.path, want)
			}
		}
	}
}
