package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
)

// Synthetic tokens for tests only; never use real credentials here.
var (
	guardTestToken        = strings.Repeat("0123456789abcdef", 4)
	guardTestTokenRotated = strings.Repeat("fedcba9876543210", 4)
)

func guardWriteTokenFile(t *testing.T, content string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	// os.WriteFile applies the process umask; set the exact mode under test.
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod token file: %v", err)
	}
	return path
}

func guardDefaultTokenFile(t *testing.T) string {
	t.Helper()
	return guardWriteTokenFile(t, guardTestToken+"\n", 0o600)
}

func guardMustMiddleware(t *testing.T, addr string, opts HTTPOptions) func(http.Handler) http.Handler {
	t.Helper()
	if opts.AuthTokenFile == "" {
		opts.AuthTokenFile = guardDefaultTokenFile(t)
	}
	middleware, err := newGuard(addr, opts)
	if err != nil {
		t.Fatalf("newGuard(%q): %v", addr, err)
	}
	return middleware
}

func guardTestRequest(method, host, body, token string) *http.Request {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8080/mcp", reader)
	req.Host = host
	req.RemoteAddr = "203.0.113.7:43210"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func guardTestHandler(calls *int, check func(*http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			*calls = *calls + 1
		}
		if check != nil {
			check(r)
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func guardVaryContains(header http.Header, want string) bool {
	for _, value := range header.Values("Vary") {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

func guardAnyHeaderValueContains(header http.Header, needle string) bool {
	for name, values := range header {
		for _, value := range values {
			if strings.Contains(name+": "+value, needle) {
				return true
			}
		}
	}
	return false
}

func TestNewGuardStartupValidation(t *testing.T) {
	tokenFile := guardDefaultTokenFile(t)
	tlsConfig := &HTTPTLSConfig{CertFile: "cert.pem", KeyFile: "key.pem"}

	tests := []struct {
		name    string
		addr    string
		opts    HTTPOptions
		wantErr string
	}{
		{
			name: "loopback plaintext",
			addr: "127.0.0.1:8080",
			opts: HTTPOptions{AuthTokenFile: tokenFile},
		},
		{
			name: "loopback IPv6 plaintext",
			addr: "[::1]:8080",
			opts: HTTPOptions{AuthTokenFile: tokenFile},
		},
		{
			name: "loopback TLS",
			addr: "127.0.0.1:8080",
			opts: HTTPOptions{TLS: tlsConfig, AuthTokenFile: tokenFile},
		},
		{
			name: "non-loopback TLS with allowed hosts",
			addr: "0.0.0.0:8443",
			opts: HTTPOptions{
				TLS:           tlsConfig,
				AllowedHosts:  []string{"mcp.example.com"},
				AuthTokenFile: tokenFile,
			},
		},
		{
			name:    "all interfaces plaintext",
			addr:    ":8080",
			opts:    HTTPOptions{AuthTokenFile: tokenFile},
			wantErr: "tls",
		},
		{
			name:    "wildcard bind plaintext",
			addr:    "0.0.0.0:8080",
			opts:    HTTPOptions{AuthTokenFile: tokenFile},
			wantErr: "tls",
		},
		{
			name:    "hostname bind plaintext is non-loopback",
			addr:    "localhost:8080",
			opts:    HTTPOptions{AuthTokenFile: tokenFile},
			wantErr: "tls",
		},
		{
			name:    "remote IP plaintext",
			addr:    "192.0.2.10:8080",
			opts:    HTTPOptions{AuthTokenFile: tokenFile},
			wantErr: "tls",
		},
		{
			name: "non-loopback TLS without allowed hosts",
			addr: "0.0.0.0:8443",
			opts: HTTPOptions{
				TLS:           tlsConfig,
				AuthTokenFile: tokenFile,
			},
			wantErr: "allowed-hosts",
		},
		{
			name:    "TLS certificate without key",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{TLS: &HTTPTLSConfig{CertFile: "cert.pem"}, AuthTokenFile: tokenFile},
			wantErr: "tls",
		},
		{
			name:    "TLS key without certificate",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{TLS: &HTTPTLSConfig{KeyFile: "key.pem"}, AuthTokenFile: tokenFile},
			wantErr: "tls",
		},
		{
			name:    "missing token file setting",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{},
			wantErr: "auth token file",
		},
		{
			name:    "listen address without port",
			addr:    "127.0.0.1",
			opts:    HTTPOptions{AuthTokenFile: tokenFile},
			wantErr: "listen address",
		},
		{
			name:    "listen address with invalid port",
			addr:    "127.0.0.1:99999",
			opts:    HTTPOptions{AuthTokenFile: tokenFile},
			wantErr: "port",
		},
		{
			name:    "wildcard origin",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedOrigins: []string{"*"}, AuthTokenFile: tokenFile},
			wantErr: "origin",
		},
		{
			name:    "origin with path",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedOrigins: []string{"https://app.example.com/path"}, AuthTokenFile: tokenFile},
			wantErr: "origin",
		},
		{
			name:    "empty allowed host",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedHosts: []string{""}, AuthTokenFile: tokenFile},
			wantErr: "allowed host",
		},
		{
			name:    "wildcard allowed host",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedHosts: []string{"*.example.com"}, AuthTokenFile: tokenFile},
			wantErr: "wildcard",
		},
		{
			name:    "scheme in allowed host",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedHosts: []string{"https://mcp.example.com"}, AuthTokenFile: tokenFile},
			wantErr: "allowed host",
		},
		{
			name:    "allowed host port zero",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedHosts: []string{"mcp.example.com:0"}, AuthTokenFile: tokenFile},
			wantErr: "allowed host",
		},
		{
			name:    "allowed host empty port",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedHosts: []string{"mcp.example.com:"}, AuthTokenFile: tokenFile},
			wantErr: "allowed host",
		},
		{
			name:    "allowed host with path",
			addr:    "127.0.0.1:8080",
			opts:    HTTPOptions{AllowedHosts: []string{"mcp.example.com/path"}, AuthTokenFile: tokenFile},
			wantErr: "allowed host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			middleware, err := newGuard(tt.addr, tt.opts)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("newGuard(%q) error = %v, want success", tt.addr, err)
				}
				if middleware == nil {
					t.Fatal("newGuard returned nil middleware")
				}
				return
			}
			if err == nil {
				t.Fatalf("newGuard(%q) succeeded, want error containing %q", tt.addr, tt.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tt.wantErr)) {
				t.Fatalf("newGuard(%q) error = %q, want it to contain %q", tt.addr, err, tt.wantErr)
			}
		})
	}
}

