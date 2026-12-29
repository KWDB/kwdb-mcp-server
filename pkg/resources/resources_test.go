package resources

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
	"github.com/mark3labs/mcp-go/mcp"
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
	if code, _ := readError["code"].(float64); code != -32603 {
		t.Fatalf("templated resources/read error code = %v, want -32603: %#v", code, readError)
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

const resourceTestSecret = "{{PASSWORD_2s6hgzpy}}"

// TestResourceDirectoryIsStable verifies that registration only exposes the
// stable product resource and the two URI templates. It performs no database
// discovery, so the directory is identical with zero configured data sources.
func TestResourceDirectoryIsStable(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithResourceCapabilities(false, false))
	RegisterResources(s)

	resources := s.ListResources()
	if len(resources) != 1 {
		t.Fatalf("resources/list has %d concrete resources, want 1 stable resource: %#v", len(resources), resources)
	}
	if _, ok := resources["kwdb://product_info"]; !ok {
		t.Fatalf("resources/list missing kwdb://product_info: %#v", resources)
	}
	for uri := range resources {
		if strings.HasPrefix(uri, "kwdb://db_info/") || strings.HasPrefix(uri, "kwdb://table/") {
			t.Errorf("registration discovered concrete resource %q; directory must stay stable", uri)
		}
	}

	rawRequest, err := json.Marshal(modernRequest(1, "resources/templates/list", nil))
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	encoded, err := json.Marshal(s.HandleMessage(context.Background(), rawRequest))
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var response map[string]any
	if err := json.Unmarshal(encoded, &response); err != nil {
		t.Fatalf("decode response %q: %v", encoded, err)
	}
	templatesList := resultObject(t, response)
	templates, _ := templatesList["resourceTemplates"].([]any)
	if len(templates) != 2 {
		t.Fatalf("resources/templates/list has %d templates, want 2: %#v", len(templates), templates)
	}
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
}

// TestResourceHandlersRequireDatabaseTarget proves every DB-backed resource
// read fails before touching the database when the request carries no target
// (or only the legacy context URI). No credentials are echoed.
func TestResourceHandlersRequireDatabaseTarget(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithResourceCapabilities(false, false))
	RegisterResources(s)

	legacyDSN := "postgresql://legacy:" + resourceTestSecret + "@legacy.example.com:26257/kwdb?sslmode=disable"
	contexts := []struct {
		name string
		ctx  context.Context
	}{
		{name: "no target", ctx: context.Background()},
		{name: "nil target", ctx: ctxutil.WithTarget(context.Background(), nil)},
		{name: "empty DSN target", ctx: ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: "", Request: true})},
		{name: "legacy context URI only", ctx: ctxutil.WithDatabaseURI(context.Background(), legacyDSN)},
	}

	for _, tc := range contexts {
		t.Run(tc.name, func(t *testing.T) {
			resource := s.ListResources()["kwdb://product_info"]
			if resource == nil {
				t.Fatal("kwdb://product_info resource not registered")
			}
			_, err := resource.Handler(tc.ctx, mcp.ReadResourceRequest{})
			if err == nil {
				t.Fatal("product_info read succeeded without a database target")
			}
			if !strings.Contains(err.Error(), "failed to retrieve KWDB product information") ||
				!strings.Contains(err.Error(), "missing database target") {
				t.Errorf("product_info error = %q, want missing database target", err)
			}
			for _, leaked := range []string{resourceTestSecret, "legacy:"} {
				if strings.Contains(err.Error(), leaked) {
					t.Errorf("product_info error leaked credential material %q: %q", leaked, err)
				}
			}

			for _, res := range []struct {
				uri     string
				wantMsg string
			}{
				{uri: "kwdb://db_info/mydb", wantMsg: "failed to retrieve database information for 'mydb'"},
				{uri: "kwdb://table/mytable", wantMsg: "failed to get table schema for 'mytable'"},
			} {
				rawRequest, err := json.Marshal(modernRequest(1, "resources/read", map[string]any{"uri": res.uri}))
				if err != nil {
					t.Fatalf("marshal request: %v", err)
				}
				encoded, err := json.Marshal(s.HandleMessage(tc.ctx, rawRequest))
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
					t.Fatalf("%s read succeeded without a database target: %s", res.uri, encoded)
				}
				if decoded.Error.Code != -32603 {
					t.Errorf("%s error code = %d, want -32603: %#v", res.uri, decoded.Error.Code, decoded.Error)
				}
				if !strings.Contains(decoded.Error.Message, res.wantMsg) ||
					!strings.Contains(decoded.Error.Message, "missing database target") {
					t.Errorf("%s error = %q, want %q with missing database target", res.uri, decoded.Error.Message, res.wantMsg)
				}
				if strings.Contains(decoded.Error.Message, resourceTestSecret) {
					t.Errorf("%s error leaked DSN credentials: %q", res.uri, decoded.Error.Message)
				}
			}
		})
	}
}

