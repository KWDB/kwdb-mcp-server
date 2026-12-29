package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"strings"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestValidateRateLimit(t *testing.T) {
	cases := []struct {
		name    string
		rps     float64
		burst   int
		wantErr bool
	}{
		{name: "zero disables even with zero burst", rps: 0, burst: 0},
		{name: "zero disables with positive burst", rps: 0, burst: 40},
		{name: "valid positive rps and burst", rps: 20, burst: 40},
		{name: "fractional rps is allowed", rps: 0.5, burst: 1},
		{name: "negative rps", rps: -1, burst: 40, wantErr: true},
		{name: "NaN rps", rps: math.NaN(), burst: 40, wantErr: true},
		{name: "Inf rps", rps: math.Inf(1), burst: 40, wantErr: true},
		{name: "negative burst", rps: 0, burst: -1, wantErr: true},
		{name: "positive rps requires burst", rps: 20, burst: 0, wantErr: true},
		{name: "positive rps rejects negative burst", rps: 20, burst: -5, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRateLimit(tc.rps, tc.burst)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateRateLimit(%v, %d) = nil, want error", tc.rps, tc.burst)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateRateLimit(%v, %d) = %v, want nil", tc.rps, tc.burst, err)
			}
		})
	}
}

func TestRateLimitExceededCodeIsNotReserved(t *testing.T) {
	if RateLimitExceededCode >= -32768 && RateLimitExceededCode <= -32000 {
		t.Fatalf("RateLimitExceededCode %d falls inside the JSON-RPC reserved range -32768..-32000", RateLimitExceededCode)
	}
	if RateLimitExceededCode == mcpserver.RateLimitExceededCode {
		t.Fatalf("RateLimitExceededCode must not reuse the SDK default %d", mcpserver.RateLimitExceededCode)
	}
	if RateLimitExceededCode != 4290 {
		t.Errorf("RateLimitExceededCode = %d, want documented application code 4290", RateLimitExceededCode)
	}

	rpcErr := RateLimitExceededError{}.JSONRPCError()
	if rpcErr.Error.Code != RateLimitExceededCode {
		t.Errorf("JSONRPCError code = %d, want %d", rpcErr.Error.Code, RateLimitExceededCode)
	}
	if rpcErr.Error.Code == -32029 {
		t.Error("JSONRPCError emitted the reserved -32029 default")
	}
	if !strings.Contains(rpcErr.Error.Message, "rate limit exceeded") {
		t.Errorf("JSONRPCError message = %q, want rate limit text", rpcErr.Error.Message)
	}

	// mcp-go's NewHandlerError marks the error as safe to expose with its
	// custom JSON-RPC payload.
	handlerErr := mcpserver.NewHandlerError(RateLimitExceededError{})
	if handlerErr == nil {
		t.Fatal("NewHandlerError returned nil")
	}
}

func TestCreateServerRejectsInvalidGuardConfig(t *testing.T) {
	cases := []struct {
		name   string
		config ServerConfig
	}{
		{name: "invalid allowlist entry", config: ServerConfig{AllowedDBHosts: "http://db.example.com"}},
		{name: "negative rate limit rps", config: ServerConfig{RateLimitRPS: -1, RateLimitBurst: 40}},
		{name: "positive rps without burst", config: ServerConfig{RateLimitRPS: 20, RateLimitBurst: 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := CreateServerWithConfig(tc.config)
			if err == nil {
				_ = s.Close()
				t.Fatal("CreateServerWithConfig accepted invalid guard config")
			}
		})
	}
}

func TestEmptyAllowlistLogsWarning(t *testing.T) {
	var buf bytes.Buffer
	original := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(original)

	s, err := CreateServer("")
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	defer func() { _ = s.Close() }()

	output := buf.String()
	if !strings.Contains(output, "WARNING") || !strings.Contains(output, "allowlist is empty") {
		t.Fatalf("startup log missing empty-allowlist warning: %q", output)
	}
	if !strings.Contains(output, "all client-supplied target hosts are allowed") {
		t.Fatalf("startup log should explain allow-all behavior: %q", output)
	}
}

// callToolWithContext invokes tools/call through the in-process dispatcher
// with an explicit context, allowing tests to install the same client-IP
// context value that ServeHTTPWithOptions's HTTPContextFunc injects.
func callToolWithContext(t *testing.T, s *mcpserver.MCPServer, ctx context.Context, id int) map[string]any {
	t.Helper()
	body := modernRequest(id, "tools/call", map[string]any{
		"name":      "read-query",
		"arguments": map[string]any{"sql": "SELECT 1"},
	})
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	response := s.HandleMessage(ctx, raw)
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode response %q: %v", encoded, err)
	}
	return decoded
}

func assertToolCallAdmitted(t *testing.T, response map[string]any) {
	t.Helper()
	if _, hasError := response["error"]; hasError {
		t.Fatalf("tools/call was unexpectedly denied: %#v", response)
	}
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("admitted tools/call has no result object: %#v", response)
	}
	// The tool itself reports the missing X-Database-URI as a tool result,
	// which proves the request got past the rate limiter without touching a
	// database.
	if isError, _ := result["isError"].(bool); !isError {
		t.Fatalf("expected the stateless read-query tool error result, got %#v", result)
	}
}

func assertRateLimited(t *testing.T, response map[string]any) {
	t.Helper()
	errObject, ok := response["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected JSON-RPC error for denied call, got %#v", response)
	}
	code, ok := errObject["code"].(float64)
	if !ok {
		t.Fatalf("error code is not numeric: %#v", response)
	}
	if int(code) != RateLimitExceededCode {
		t.Fatalf("denial code = %v, want application code %d (not the reserved SDK default %d)",
			code, RateLimitExceededCode, mcpserver.RateLimitExceededCode)
	}
	if int(code) == -32029 {
		t.Fatal("denial used the reserved -32029 code")
	}
	message, _ := errObject["message"].(string)
	if !strings.Contains(message, "rate limit exceeded") {
		t.Errorf("denial message = %q, want rate limit text", message)
	}
}