func TestNewGuardTokenFileValidation(t *testing.T) {
	short := strings.Repeat("a", guardMinTokenLength-1)
	minimum := strings.Repeat("a", guardMinTokenLength)

	tests := []struct {
		name    string
		content string
		perm    os.FileMode
		wantErr bool
	}{
		{name: "LF newline with 0600", content: guardTestToken + "\n", perm: 0o600},
		{name: "CRLF newline with 0400", content: guardTestToken + "\r\n", perm: 0o400},
		{name: "no newline with 0440", content: guardTestToken, perm: 0o440},
		{name: "group-readable Secret mount with 0640", content: guardTestToken + "\n", perm: 0o640},
		{name: "world-readable 0644", content: guardTestToken + "\n", perm: 0o644, wantErr: true},
		{name: "group-writable 0660", content: guardTestToken + "\n", perm: 0o660, wantErr: true},
		{name: "owner-executable 0700", content: guardTestToken + "\n", perm: 0o700, wantErr: true},
		{name: "group-read without owner-read 0040", content: guardTestToken + "\n", perm: 0o040, wantErr: true},
		{name: "empty file", content: "", perm: 0o600, wantErr: true},
		{name: "newline only", content: "\n", perm: 0o600, wantErr: true},
		{name: "too short", content: short + "\n", perm: 0o600, wantErr: true},
		{name: "minimum length", content: minimum + "\n", perm: 0o600},
		{name: "two lines", content: guardTestToken + "\n" + guardTestToken + "\n", perm: 0o600, wantErr: true},
		{name: "double newline", content: guardTestToken + "\n\n", perm: 0o600, wantErr: true},
		{name: "trailing space", content: guardTestToken + " \n", perm: 0o600, wantErr: true},
		{name: "leading space", content: " " + guardTestToken + "\n", perm: 0o600, wantErr: true},
		{name: "embedded space", content: guardTestToken[:20] + " " + guardTestToken[21:] + "\n", perm: 0o600, wantErr: true},
		{name: "non-bearer character", content: guardTestToken[:20] + "!" + guardTestToken[21:] + "\n", perm: 0o600, wantErr: true},
		{name: "padding at end", content: strings.Repeat("a", guardMinTokenLength-1) + "=\n", perm: 0o600},
		{name: "padding in middle", content: strings.Repeat("a", 20) + "=" + strings.Repeat("a", 21) + "\n", perm: 0o600, wantErr: true},
		{name: "too long", content: strings.Repeat("a", guardMaxTokenLength+1) + "\n", perm: 0o600, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := guardWriteTokenFile(t, tt.content, tt.perm)
			_, err := newGuard("127.0.0.1:8080", HTTPOptions{AuthTokenFile: path})
			if (err != nil) != tt.wantErr {
				t.Fatalf("newGuard() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil {
				return
			}
			trimmed := strings.TrimRight(tt.content, "\r\n")
			if len(trimmed) >= 8 && strings.Contains(err.Error(), trimmed) {
				t.Fatalf("newGuard() error leaked token material: %v", err)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := newGuard("127.0.0.1:8080", HTTPOptions{AuthTokenFile: filepath.Join(t.TempDir(), "absent")})
		if err == nil {
			t.Fatal("newGuard() accepted missing token file")
		}
	})
	t.Run("directory", func(t *testing.T) {
		_, err := newGuard("127.0.0.1:8080", HTTPOptions{AuthTokenFile: t.TempDir()})
		if err == nil {
			t.Fatal("newGuard() accepted directory as token file")
		}
	})
}

func TestGuardBearerAuthentication(t *testing.T) {
	middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{})
	var (
		calls    int
		got      *http.Request
		gotBody  string
		identity string
		peerIP   string
	)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		got = r
		identity = ServiceIdentityFromContext(r.Context())
		peerIP = netguard.ClientIPFromContext(r.Context())
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read forwarded body: %v", err)
		}
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))

	req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", `{"jsonrpc":"2.0"}`, guardTestToken)
	req.Header.Set("X-Database-URI", "postgresql://user:pass@db.example.com:26257/kwdb")
	req.Header.Set("X-Admin-Base-URL", "https://admin.example.com:8443")
	req.Header.Set("X-Custom", "keep")
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	if got == nil {
		t.Fatal("handler did not receive a request")
	}
	if got.Header.Get("Authorization") != "" || len(got.Header.Values("Authorization")) != 0 {
		t.Fatalf("Authorization header reached handler: %#v", got.Header.Values("Authorization"))
	}
	if got.Header.Get("X-Database-URI") != "postgresql://user:pass@db.example.com:26257/kwdb" {
		t.Fatalf("X-Database-URI was altered: %q", got.Header.Get("X-Database-URI"))
	}
	if got.Header.Get("X-Admin-Base-URL") != "https://admin.example.com:8443" {
		t.Fatalf("X-Admin-Base-URL was altered: %q", got.Header.Get("X-Admin-Base-URL"))
	}
	if got.Header.Get("X-Custom") != "keep" {
		t.Fatalf("unrelated header was altered: %q", got.Header.Get("X-Custom"))
	}
	if identity != ServiceIdentityID {
		t.Fatalf("ServiceIdentityFromContext = %q, want %q", identity, ServiceIdentityID)
	}
	if peerIP != "203.0.113.7" {
		t.Fatalf("netguard.ClientIPFromContext = %q, want direct peer 203.0.113.7", peerIP)
	}
	if gotBody != `{"jsonrpc":"2.0"}` {
		t.Fatalf("handler body = %q, want original body", gotBody)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if rec.Body.String() != `{"ok":true}` {
		t.Fatalf("response body = %q", rec.Body.String())
	}

	t.Run("lowercase scheme is accepted", func(t *testing.T) {
		calls = 0
		req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", "")
		req.Header.Set("Authorization", "bearer "+guardTestToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || calls != 1 {
			t.Fatalf("status = %d, calls = %d; want 200 and 1", rec.Code, calls)
		}
	})

	failures := []struct {
		name   string
		header []string
	}{
		{name: "missing header"},
		{name: "empty header", header: []string{""}},
		{name: "basic scheme", header: []string{"Basic dXNlcjpwYXNz"}},
		{name: "wrong token", header: []string{"Bearer " + guardTestTokenRotated}},
		{name: "truncated token", header: []string{"Bearer " + guardTestToken[:len(guardTestToken)-1]}},
		{name: "token with suffix", header: []string{"Bearer " + guardTestToken + "x"}},
		{name: "double space", header: []string{"Bearer  " + guardTestToken}},
		{name: "tab separator", header: []string{"Bearer\t" + guardTestToken}},
		{name: "two bearer headers", header: []string{"Bearer " + guardTestToken, "Bearer " + guardTestToken}},
		{name: "comma-joined headers", header: []string{"Bearer " + guardTestToken + ", Bearer " + guardTestToken}},
		{name: "scheme only", header: []string{"Bearer"}},
		{name: "scheme and space only", header: []string{"Bearer "}},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", "")
			if tc.header != nil {
				req.Header["Authorization"] = tc.header
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			if calls != 0 {
				t.Fatalf("handler calls = %d, want 0", calls)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, "Bearer")
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cc)
			}
			body := rec.Body.String()
			if strings.Contains(body, guardTestToken) || strings.Contains(body, guardTestTokenRotated) {
				t.Fatalf("401 response leaked token material: %q", body)
			}
		})
	}

	t.Run("token rotation requires a new guard", func(t *testing.T) {
		pathA := guardWriteTokenFile(t, guardTestToken+"\n", 0o600)
		pathB := guardWriteTokenFile(t, guardTestTokenRotated+"\n", 0o600)
		guardA, err := newGuard("127.0.0.1:8080", HTTPOptions{AuthTokenFile: pathA})
		if err != nil {
			t.Fatalf("newGuard(A): %v", err)
		}
		guardB, err := newGuard("127.0.0.1:8080", HTTPOptions{AuthTokenFile: pathB})
		if err != nil {
			t.Fatalf("newGuard(B): %v", err)
		}
		handlerA := guardA(guardTestHandler(new(int), nil))
		handlerB := guardB(guardTestHandler(new(int), nil))

		cases := []struct {
			name string
			h    http.Handler
			tok  string
			want int
		}{
			{name: "A accepts A", h: handlerA, tok: guardTestToken, want: http.StatusNoContent},
			{name: "A rejects B", h: handlerA, tok: guardTestTokenRotated, want: http.StatusUnauthorized},
			{name: "B accepts B", h: handlerB, tok: guardTestTokenRotated, want: http.StatusNoContent},
			{name: "B rejects A", h: handlerB, tok: guardTestToken, want: http.StatusUnauthorized},
		}
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			tc.h.ServeHTTP(rec, guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", tc.tok))
			if rec.Code != tc.want {
				t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.want)
			}
		}
	})
}

