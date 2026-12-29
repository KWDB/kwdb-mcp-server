package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

const protocolV2026 = "2026-07-28"

func modernRequest(id any, method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    protocolV2026,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name":    "protocol-conformance-test",
			"version": "1.0.0",
		},
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
}

func modernHeaders(method, name string) map[string]string {
	headers := map[string]string{
		"MCP-Protocol-Version": protocolV2026,
		"Mcp-Method":           method,
	}
	if name != "" {
		headers["Mcp-Name"] = name
	}
	return headers
}

func postJSONRPC(t *testing.T, url string, body map[string]any, headers map[string]string) (int, http.Header, map[string]any) {
	t.Helper()
	rawBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var decoded map[string]any
	if len(rawResp) > 0 && strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(rawResp, &decoded); err != nil {
			t.Fatalf("decode response %q: %v", rawResp, err)
		}
	}
	return resp.StatusCode, resp.Header, decoded
}

func startProtocolHTTPServer(t *testing.T) string {
	t.Helper()
	s, err := CreateServer("")
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	t.Cleanup(Cleanup)

	addr := reserveLocalAddress(t)
	go func() {
		if err := ServeHTTPWithOptions(s, addr, HTTPOptions{}); err != nil && !strings.Contains(err.Error(), "Server closed") {
			t.Errorf("ServeHTTPWithOptions: %v", err)
		}
	}()
	return waitForHTTPServer(t, addr) + "/mcp"
}

func rpcResult(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result object: %#v", response)
	}
	return result
}

func rpcErrorCode(t *testing.T, response map[string]any) float64 {
	t.Helper()
	errObject, ok := response["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error object: %#v", response)
	}
	code, ok := errObject["code"].(float64)
	if !ok {
		t.Fatalf("error code is not a number: %#v", response)
	}
	return code
}

func requireModernMetadata(t *testing.T, result map[string]any, wantScope string) {
	t.Helper()
	requireModernResultMetadata(t, result)
	if got := result["cacheScope"]; got != wantScope {
		t.Fatalf("cacheScope = %#v, want %s", got, wantScope)
	}
	ttl, ok := result["ttlMs"].(float64)
	if !ok || ttl < 0 {
		t.Fatalf("ttlMs = %#v, want non-negative number", result["ttlMs"])
	}
}

func requireModernResultMetadata(t *testing.T, result map[string]any) {
	t.Helper()
	if got := result["resultType"]; got != "complete" {
		t.Fatalf("resultType = %#v, want complete", got)
	}
	meta, ok := result["_meta"].(map[string]any)
	if !ok {
		t.Fatalf("result has no _meta: %#v", result)
	}
	serverInfo, ok := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if !ok || serverInfo["name"] == "" || serverInfo["version"] == "" {
		t.Fatalf("result has no serverInfo metadata: %#v", meta)
	}
}

func TestModernDiscoverAndListShape(t *testing.T) {
	url := startProtocolHTTPServer(t)

	status, headers, discover := postJSONRPC(t, url,
		modernRequest(1, "server/discover", nil),
		modernHeaders("server/discover", ""))
	if status != http.StatusOK {
		t.Fatalf("server/discover status = %d, want 200: %#v", status, discover)
	}
	if sessionID := headers.Get("Mcp-Session-Id"); sessionID != "" {
		t.Fatalf("server/discover returned Mcp-Session-Id %q", sessionID)
	}
	discoverResult := rpcResult(t, discover)
	requireModernMetadata(t, discoverResult, "public")
	versions, ok := discoverResult["supportedVersions"].([]any)
	if !ok || len(versions) == 0 || versions[0] != protocolV2026 {
		t.Fatalf("supportedVersions = %#v, want %s first", discoverResult["supportedVersions"], protocolV2026)
	}
	capabilities, ok := discoverResult["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities = %#v", discoverResult["capabilities"])
	}
	for _, capability := range []string{"tools", "resources", "prompts"} {
		if _, present := capabilities[capability].(map[string]any); !present {
			t.Errorf("capability %q missing from discover result: %#v", capability, capabilities)
		}
	}
	if _, present := capabilities["logging"]; present {
		t.Errorf("deprecated logging capability must not be advertised: %#v", capabilities)
	}
	if resourcesCap, ok := capabilities["resources"].(map[string]any); ok {
		for _, unsupported := range []string{"subscribe", "listChanged"} {
			if enabled, _ := resourcesCap[unsupported].(bool); enabled {
				t.Errorf("resources.%s advertised without an implementation: %#v", unsupported, resourcesCap)
			}
		}
	}

	cacheableMethods := []struct {
		method string
		params map[string]any
	}{
		{method: "tools/list"},
		{method: "prompts/list"},
		{method: "resources/list"},
		{method: "resources/templates/list"},
	}
	for _, tc := range cacheableMethods {
		t.Run(tc.method, func(t *testing.T) {
			status, headers, response := postJSONRPC(t, url,
				modernRequest(2, tc.method, tc.params),
				modernHeaders(tc.method, ""))
			if status != http.StatusOK {
				t.Fatalf("%s status = %d, want 200: %#v", tc.method, status, response)
			}
			if sessionID := headers.Get("Mcp-Session-Id"); sessionID != "" {
				t.Fatalf("%s returned Mcp-Session-Id %q", tc.method, sessionID)
			}
			result := rpcResult(t, response)
			requireModernMetadata(t, result, "public")
		})
	}

	status, _, toolsResponse := postJSONRPC(t, url,
		modernRequest(3, "tools/list", nil),
		modernHeaders("tools/list", ""))
	if status != http.StatusOK {
		t.Fatalf("tools/list status = %d: %#v", status, toolsResponse)
	}
	toolsResult := rpcResult(t, toolsResponse)
	requireModernMetadata(t, toolsResult, "public")
	tools, ok := toolsResult["tools"].([]any)
	if !ok || len(tools) != 4 {
		t.Fatalf("tools/list returned %#v, want 4 tools", toolsResult["tools"])
	}
}