// TestToolRateLimitPerClientIPKey proves the limiter is keyed by the client
// IP carried in context: exhausting one IP's bucket does not affect another
// IP, while calls with no IP (stdio or any transport without a key) share a
// single bucket.
func TestToolRateLimitPerClientIPKey(t *testing.T) {
	s, err := CreateServerWithConfig(ServerConfig{RateLimitRPS: 0.001, RateLimitBurst: 1})
	if err != nil {
		t.Fatalf("CreateServerWithConfig: %v", err)
	}
	defer func() { _ = s.Close() }()

	clientA := netguard.WithClientIP(context.Background(), "198.51.100.10")
	clientB := netguard.WithClientIP(context.Background(), "198.51.100.11")

	// First call from client A consumes its only burst token.
	assertToolCallAdmitted(t, callToolWithContext(t, s, clientA, 1))
	// Second call from the same IP is denied with the custom code.
	assertRateLimited(t, callToolWithContext(t, s, clientA, 2))
	// Client B still has its own bucket.
	assertToolCallAdmitted(t, callToolWithContext(t, s, clientB, 3))

	// No client IP (stdio / unsupported transport) shares one bucket.
	assertToolCallAdmitted(t, callToolWithContext(t, s, context.Background(), 4))
	assertRateLimited(t, callToolWithContext(t, s, context.Background(), 5))
}

// TestToolRateLimitHTTPIgnoresForwardedFor starts a real Streamable HTTP
// server, exhausts the burst, and proves:
//   - the third tools/call is denied with application code 4290, never -32029;
//   - varying X-Forwarded-For does not create new buckets (the header is not
//     trusted for the rate-limit key);
//   - non-tools/call methods are not rate limited by the SDK hook.
func TestToolRateLimitHTTPIgnoresForwardedFor(t *testing.T) {
	s, err := CreateServerWithConfig(ServerConfig{RateLimitRPS: 0.001, RateLimitBurst: 2})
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

	toolCall := func(id int, forwardedFor string) map[string]any {
		headers := modernHeaders("tools/call", "read-query")
		headers["X-Forwarded-For"] = forwardedFor
		status, _, response := postJSONRPC(t, url, modernRequest(id, "tools/call", map[string]any{
			"name":      "read-query",
			"arguments": map[string]any{"sql": "SELECT 1"},
		}), headers)
		if status != http.StatusOK {
			t.Fatalf("HTTP status = %d, want 200; response=%#v", status, response)
		}
		return response
	}

	// Two admitted calls with different spoofed forwarding headers.
	assertToolCallAdmitted(t, toolCall(1, "203.0.113.1"))
	assertToolCallAdmitted(t, toolCall(2, "203.0.113.2"))
	// Still the same direct peer (127.0.0.1), so the third call is denied
	// even with a fresh X-Forwarded-For value.
	assertRateLimited(t, toolCall(3, "203.0.113.3"))

	// Other methods are not limited even after the tools bucket is empty.
	status, _, listResponse := postJSONRPC(t, url, modernRequest(4, "tools/list", nil), modernHeaders("tools/list", ""))
	if status != http.StatusOK {
		t.Fatalf("tools/list HTTP status = %d, want 200", status)
	}
	if _, hasError := listResponse["error"]; hasError {
		t.Fatalf("tools/list must not be rate limited: %#v", listResponse)
	}
}

// TestRateLimitDisabledByDefault verifies the library defaults preserve the
// historical unlimited behavior; the CLI opts into 20 rps / burst 40.
func TestRateLimitDisabledByDefault(t *testing.T) {
	if DefaultRateLimitRPS != 20 || DefaultRateLimitBurst != 40 {
		t.Fatalf("CLI defaults = (%v, %d), want (20, 40)", DefaultRateLimitRPS, DefaultRateLimitBurst)
	}
	s, err := CreateServer("")
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	defer func() { _ = s.Close() }()

	// With no limiter installed, many tools/call requests on the shared
	// no-key context all pass admission.
	for i := 0; i < 10; i++ {
		assertToolCallAdmitted(t, callToolWithContext(t, s, context.Background(), i+1))
	}
}

// TestNoBuiltInAuthenticationHTTP shows that the server itself does not
// enforce authentication: a request without any Authorization header reaches
// the MCP tool handler and returns an ordinary tool result. Authentication is
// delegated to the gateway/reverse proxy in front of this server (see README
// security notes).
func TestNoBuiltInAuthenticationHTTP(t *testing.T) {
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

	// Deliberately no Authorization header and no credentials of any kind.
	status, _, response := postJSONRPC(t, url, modernRequest(1, "tools/call", map[string]any{
		"name":      "read-query",
		"arguments": map[string]any{"sql": "SELECT 1"},
	}), modernHeaders("tools/call", "read-query"))
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		t.Fatalf("server enforced an HTTP auth challenge itself (status %d); auth must be gateway-delegated", status)
	}
	if status != http.StatusOK {
		t.Fatalf("unauthenticated request HTTP status = %d, want 200 to reach MCP handler; response=%#v", status, response)
	}
	if _, hasError := response["error"]; hasError {
		t.Fatalf("unauthenticated request was rejected by a JSON-RPC auth error: %#v", response)
	}
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("unauthenticated request did not reach tool handler: %#v", response)
	}
	if isError, _ := result["isError"].(bool); !isError {
		t.Fatalf("expected tool-level missing-header error result, got %#v", result)
	}
}