func TestGuardHostAllowlist(t *testing.T) {
	t.Run("loopback defaults", func(t *testing.T) {
		middleware := guardMustMiddleware(t, "127.0.0.1:18080", HTTPOptions{})
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))

		allowed := []string{
			"127.0.0.1:18080", "localhost:18080", "LOCALHOST:18080",
			"[::1]:18080", "127.0.0.2:18080", "127.0.0.1", "localhost", "[::1]",
			"localhost.", "localhost:443",
		}
		for _, host := range allowed {
			calls = 0
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, host, "", guardTestToken))
			if rec.Code != http.StatusNoContent || calls != 1 {
				t.Errorf("Host %q: status = %d, calls = %d; want 204 and 1", host, rec.Code, calls)
			}
		}

		denied := []string{
			"evil.example:18080", "localhost.evil.example:18080", "127.0.0.1.evil.example",
			"example.com:99999", "user@localhost", "localhost/path", "127.0.0.1:0",
			":18080", "127.0.0.1:18080,evil.example", "localhost evil", "[::1",
			"127.0.0.1:18080:18080", "127.0.0.1:",
		}
		for _, host := range denied {
			calls = 0
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, host, "", guardTestToken))
			if rec.Code != http.StatusForbidden {
				t.Errorf("Host %q: status = %d, want 403", host, rec.Code)
			}
			if calls != 0 {
				t.Errorf("Host %q: handler calls = %d, want 0", host, calls)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Host %q: Cache-Control = %q, want no-store", host, cc)
			}
			if strings.Contains(rec.Body.String(), host) && host != "" {
				t.Errorf("Host %q was reflected in the 403 body: %q", host, rec.Body.String())
			}
		}

		t.Run("empty Host", func(t *testing.T) {
			calls = 0
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, "", "", guardTestToken))
			if rec.Code != http.StatusForbidden || calls != 0 {
				t.Fatalf("status = %d, calls = %d; want 403 and 0", rec.Code, calls)
			}
		})
		t.Run("Host precedes authentication", func(t *testing.T) {
			calls = 0
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, "evil.example:18080", "", ""))
			if rec.Code != http.StatusForbidden || calls != 0 {
				t.Fatalf("status = %d, calls = %d; want 403 and 0", rec.Code, calls)
			}
		})
	})

	t.Run("explicit hosts replace loopback defaults", func(t *testing.T) {
		middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{
			AllowedHosts: []string{"mcp.example.com"},
		})
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))
		cases := map[string]int{
			"mcp.example.com":           http.StatusNoContent,
			"mcp.example.com:8443":      http.StatusNoContent,
			"MCP.Example.COM:443":       http.StatusNoContent,
			"mcp.example.com.evil:8443": http.StatusForbidden,
			"127.0.0.1:8080":            http.StatusForbidden,
			"localhost:8080":            http.StatusForbidden,
		}
		for host, want := range cases {
			calls = 0
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, host, "", guardTestToken))
			if rec.Code != want {
				t.Errorf("Host %q: status = %d, want %d", host, rec.Code, want)
			}
		}
	})

	t.Run("host entries with ports require the exact port", func(t *testing.T) {
		middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{
			AllowedHosts: []string{"mcp.example.com:8443"},
		})
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))
		cases := map[string]int{
			"mcp.example.com:8443":  http.StatusNoContent,
			"MCP.EXAMPLE.COM:8443":  http.StatusNoContent,
			"mcp.example.com:08443": http.StatusNoContent,
			"mcp.example.com":       http.StatusForbidden,
			"mcp.example.com:443":   http.StatusForbidden,
			"mcp.example.com:8080":  http.StatusForbidden,
		}
		for host, want := range cases {
			calls = 0
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, host, "", guardTestToken))
			if rec.Code != want {
				t.Errorf("Host %q: status = %d, want %d", host, rec.Code, want)
			}
		}
	})

	t.Run("IPv6 entries", func(t *testing.T) {
		tests := []struct {
			entry string
			host  string
			want  int
		}{
			{entry: "[::1]", host: "[::1]:8080", want: http.StatusNoContent},
			{entry: "[::1]", host: "[::1]", want: http.StatusNoContent},
			{entry: "::1", host: "[::1]:9000", want: http.StatusNoContent},
			{entry: "[2001:db8::1]:8443", host: "[2001:DB8::1]:8443", want: http.StatusNoContent},
			{entry: "[2001:db8::1]:8443", host: "[2001:db8::1]:443", want: http.StatusForbidden},
			{entry: "[2001:db8::1]:8443", host: "[2001:db8::1]", want: http.StatusForbidden},
		}
		for _, tc := range tests {
			middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{AllowedHosts: []string{tc.entry}})
			var calls int
			handler := middleware(guardTestHandler(&calls, nil))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, tc.host, "", guardTestToken))
			if rec.Code != tc.want {
				t.Errorf("entry %q, Host %q: status = %d, want %d", tc.entry, tc.host, rec.Code, tc.want)
			}
		}
	})
}

