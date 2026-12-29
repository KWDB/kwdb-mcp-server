package server

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"github.com/mark3labs/mcp-go/mcp"
)

const testFixedDSN = "postgresql://reader@db.example.org:26257/data?sslmode=verify-full"
const testBearer = "Bearer abcdefghijklmnopqrstuvwxyz0123456789abcdefg"

func testTokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.token")
	if err := os.WriteFile(p, []byte(strings.TrimPrefix(testBearer, "Bearer ")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func startAuthenticatedServer(t *testing.T, c ServerConfig, sse bool, configure ...func(*Server)) string {
	t.Helper()
	s, err := CreateServerWithConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, setup := range configure {
		setup(s)
	}
	handler, shutdown, err := networkHandler(s, "127.0.0.1:0", HTTPOptions{AuthTokenFile: testTokenFile(t)}, sse)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Cleanup(shutdown)
	return srv.URL
}

func TestRequestScopedTargets(t *testing.T) {
	url := startAuthenticatedServer(t, ServerConfig{TargetMode: "request", TargetAuthorization: "delegated"}, false, func(s *Server) {
		s.AddTool(mcp.NewTool("destination"), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Database-URI") != "" || r.Header.Get("X-Admin-Base-URL") != "" {
				return nil, fmt.Errorf("unexpected raw headers")
			}
			target := ctxutil.Target(ctx)
			if target == nil {
				return nil, fmt.Errorf("missing request context")
			}
			return mcp.NewToolResultText(target.AdminURL), nil
		})
	}) + "/mcp"
	for i, host := range []string{"a.example.org", "b.example.org", ""} {
		h := modernHeaders("tools/call", "destination")
		want := ""
		if host != "" {
			h["X-Database-URI"] = "postgresql://reader@" + host + ":26257/data"
			want = "https://" + host + ":8443"
			h["X-Admin-Base-URL"] = want
		}
		code, headers, response := postJSONRPC(t, url, modernRequest(i+1, "tools/call", map[string]any{"name": "destination", "arguments": map[string]any{}}), h)
		if code != 200 || headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("code=%d cache=%s", code, headers.Get("Cache-Control"))
		}
		content := rpcResult(t, response)["content"].([]any)[0].(map[string]any)
		if content["text"] != want {
			t.Fatalf("unexpected destination: %v", content)
		}
	}
}

func TestAllowlistEndToEndHTTP(t *testing.T) {
	url := startAuthenticatedServer(t, ServerConfig{TargetMode: "request", AllowedDBHosts: "db.example.org:26257"}, false) + "/mcp"
	for _, method := range []string{"tools/call", "resources/read", "prompts/get"} {
		h := modernHeaders(method, "")
		h["X-Database-URI"] = "postgresql://reader@other.example.org:26257/data"
		status, _, _ := postJSONRPC(t, url, modernRequest(1, method, nil), h)
		if status != http.StatusForbidden {
			t.Errorf("%s: %d", method, status)
		}
	}
}

func TestFixedTargetsAndProxyHost(t *testing.T) {
	for _, hosts := range []string{"other.example.org", "https://db.example.org"} {
		if s, err := CreateServerWithConfig(ServerConfig{ConnectionString: testFixedDSN, AllowedDBHosts: hosts}); err == nil {
			_ = s.Close()
			t.Fatal("expected fixed target list mismatch or invalid list to reject startup")
		}
	}
	s, err := CreateServerWithConfig(ServerConfig{ConnectionString: testFixedDSN, AllowedDBHosts: "db.example.org:26257"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h, shutdown, err := networkHandler(s, "127.0.0.1:0", HTTPOptions{AuthTokenFile: testTokenFile(t), AllowedHosts: []string{"mcp.example.org"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	for host, want := range map[string]int{"mcp.example.org": 200, "localhost": 403} {
		req := httptest.NewRequest("POST", "http://"+host+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"proxy-test","version":"1"}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", testBearer)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("Host %s: got %d, want %d", host, w.Code, want)
		}
	}
}

func TestNetworkAuthentication(t *testing.T) {
	for _, sse := range []bool{false, true} {
		base := startAuthenticatedServer(t, ServerConfig{ConnectionString: testFixedDSN}, sse)
		paths := []string{"/mcp"}
		if sse {
			paths = []string{"/sse", "/message"}
		}
		for _, path := range paths {
			for _, method := range []string{"GET", "POST", "DELETE"} {
				req, _ := http.NewRequest(method, base+path, nil)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				if res.StatusCode != 401 || !strings.HasPrefix(res.Header.Get("WWW-Authenticate"), "Bearer") || res.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("%s %s: %v", method, path, res.StatusCode)
				}
			}
		}
	}
}

func TestStandaloneSSE(t *testing.T) {
	base := startAuthenticatedServer(t, ServerConfig{TargetMode: "request", TargetAuthorization: "delegated"}, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/sse", nil)
	req.Header.Set("Authorization", testBearer)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != "" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("SSE response %d %v", res.StatusCode, res.Header)
	}
	scan := bufio.NewScanner(res.Body)
	for scan.Scan() {
		if data, ok := strings.CutPrefix(scan.Text(), "data: "); ok {
			if !strings.HasPrefix(data, "/message?") {
				t.Fatal("expected relative message endpoint")
			}
			status, _, _ := postJSONRPC(t, base+data, map[string]any{"jsonrpc": "2.0", "method": "initialize", "id": 1, "params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}}}, nil)
			if status != 202 {
				t.Fatalf("message status=%d", status)
			}
			for scan.Scan() {
				if strings.Contains(scan.Text(), `"serverInfo"`) {
					return
				}
			}
			break
		}
	}
	t.Fatalf("missing initialization: %v", scan.Err())
}