func TestModernHTTPHeaderValidation(t *testing.T) {
	url := startProtocolHTTPServer(t)

	t.Run("missing method header", func(t *testing.T) {
		status, _, response := postJSONRPC(t, url,
			modernRequest(1, "tools/list", nil),
			map[string]string{"MCP-Protocol-Version": protocolV2026})
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32020 {
			t.Fatalf("status/code = %d/%v, want 400/-32020: %#v", status, response["error"], response)
		}
	})

	t.Run("mismatched method header", func(t *testing.T) {
		status, _, response := postJSONRPC(t, url,
			modernRequest(1, "tools/list", nil),
			modernHeaders("tools/call", "read-query"))
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32020 {
			t.Fatalf("status/code = %d/%v, want 400/-32020: %#v", status, response["error"], response)
		}
	})

	t.Run("missing name header", func(t *testing.T) {
		status, _, response := postJSONRPC(t, url,
			modernRequest(1, "tools/call", map[string]any{"name": "read-query", "arguments": map[string]any{"sql": "SELECT 1"}}),
			modernHeaders("tools/call", ""))
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32020 {
			t.Fatalf("status/code = %d/%v, want 400/-32020: %#v", status, response["error"], response)
		}
	})

	t.Run("mismatched name header", func(t *testing.T) {
		status, _, response := postJSONRPC(t, url,
			modernRequest(1, "tools/call", map[string]any{"name": "read-query", "arguments": map[string]any{"sql": "SELECT 1"}}),
			modernHeaders("tools/call", "write-query"))
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32020 {
			t.Fatalf("status/code = %d/%v, want 400/-32020: %#v", status, response["error"], response)
		}
	})

	t.Run("missing protocol version header", func(t *testing.T) {
		status, _, response := postJSONRPC(t, url,
			modernRequest(1, "tools/list", nil),
			map[string]string{"Mcp-Method": "tools/list"})
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32020 {
			t.Fatalf("status/code = %d/%v, want 400/-32020: %#v", status, response["error"], response)
		}
	})

	t.Run("protocol version header mismatch", func(t *testing.T) {
		status, _, response := postJSONRPC(t, url,
			modernRequest(1, "tools/list", nil),
			map[string]string{"MCP-Protocol-Version": "2025-11-25", "Mcp-Method": "tools/list"})
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32020 {
			t.Fatalf("status/code = %d/%v, want 400/-32020: %#v", status, response["error"], response)
		}
	})

	t.Run("unsupported protocol version", func(t *testing.T) {
		body := modernRequest(1, "tools/list", nil)
		params := body["params"].(map[string]any)
		meta := params["_meta"].(map[string]any)
		meta["io.modelcontextprotocol/protocolVersion"] = "1999-01-01"
		status, _, response := postJSONRPC(t, url, body,
			map[string]string{"MCP-Protocol-Version": "1999-01-01", "Mcp-Method": "tools/list"})
		if status != http.StatusBadRequest || rpcErrorCode(t, response) != -32022 {
			t.Fatalf("status/code = %d/%v, want 400/-32022: %#v", status, response["error"], response)
		}
	})

	t.Run("session header ignored and tool error is modern", func(t *testing.T) {
		headers := modernHeaders("tools/call", "read-query")
		headers["Mcp-Session-Id"] = "mcp-session-00000000-0000-0000-0000-000000000000"
		status, responseHeaders, response := postJSONRPC(t, url,
			modernRequest(1, "tools/call", map[string]any{"name": "read-query", "arguments": map[string]any{"sql": "SELECT 1"}}),
			headers)
		if status != http.StatusOK {
			t.Fatalf("tools/call status = %d, want 200: %#v", status, response)
		}
		if got := responseHeaders.Get("Mcp-Session-Id"); got != "" {
			t.Fatalf("server returned Mcp-Session-Id %q for modern request", got)
		}
		result := rpcResult(t, response)
		requireModernResultMetadata(t, result)
		if isError, _ := result["isError"].(bool); !isError {
			t.Fatalf("tools/call isError = %#v, want true: %#v", result["isError"], result)
		}
	})
}