func TestGuardOriginAndCORS(t *testing.T) {
	middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{
		AllowedOrigins: []string{"https://app.example.com", "http://localhost:3000"},
	})
	var calls int
	handler := middleware(guardTestHandler(&calls, nil))

	t.Run("request without Origin", func(t *testing.T) {
		calls = 0
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken))
		if rec.Code != http.StatusNoContent || calls != 1 {
			t.Fatalf("status = %d, calls = %d; want 204 and 1", rec.Code, calls)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want empty", got)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
	})

	t.Run("allowed Origin is echoed", func(t *testing.T) {
		for _, origin := range []string{"https://app.example.com", "https://APP.example.com:443", "http://localhost:3000"} {
			calls = 0
			req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent || calls != 1 {
				t.Fatalf("Origin %q: status = %d, calls = %d; want 204 and 1", origin, rec.Code, calls)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("Origin %q: Access-Control-Allow-Origin = %q, want exact echo", origin, got)
			}
			if !guardVaryContains(rec.Header(), "Origin") {
				t.Fatalf("Origin %q: Vary = %#v, want Origin", origin, rec.Header().Values("Vary"))
			}
			if guardAnyHeaderValueContains(rec.Header(), "*") {
				t.Fatalf("Origin %q: response headers contain wildcard: %#v", origin, rec.Header())
			}
		}
	})

	t.Run("denied Origins", func(t *testing.T) {
		origins := [][]string{
			{"http://evil.example"},
			{"null"},
			{"https://app.example.com/path"},
			{"https://app.example.com", "http://localhost:3000"},
			{""},
			{"https://app.example.com.evil.example"},
		}
		for _, values := range origins {
			calls = 0
			req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken)
			req.Header["Origin"] = values
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || calls != 0 {
				t.Errorf("Origin %#v: status = %d, calls = %d; want 403 and 0", values, rec.Code, calls)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("Origin %#v: Access-Control-Allow-Origin = %q, want empty", values, got)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Origin %#v: Cache-Control = %q, want no-store", values, cc)
			}
			for _, value := range values {
				if value != "" && strings.Contains(rec.Body.String(), value) {
					t.Errorf("Origin %#v was reflected in the 403 body", values)
				}
			}
		}
	})

	t.Run("allowed Origin on authentication error", func(t *testing.T) {
		req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", "")
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want approved Origin", got)
		}
	})

	t.Run("empty allowlist rejects every Origin", func(t *testing.T) {
		empty := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{})
		var emptyCalls int
		emptyHandler := empty(guardTestHandler(&emptyCalls, nil))
		req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken)
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		emptyHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || emptyCalls != 0 {
			t.Fatalf("status = %d, calls = %d; want 403 and 0", rec.Code, emptyCalls)
		}
		preflight := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/mcp", nil)
		preflight.Host = "127.0.0.1:8080"
		preflight.Header.Set("Origin", "https://app.example.com")
		preflight.Header.Set("Access-Control-Request-Method", "POST")
		rec = httptest.NewRecorder()
		emptyHandler.ServeHTTP(rec, preflight)
		if rec.Code != http.StatusForbidden || emptyCalls != 0 {
			t.Fatalf("preflight with empty allowlist: status = %d, calls = %d; want 403 and 0", rec.Code, emptyCalls)
		}
	})

	preflight := func(origin, method, headers string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/mcp", nil)
		req.Host = "127.0.0.1:8080"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if method != "" {
			req.Header.Set("Access-Control-Request-Method", method)
		}
		if headers != "" {
			req.Header.Set("Access-Control-Request-Headers", headers)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("allowed preflight needs no token and does not execute MCP", func(t *testing.T) {
		calls = 0
		requestedHeaders := "Authorization, Content-Type, X-Database-URI, X-Admin-Base-URL, Mcp-Protocol-Version, Mcp-Session-Id, Mcp-Method, Mcp-Name, Mcp-Param-Tenant, Last-Event-ID, Accept"
		rec := preflight("https://app.example.com", "POST", requestedHeaders)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204 (body: %s)", rec.Code, rec.Body.String())
		}
		if calls != 0 {
			t.Fatalf("handler calls = %d, want 0", calls)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
			t.Fatalf("Access-Control-Allow-Origin = %q", got)
		}
		if !guardVaryContains(rec.Header(), "Origin") {
			t.Fatalf("Vary = %#v, want Origin", rec.Header().Values("Vary"))
		}
		if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "POST" {
			t.Fatalf("Access-Control-Allow-Methods = %q, want POST", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Headers"); got != requestedHeaders {
			t.Fatalf("Access-Control-Allow-Headers = %q, want requested headers echoed", got)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		if guardAnyHeaderValueContains(rec.Header(), "*") {
			t.Fatalf("preflight response contains wildcard: %#v", rec.Header())
		}
	})

	t.Run("preflight allowed methods and header omission", func(t *testing.T) {
		for _, method := range []string{"GET", "POST", "DELETE", "post", " get "} {
			calls = 0
			rec := preflight("https://app.example.com", method, "")
			if rec.Code != http.StatusNoContent || calls != 0 {
				t.Errorf("method %q: status = %d, calls = %d; want 204 and 0", method, rec.Code, calls)
			}
			if got := rec.Header().Get("Access-Control-Allow-Methods"); got != strings.ToUpper(strings.TrimSpace(method)) {
				t.Errorf("method %q: Access-Control-Allow-Methods = %q", method, got)
			}
			if got := rec.Header().Values("Access-Control-Allow-Headers"); len(got) != 0 {
				t.Errorf("method %q: unexpected Access-Control-Allow-Headers %#v", method, got)
			}
		}
	})

	t.Run("rejected preflights", func(t *testing.T) {
		cases := []struct {
			name    string
			origin  string
			method  string
			headers string
		}{
			{name: "disallowed origin", origin: "http://evil.example", method: "POST"},
			{name: "opaque origin", origin: "null", method: "POST"},
			{name: "method PUT", origin: "https://app.example.com", method: "PUT"},
			{name: "method PATCH", origin: "https://app.example.com", method: "PATCH"},
			{name: "disallowed header", origin: "https://app.example.com", method: "POST", headers: "x-evil"},
			{name: "cookie header", origin: "https://app.example.com", method: "POST", headers: "cookie"},
			{name: "malformed header name", origin: "https://app.example.com", method: "POST", headers: "bad header"},
			{name: "empty requested header entry", origin: "https://app.example.com", method: "POST", headers: "content-type, "},
			{name: "authorization prefix only", origin: "https://app.example.com", method: "POST", headers: "mcp-param-"},
		}
		for _, tc := range cases {
			calls = 0
			rec := preflight(tc.origin, tc.method, tc.headers)
			if rec.Code != http.StatusForbidden || calls != 0 {
				t.Errorf("%s: status = %d, calls = %d; want 403 and 0", tc.name, rec.Code, calls)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("%s: Cache-Control = %q, want no-store", tc.name, cc)
			}
		}
	})

	t.Run("multiple Access-Control-Request-Method headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/mcp", nil)
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Add("Access-Control-Request-Method", "POST")
		req.Header.Add("Access-Control-Request-Method", "GET")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("OPTIONS without preflight still needs authentication", func(t *testing.T) {
		calls = 0
		req := guardTestRequest(http.MethodOptions, "127.0.0.1:8080", "", "")
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || calls != 0 {
			t.Fatalf("status = %d, calls = %d; want 401 and 0", rec.Code, calls)
		}
		rec = preflight("", "POST", "")
		if rec.Code != http.StatusUnauthorized || calls != 0 {
			t.Fatalf("preflight without Origin: status = %d, calls = %d; want 401 and 0", rec.Code, calls)
		}
		req = httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/mcp", nil)
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || calls != 0 {
			t.Fatalf("preflight without Origin header: status = %d, calls = %d; want 401 and 0", rec.Code, calls)
		}
	})
}

func TestGuardResponseWriterNoStoreAndCORS(t *testing.T) {
	middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{
		AllowedOrigins: []string{"https://app.example.com"},
	})

	t.Run("no Origin strips SDK CORS and forces no-store on SSE", func(t *testing.T) {
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
			w.Header().Set("Vary", "Accept-Encoding")
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Errorf("ResponseWriter does not implement http.Flusher")
				return
			}
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			_, _ = io.WriteString(w, "event: message\ndata: {}\n\n")
			flusher.Flush()
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodGet, "127.0.0.1:8080", "", guardTestToken))

		result := rec.Result()
		defer result.Body.Close()
		if result.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", result.StatusCode)
		}
		if got := result.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := result.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want stripped", got)
		}
		if got := result.Header.Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want stripped", got)
		}
		if got := result.Header.Get("Access-Control-Expose-Headers"); got != "" {
			t.Fatalf("Access-Control-Expose-Headers = %q, want stripped", got)
		}
		if !rec.Flushed {
			t.Fatal("underlying Flusher was not called")
		}
		if !guardVaryContains(result.Header, "Accept-Encoding") || guardVaryContains(result.Header, "Origin") {
			t.Fatalf("Vary = %#v, want Accept-Encoding preserved and no Origin for a no-Origin request", result.Header.Values("Vary"))
		}
	})

	t.Run("approved Origin overrides SDK wildcard and credentials", func(t *testing.T) {
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		}))
		req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken)
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		result := rec.Result()
		defer result.Body.Close()
		if got := result.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := result.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want approved Origin", got)
		}
		if got := result.Header.Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want removed", got)
		}
		if !guardVaryContains(result.Header, "Origin") {
			t.Fatalf("Vary = %#v, want Origin", result.Header.Values("Vary"))
		}
	})

	t.Run("flush before first write forces no-store", func(t *testing.T) {
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Errorf("ResponseWriter does not implement http.Flusher")
				return
			}
			flusher.Flush()
			_, _ = io.WriteString(w, "stream")
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodGet, "127.0.0.1:8080", "", guardTestToken))
		result := rec.Result()
		defer result.Body.Close()
		if !rec.Flushed {
			t.Fatal("underlying Flusher was not called")
		}
		if got := result.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := result.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want stripped", got)
		}
	})

	t.Run("handler returning without writing is committed by guard", func(t *testing.T) {
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodGet, "127.0.0.1:8080", "", guardTestToken))
		result := rec.Result()
		defer result.Body.Close()
		if result.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", result.StatusCode)
		}
		if got := result.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := result.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want stripped", got)
		}
	})

	t.Run("ResponseController can flush", func(t *testing.T) {
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("ResponseController.Flush: %v", err)
				return
			}
			_, _ = io.WriteString(w, "ok")
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodGet, "127.0.0.1:8080", "", guardTestToken))
		if !rec.Flushed {
			t.Fatal("ResponseController.Flush did not reach underlying Flusher")
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
	})

	t.Run("errors from guard carry no-store", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			req  *http.Request
		}{
			{name: "401", req: guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", "")},
			{name: "403 host", req: guardTestRequest(http.MethodPost, "evil.example:8080", "", guardTestToken)},
		} {
			rec := httptest.NewRecorder()
			middleware(guardTestHandler(new(int), nil)).ServeHTTP(rec, tc.req)
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s: Cache-Control = %q, want no-store", tc.name, got)
			}
		}
	})
}