// TestResourceHandlersUseRequestTarget stubs the target-aware DB lookups and
// proves product, database and table reads all consume the target bound to
// the request context (not the legacy context URI and not another request's
// target). It also proves the table read uses one target for columns,
// metadata and example queries.
func TestResourceHandlersUseRequestTarget(t *testing.T) {
	const (
		dsnA = "postgresql://a@db-a.example.com:26257/kwdb?sslmode=verify-full"
		dsnB = "postgresql://b@db-b.example.com:26257/kwdb?sslmode=verify-full"
	)

	origProduct := resourceGetProductInfo
	origDBInfo := resourceGetDatabaseInfoByName
	origColumns := resourceGetTableColumns
	origMetadata := resourceGetTableMetadata
	origExamples := resourceGetTableExampleQueries
	defer func() {
		resourceGetProductInfo = origProduct
		resourceGetDatabaseInfoByName = origDBInfo
		resourceGetTableColumns = origColumns
		resourceGetTableMetadata = origMetadata
		resourceGetTableExampleQueries = origExamples
	}()

	var seenProduct, seenDBInfo, seenColumns, seenMetadata, seenExamples []string
	label := func(ctx context.Context) (string, error) {
		tgt := ctxutil.Target(ctx)
		if tgt == nil || tgt.DSN == "" {
			return "", fmt.Errorf("lookup called without a database target")
		}
		switch tgt.DSN {
		case dsnA:
			return "target-a", nil
		case dsnB:
			return "target-b", nil
		default:
			return "", fmt.Errorf("lookup called with an unexpected target")
		}
	}

	resourceGetProductInfo = func(ctx context.Context) (db.ProductInfo, error) {
		l, err := label(ctx)
		if err != nil {
			return db.ProductInfo{}, err
		}
		seenProduct = append(seenProduct, l)
		return db.ProductInfo{ProductName: "product-" + l}, nil
	}
	resourceGetDatabaseInfoByName = func(ctx context.Context, dbName string) (db.DatabaseInfo, error) {
		l, err := label(ctx)
		if err != nil {
			return db.DatabaseInfo{}, err
		}
		seenDBInfo = append(seenDBInfo, l)
		return db.DatabaseInfo{Name: dbName, EngineType: "engine-" + l}, nil
	}
	resourceGetTableColumns = func(ctx context.Context, tableName string) ([]map[string]interface{}, error) {
		l, err := label(ctx)
		if err != nil {
			return nil, err
		}
		seenColumns = append(seenColumns, l)
		return []map[string]interface{}{{"column_name": "col-" + l}}, nil
	}
	resourceGetTableMetadata = func(ctx context.Context, tableName string) (map[string]interface{}, error) {
		l, err := label(ctx)
		if err != nil {
			return nil, err
		}
		seenMetadata = append(seenMetadata, l)
		return map[string]interface{}{"table_type": "base-" + l}, nil
	}
	resourceGetTableExampleQueries = func(ctx context.Context, tableName string) (map[string][]string, error) {
		l, err := label(ctx)
		if err != nil {
			return nil, err
		}
		seenExamples = append(seenExamples, l)
		return map[string][]string{"read": {"SELECT * FROM " + l}, "write": {}}, nil
	}

	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithResourceCapabilities(false, false))
	RegisterResources(s)

	// Each context also carries a legacy URI for the other target; the
	// handler must use only ctxutil.Target.
	ctxA := ctxutil.WithTarget(ctxutil.WithDatabaseURI(context.Background(), dsnB), &ctxutil.Resolved{DSN: dsnA, Request: true})
	ctxB := ctxutil.WithTarget(ctxutil.WithDatabaseURI(context.Background(), dsnA), &ctxutil.Resolved{DSN: dsnB, Request: true})

	product := s.ListResources()["kwdb://product_info"]
	contents, err := product.Handler(ctxA, mcp.ReadResourceRequest{})
	if err != nil {
		t.Fatalf("product_info with target failed: %v", err)
	}
	if len(contents) != 1 {
		t.Fatalf("product_info returned %d contents, want 1", len(contents))
	}
	if text, ok := contents[0].(mcp.TextResourceContents); !ok || !strings.Contains(text.Text, "product-target-a") {
		t.Errorf("product_info content = %#v, want target-a result", contents[0])
	}

	readResource := func(ctx context.Context, uri string) string {
		t.Helper()
		rawRequest, err := json.Marshal(modernRequest(1, "resources/read", map[string]any{"uri": uri}))
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		encoded, err := json.Marshal(s.HandleMessage(ctx, rawRequest))
		if err != nil {
			t.Fatalf("marshal response: %v", err)
		}
		var response map[string]any
		if err := json.Unmarshal(encoded, &response); err != nil {
			t.Fatalf("decode response %q: %v", encoded, err)
		}
		result := resultObject(t, response)
		rawContents, _ := result["contents"].([]any)
		if len(rawContents) != 1 {
			t.Fatalf("%s returned %d contents, want 1: %#v", uri, len(rawContents), result)
		}
		content, _ := rawContents[0].(map[string]any)
		text, _ := content["text"].(string)
		return text
	}

	dbInfoText := readResource(ctxB, "kwdb://db_info/mydb")
	if !strings.Contains(dbInfoText, "engine-target-b") {
		t.Errorf("db_info content = %q, want target-b result", dbInfoText)
	}

	tableText := readResource(ctxA, "kwdb://table/mytable")
	for _, want := range []string{"col-target-a", "base-target-a", "SELECT * FROM target-a"} {
		if !strings.Contains(tableText, want) {
			t.Errorf("table content = %q, want %q", tableText, want)
		}
	}
	if strings.Contains(tableText, "target-b") {
		t.Errorf("table content used the wrong target: %q", tableText)
	}

	wantSeen := func(name string, got []string, want string) {
		t.Helper()
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s lookups saw targets %v, want [%s]", name, got, want)
		}
	}
	wantSeen("product", seenProduct, "target-a")
	wantSeen("db_info", seenDBInfo, "target-b")
	wantSeen("columns", seenColumns, "target-a")
	wantSeen("metadata", seenMetadata, "target-a")
	wantSeen("examples", seenExamples, "target-a")
}