func TestModernHTTPGetAndDeleteReturnMethodNotAllowed(t *testing.T) {
	url := startProtocolHTTPServer(t)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequest(method, url, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("MCP-Protocol-Version", protocolV2026)
			req.Header.Set("Mcp-Method", "tools/list")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s /mcp: %v", method, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("%s /mcp status = %d, want 405: %s", method, resp.StatusCode, body)
			}
		})
	}
}

func TestModernResourceNotFoundUsesInvalidParams(t *testing.T) {
	url := startProtocolHTTPServer(t)

	status, _, response := postJSONRPC(t, url,
		modernRequest(1, "resources/read", map[string]any{"uri": "kwdb://nonexistent/resource"}),
		modernHeaders("resources/read", "kwdb://nonexistent/resource"))
	if status != http.StatusBadRequest {
		t.Fatalf("resources/read status = %d, want 400: %#v", status, response)
	}
	if code := rpcErrorCode(t, response); code != -32602 {
		t.Fatalf("resources/read error code = %v, want -32602: %#v", code, response)
	}
}

func TestLegacyInitializeStillSupportedOnSameEndpoint(t *testing.T) {
	url := startProtocolHTTPServer(t)

	initBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "legacy-test", "version": "1.0.0"},
		},
	}
	status, headers, initResponse := postJSONRPC(t, url, initBody, nil)
	if status != http.StatusOK {
		t.Fatalf("legacy initialize status = %d: %#v", status, initResponse)
	}
	sessionID := headers.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("legacy initialize did not return Mcp-Session-Id")
	}
	initResult := rpcResult(t, initResponse)
	if got := initResult["protocolVersion"]; got != "2025-06-18" {
		t.Fatalf("legacy negotiated version = %#v, want 2025-06-18", got)
	}
	if _, present := initResult["resultType"]; present {
		t.Fatalf("legacy initialize unexpectedly contains modern resultType: %#v", initResult)
	}

	status, _, toolsResponse := postJSONRPC(t, url,
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}},
		map[string]string{"Mcp-Session-Id": sessionID, "MCP-Protocol-Version": "2025-06-18"})
	if status != http.StatusOK {
		t.Fatalf("legacy tools/list status = %d: %#v", status, toolsResponse)
	}
	toolsResult := rpcResult(t, toolsResponse)
	if _, present := toolsResult["resultType"]; present {
		t.Fatalf("legacy tools/list unexpectedly contains modern resultType: %#v", toolsResult)
	}
	if tools, ok := toolsResult["tools"].([]any); !ok || len(tools) != 4 {
		t.Fatalf("legacy tools/list returned %#v, want 4 tools", toolsResult["tools"])
	}
}

func TestModernStdioDiscoverWithoutInitialize(t *testing.T) {
	s, err := CreateServer("")
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	t.Cleanup(Cleanup)

	requests := []map[string]any{
		modernRequest(1, "server/discover", nil),
		modernRequest(2, "tools/list", nil),
	}
	var input strings.Builder
	for _, request := range requests {
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		input.Write(raw)
		input.WriteByte('\n')
	}

	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stdio := mcpserver.NewStdioServer(s)
	if err := stdio.Listen(ctx, strings.NewReader(input.String()), &output); err != nil {
		t.Fatalf("stdio Listen: %v", err)
	}

	responses := make(map[float64]map[string]any)
	scanner := bufio.NewScanner(&output)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var response map[string]any
		if err := json.Unmarshal(line, &response); err != nil {
			t.Fatalf("stdout contains a non-JSON-RPC line %q: %v", line, err)
		}
		id, ok := response["id"].(float64)
		if !ok {
			t.Fatalf("stdio response has no numeric id: %#v", response)
		}
		responses[id] = response
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan stdout: %v", err)
	}
	if len(responses) != 2 {
		t.Fatalf("stdio returned %d responses, want 2: %#v", len(responses), responses)
	}

	discoverResult := rpcResult(t, responses[1])
	requireModernMetadata(t, discoverResult, "public")
	toolsResult := rpcResult(t, responses[2])
	requireModernMetadata(t, toolsResult, "public")
}