type guardCountingBody struct {
	reads atomic.Int64
	data  []byte
	pos   int
}

func (b *guardCountingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func (b *guardCountingBody) Close() error { return nil }

func TestGuardRequestLimits(t *testing.T) {
	middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{})

	t.Run("body within limit is preserved", func(t *testing.T) {
		body := strings.Repeat("x", 1024)
		var gotBody string
		var gotLength int64
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotLength = r.ContentLength
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			gotBody = string(data)
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, "127.0.0.1:8080", body, guardTestToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if gotBody != body {
			t.Fatalf("handler body length = %d, want %d", len(gotBody), len(body))
		}
		if gotLength != int64(len(body)) {
			t.Fatalf("handler ContentLength = %d, want %d", gotLength, len(body))
		}
	})

	t.Run("declared oversized Content-Length", func(t *testing.T) {
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))
		body := strings.Repeat("x", guardMaxRequestBodyBytes+1)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, guardTestRequest(http.MethodPost, "127.0.0.1:8080", body, guardTestToken))
		if rec.Code != http.StatusRequestEntityTooLarge || calls != 0 {
			t.Fatalf("status = %d, calls = %d; want 413 and 0", rec.Code, calls)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
	})

	t.Run("chunked oversized body", func(t *testing.T) {
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))
		req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", strings.Repeat("x", guardMaxRequestBodyBytes+1), guardTestToken)
		req.ContentLength = -1
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || calls != 0 {
			t.Fatalf("status = %d, calls = %d; want 413 and 0", rec.Code, calls)
		}
	})

	t.Run("authentication happens before body read or size rejection", func(t *testing.T) {
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))
		body := &guardCountingBody{data: []byte("small")}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", nil)
		req.Host = "127.0.0.1:8080"
		req.Body = body
		req.ContentLength = guardMaxRequestBodyBytes + 1
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated oversized request: status = %d, want 401", rec.Code)
		}
		if calls != 0 {
			t.Fatalf("handler calls = %d, want 0", calls)
		}
		if reads := body.reads.Load(); reads != 0 {
			t.Fatalf("unauthenticated body was read %d times, want 0", reads)
		}

		// With credentials the declared Content-Length is rejected without
		// buffering the body either.
		body = &guardCountingBody{data: []byte("small")}
		req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", nil)
		req.Host = "127.0.0.1:8080"
		req.Body = body
		req.ContentLength = guardMaxRequestBodyBytes + 1
		req.Header.Set("Authorization", "Bearer "+guardTestToken)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || calls != 0 {
			t.Fatalf("authenticated oversized request: status = %d, calls = %d; want 413 and 0", rec.Code, calls)
		}
		if reads := body.reads.Load(); reads != 0 {
			t.Fatalf("declared oversized body was read %d times, want 0", reads)
		}
	})

	t.Run("header limit", func(t *testing.T) {
		var calls int
		handler := middleware(guardTestHandler(&calls, nil))
		req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken)
		req.Header.Set("X-Big", strings.Repeat("x", guardMaxHeaderBytes))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestHeaderFieldsTooLarge || calls != 0 {
			t.Fatalf("status = %d, calls = %d; want 431 and 0", rec.Code, calls)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}

		// Header limits are enforced before authentication.
		unauth := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", "")
		unauth.Header.Set("X-Big", strings.Repeat("x", guardMaxHeaderBytes))
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, unauth)
		if rec.Code != http.StatusRequestHeaderFieldsTooLarge || calls != 0 {
			t.Fatalf("unauthenticated oversized header: status = %d, calls = %d; want 431 and 0", rec.Code, calls)
		}
	})

	t.Run("concurrency limit", func(t *testing.T) {
		entered := make(chan struct{}, guardMaxConcurrentRequests)
		release := make(chan struct{})
		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			entered <- struct{}{}
			<-release
			w.WriteHeader(http.StatusNoContent)
		}))

		recorders := make([]*httptest.ResponseRecorder, guardMaxConcurrentRequests)
		var wg sync.WaitGroup
		for i := 0; i < guardMaxConcurrentRequests; i++ {
			recorders[i] = httptest.NewRecorder()
			req := guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken)
			wg.Add(1)
			go func(index int, req *http.Request) {
				defer wg.Done()
				handler.ServeHTTP(recorders[index], req)
			}(i, req)
		}
		for i := 0; i < guardMaxConcurrentRequests; i++ {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for in-flight handler %d", i)
			}
		}

		extra := httptest.NewRecorder()
		handler.ServeHTTP(extra, guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken))
		if extra.Code != http.StatusTooManyRequests {
			t.Fatalf("over-limit status = %d, want 429", extra.Code)
		}
		if got := extra.Header().Get("Retry-After"); got == "" {
			t.Fatal("429 response has no Retry-After header")
		}
		if got := extra.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("429 Cache-Control = %q, want no-store", got)
		}

		close(release)
		wg.Wait()
		for i, rec := range recorders {
			if rec.Code != http.StatusNoContent {
				t.Errorf("in-flight request %d: status = %d, want 204", i, rec.Code)
			}
		}

		after := httptest.NewRecorder()
		handler.ServeHTTP(after, guardTestRequest(http.MethodPost, "127.0.0.1:8080", "", guardTestToken))
		if after.Code != http.StatusNoContent {
			t.Fatalf("post-release status = %d, want 204", after.Code)
		}
	})
}

func TestGuardPreflightDoesNotTakeConcurrencySlot(t *testing.T) {
	middleware := guardMustMiddleware(t, "127.0.0.1:8080", HTTPOptions{
		AllowedOrigins: []string{"https://app.example.com"},
	})
	for i := 0; i < guardMaxConcurrentRequests+4; i++ {
		req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/mcp", nil)
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		middleware(guardTestHandler(new(int), nil)).ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("preflight %d: status = %d, want 204", i, rec.Code)
		}
	}
}
