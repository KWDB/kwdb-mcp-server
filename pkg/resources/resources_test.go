package resources

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestRegisterResources(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithResourceCapabilities(false, false))
	RegisterResources(s)

	requests := []map[string]any{
		modernRequest(1, "resources/list", nil),
		modernRequest(2, "resources/templates/list", nil),
		modernRequest(3, "resources/read", map[string]any{"uri": "kwdb://table/missing"}),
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
	if err := mcpserver.NewStdioServer(s).Listen(ctx, strings.NewReader(input.String()), &output); err != nil {
		t.Fatalf("stdio Listen: %v", err)
	}

	responses := make(map[float64]map[string]any)
	scanner := bufio.NewScanner(&output)
	for scanner.Scan() {
		if line := bytes.TrimSpace(scanner.Bytes()); len(line) > 0 {
			var response map[string]any
			if err := json.Unmarshal(line, &response); err != nil {
				t.Fatalf("non-JSON response %q: %v", line, err)
			}
			id, ok := response["id"].(float64)
			if !ok {
				t.Fatalf("response has no numeric id: %#v", response)
			}
			responses[id] = response
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan response: %v", err)
	}
	if len(responses) != 3 {
		t.Fatalf("got %d responses, want 3: %#v", len(responses), responses)
	}

	resourcesList := resultObject(t, responses[1])
	resources, _ := resourcesList["resources"].([]any)
	resourceURIs := make(map[string]bool, len(resources))
	for _, rawResource := range resources {
		resource, _ := rawResource.(map[string]any)
		uri, _ := resource["uri"].(string)
		resourceURIs[uri] = true
		if strings.Contains(uri, "{") || strings.Contains(uri, "}") {
			t.Errorf("resources/list contains a URI template instead of a concrete resource: %q", uri)
		}
	}
	if !resourceURIs["kwdb://product_info"] {
		t.Errorf("resources/list does not contain kwdb://product_info: %#v", resourceURIs)
	}

	templatesList := resultObject(t, responses[2])
	templates, _ := templatesList["resourceTemplates"].([]any)
	templateURIs := make(map[string]bool, len(templates))
	for _, rawTemplate := range templates {
		template, _ := rawTemplate.(map[string]any)
		uri, _ := template["uriTemplate"].(string)
		templateURIs[uri] = true
	}
	for _, wantURI := range []string{"kwdb://db_info/{database_name}", "kwdb://table/{table_name}"} {
		if !templateURIs[wantURI] {
			t.Errorf("resources/templates/list does not contain %q: %#v", wantURI, templateURIs)
		}
	}

	readError, ok := responses[3]["error"].(map[string]any)
	if !ok {
		t.Fatalf("templated resources/read returned no error: %#v", responses[3])
	}
	if code, _ := readError["code"].(float64); code == -32002 {
		t.Fatalf("templated resources/read fell through to -32002 instead of matching the template: %#v", readError)
	}
	message, _ := readError["message"].(string)
	if !strings.Contains(message, "failed to get table schema") {
		t.Fatalf("templated resources/read error = %q, want the table handler error", message)
	}
}

func modernRequest(id any, method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
}

func resultObject(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result: %#v", response)
	}
	return result
}
