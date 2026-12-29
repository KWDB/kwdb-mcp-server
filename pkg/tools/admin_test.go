package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/target"
)

// serverCertPool returns a trust pool containing exactly the certificate
// presented by an httptest TLS server. It is the injected trust root for tests
// that must prove real TLS verification (the system root store does not trust
// the generated test certificate).
func serverCertPool(t *testing.T, srv *httptest.Server) *x509.CertPool {
	t.Helper()
	cert := srv.Certificate()
	if cert == nil {
		t.Fatalf("server %q has no TLS certificate", srv.URL)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

// adminTargetForTLS builds the request-scoped admin target for an httptest TLS
// server, trusting only that server's certificate.
func adminTargetForTLS(t *testing.T, srv *httptest.Server, user, password string) *target.Resolved {
	t.Helper()
	return &target.Resolved{
		AdminURL:      srv.URL,
		AdminUser:     user,
		AdminPassword: password,
		AdminCA:       serverCertPool(t, srv),
	}
}

// adminTargetForHTTP builds the request-scoped admin target for a plain HTTP
// httptest server. Plain HTTP targets carry no credentials.
func adminTargetForHTTP(srv *httptest.Server) *target.Resolved {
	return &target.Resolved{AdminURL: srv.URL}
}

// TestAdminEndpointFromTarget pins the executor's own validation of the
// request-scoped target. The target comes from ctxutil.Target(ctx), but the
// executor still refuses to construct a request from a missing target, an
// empty AdminURL (no derivation), a non-origin URL, or plain-HTTP credentials.
func TestAdminEndpointFromTarget(t *testing.T) {
	cases := []struct {
		name       string
		target     *target.Resolved
		wantURL    string
		wantTLS    bool
		wantErr    string
		forbidText []string
	}{
		{
			name:    "https origin with credentials",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443", AdminUser: "ops", AdminPassword: "s3cret"},
			wantURL: "https://admin.example.com:8443",
			wantTLS: true,
		},
		{
			name:    "https origin trailing slash is canonicalized",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443/", AdminUser: "ops", AdminPassword: "s3cret"},
			wantURL: "https://admin.example.com:8443",
			wantTLS: true,
		},
		{
			name:    "scheme is lowercased and host preserved",
			target:  &target.Resolved{AdminURL: "HTTPS://Admin.Example.com:8443/", AdminUser: "ops", AdminPassword: "s3cret"},
			wantURL: "https://Admin.Example.com:8443",
			wantTLS: true,
		},
		{
			name:    "ipv6 https origin",
			target:  &target.Resolved{AdminURL: "https://[::1]:8443", AdminUser: "ops", AdminPassword: "s3cret"},
			wantURL: "https://[::1]:8443",
			wantTLS: true,
		},
		{
			name:    "default https port omitted",
			target:  &target.Resolved{AdminURL: "https://admin.example.com", AdminUser: "ops", AdminPassword: "s3cret"},
			wantURL: "https://admin.example.com",
			wantTLS: true,
		},
		{
			name:    "plain http origin carries no credentials",
			target:  &target.Resolved{AdminURL: "http://admin.example.com:8080"},
			wantURL: "http://admin.example.com:8080",
			wantTLS: false,
		},
		{
			name:    "plain http trailing slash is canonicalized",
			target:  &target.Resolved{AdminURL: "http://admin.example.com:8080/"},
			wantURL: "http://admin.example.com:8080",
			wantTLS: false,
		},
		{
			name:    "nil target is denied",
			target:  nil,
			wantErr: errAdminTargetUnavailable,
		},
		{
			name:    "empty admin URL is denied without derivation",
			target:  &target.Resolved{DSN: "postgresql://root:pw@db.example.com:26257/kwdb?sslmode=require", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid admin base URL",
		},
		{
			name:    "sql scheme is rejected",
			target:  &target.Resolved{AdminURL: "postgresql://db.example.com:26257/kwdb", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid admin base URL",
		},
		{
			name:    "ftp scheme is rejected",
			target:  &target.Resolved{AdminURL: "ftp://admin.example.com:21", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "only HTTP and HTTPS origins are supported",
		},
		{
			name:    "bare host without scheme is rejected",
			target:  &target.Resolved{AdminURL: "admin.example.com:8080", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid admin base URL",
		},
		{
			name:       "userinfo is rejected without echoing the secret",
			target:     &target.Resolved{AdminURL: "https://user:url-secret@admin.example.com:8443", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr:    "userinfo is not permitted",
			forbidText: []string{"url-secret", "user:"},
		},
		{
			name:       "query string is rejected without echoing the token",
			target:     &target.Resolved{AdminURL: "https://admin.example.com:8443/?token=query-secret", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr:    "query strings and fragments are not permitted",
			forbidText: []string{"query-secret", "token="},
		},
		{
			name:       "fragment is rejected without echoing it",
			target:     &target.Resolved{AdminURL: "https://admin.example.com:8443/#frag-secret", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr:    "query strings and fragments are not permitted",
			forbidText: []string{"frag-secret"},
		},
		{
			name:    "custom path is rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443/api/v1", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "a custom path is not permitted",
		},
		{
			name:    "leading whitespace is rejected",
			target:  &target.Resolved{AdminURL: " https://admin.example.com:8443", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid admin base URL",
		},
		{
			name:    "trailing whitespace is rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443 ", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid admin base URL",
		},
		{
			name:    "control characters are rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443\x00", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid admin base URL",
		},
		{
			name:    "out-of-range port is rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:99999", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "invalid port",
		},
		{
			name:    "https without username is rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443", AdminPassword: "s3cret"},
			wantErr: missingAdminCredentialsError,
		},
		{
			name:    "https without password is rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443", AdminUser: "ops"},
			wantErr: missingAdminCredentialsError,
		},
		{
			name:    "https without any credentials is rejected",
			target:  &target.Resolved{AdminURL: "https://admin.example.com:8443"},
			wantErr: missingAdminCredentialsError,
		},
		{
			name:    "plain http with credentials is rejected",
			target:  &target.Resolved{AdminURL: "http://admin.example.com:8080", AdminUser: "ops", AdminPassword: "s3cret"},
			wantErr: "admin credentials are not permitted on a plain HTTP admin endpoint",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep, err := adminEndpointFromTarget(tc.target)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("adminEndpointFromTarget() = %+v, want error containing %q", ep, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
				}
				for _, forbidden := range tc.forbidText {
					if strings.Contains(err.Error(), forbidden) {
						t.Fatalf("error = %q, must not echo %q", err.Error(), forbidden)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("adminEndpointFromTarget() unexpected error: %v", err)
			}
			if ep.baseURL != tc.wantURL {
				t.Fatalf("baseURL = %q, want %q", ep.baseURL, tc.wantURL)
			}
			if ep.useTLS != tc.wantTLS {
				t.Fatalf("useTLS = %v, want %v", ep.useTLS, tc.wantTLS)
			}
		})
	}
}

// TestAdminEndpointCAIsTargetScoped proves the endpoint carries only the CA
// pool from the resolved target and does not mutate or widen trust.
func TestAdminEndpointCAIsTargetScoped(t *testing.T) {
	pool := x509.NewCertPool()
	tgt := &target.Resolved{AdminURL: "https://admin.example.com:8443", AdminUser: "ops", AdminPassword: "s3cret", AdminCA: pool}
	ep, err := adminEndpointFromTarget(tgt)
	if err != nil {
		t.Fatalf("adminEndpointFromTarget() unexpected error: %v", err)
	}
	if ep.ca != pool {
		t.Fatalf("endpoint CA pool is not the target's pool")
	}
}

// TestBuildAuthHeader verifies the Basic Auth header value uses standard
// Base64 and that an empty password yields an empty string.
func TestBuildAuthHeader(t *testing.T) {
	t.Run("non-empty password", func(t *testing.T) {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("root:p@ss"))
		got := buildAuthHeader("p@ss", "root")
		if got != want {
			t.Fatalf("buildAuthHeader(%q, %q) = %q, want %q", "p@ss", "root", got, want)
		}
	})

	t.Run("empty password", func(t *testing.T) {
		got := buildAuthHeader("", "root")
		if got != "" {
			t.Fatalf("buildAuthHeader(%q, %q) = %q, want empty string", "", "root", got)
		}
	})
}

// TestParseAdminResponse verifies the admin response parser. Bodies are
// untrusted: errors carry only a safe category (and integer code) and must not
// echo upstream "desc" text or non-JSON prefixes.
func TestParseAdminResponse(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantCode   int
		wantDesc   string
		wantErr    string
		wantRawLen int
		forbidText []string
	}{
		{
			name:       "code 0 success with payload",
			body:       `{"code":0,"desc":"ok","data":{"k":"v"}}`,
			wantCode:   0,
			wantDesc:   "ok",
			wantRawLen: len(`{"code":0,"desc":"ok","data":{"k":"v"}}`),
		},
		{
			name:       "missing code is treated as success",
			body:       `{"desc":"ok"}`,
			wantCode:   0,
			wantDesc:   "ok",
			wantRawLen: len(`{"desc":"ok"}`),
		},
		{
			name:       "code -1 yields generic auth failure without echoing desc",
			body:       `{"code":-1,"desc":"upstream-secret-detail"}`,
			wantErr:    "admin authentication failed",
			forbidText: []string{"upstream-secret-detail", "-1"},
		},
		{
			name:       "code 42 yields code-only business error without echoing desc",
			body:       `{"code":42,"desc":"upstream-secret-detail"}`,
			wantErr:    "admin API error: code=42",
			forbidText: []string{"upstream-secret-detail"},
		},
		{
			name:       "non-zero code without desc falls back to code-only error",
			body:       `{"code":7}`,
			wantErr:    "admin API error: code=7",
			forbidText: []string{"unknown error"},
		},
		{
			name:       "HTML response does not echo body",
			body:       `<!DOCTYPE html><html><head><title>502 bad gateway</title></head><body>proxy-secret-body</body></html>`,
			wantErr:    "unexpected admin response format",
			forbidText: []string{"<!DOCTYPE", "proxy-secret-body", "html"},
		},
		{
			name:       "plain text response does not echo body",
			body:       `plain-text-secret-that-is-not-json`,
			wantErr:    "unexpected admin response format",
			forbidText: []string{"plain-text-secret"},
		},
		{
			name:    "empty body is rejected",
			body:    ``,
			wantErr: "unexpected admin response format",
		},
		{
			name:    "oversized body is rejected",
			body:    strings.Repeat("x", int(adminMaxResponseBytes)+1),
			wantErr: "admin response too large",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAdminResponse([]byte(tc.body))
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("parseAdminResponse() = %+v, want error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
				}
				for _, forbidden := range tc.forbidText {
					if strings.Contains(err.Error(), forbidden) {
						t.Fatalf("error = %q, must not echo %q", err.Error(), forbidden)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("parseAdminResponse() unexpected error: %v", err)
			}
			if got.Code != tc.wantCode {
				t.Fatalf("Code = %d, want %d", got.Code, tc.wantCode)
			}
			if got.Desc != tc.wantDesc {
				t.Fatalf("Desc = %q, want %q", got.Desc, tc.wantDesc)
			}
			if len(got.Raw) != tc.wantRawLen || !bytes.Equal(got.Raw, []byte(tc.body)) {
				t.Fatalf("Raw = %q, want exact original bytes", string(got.Raw))
			}
		})
	}
}

// TestAdminRawPayloadIsCopy guards the contract that the raw payload handed
// back from parseAdminResponse is a copy of the input slice.
func TestAdminRawPayloadIsCopy(t *testing.T) {
	body := []byte(`{"code":0,"desc":"ok","data":{"k":"v"}}`)
	got, err := parseAdminResponse(body)
	if err != nil {
		t.Fatalf("parseAdminResponse() unexpected error: %v", err)
	}
	copy(body, []byte(`XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX`))
	if bytes.Contains(got.Raw, []byte("X")) {
		t.Fatalf("Raw was aliased to caller slice; Raw = %q", string(got.Raw))
	}
	if !bytes.Equal(got.Raw, []byte(`{"code":0,"desc":"ok","data":{"k":"v"}}`)) {
		t.Fatalf("Raw = %q, want original payload bytes", string(got.Raw))
	}
}

// TestDoAdminRequest covers the admin HTTP executor end to end.
func TestDoAdminRequest(t *testing.T) {
	t.Run("TLS request verifies with target CA and sends Basic Auth", func(t *testing.T) {
		var (
			calls          atomic.Int32
			gotAuth        string
			gotMethod      string
			gotPath        string
			gotContentType string
			gotBody        []byte
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			gotAuth = r.Header.Get("Authorization")
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotContentType = r.Header.Get("Content-Type")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok"}`))
		}))
		defer srv.Close()

		resp, body, err := doAdminRequest(context.Background(),
			adminTargetForTLS(t, srv, "root", "secret"),
			http.MethodPost, adminTSQueryPath, []byte(`{"q":1}`))
		if err != nil {
			t.Fatalf("doAdminRequest() unexpected error: %v", err)
		}
		if resp == nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("resp = %+v, want status 200", resp)
		}
		if string(body) != `{"code":0,"desc":"ok"}` {
			t.Fatalf("body = %q", string(body))
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("handler call count = %d, want 1", n)
		}
		if want := buildAuthHeader("secret", "root"); gotAuth != want {
			t.Fatalf("Authorization = %q, want %q", gotAuth, want)
		}
		if gotMethod != http.MethodPost {
			t.Fatalf("method = %q, want POST", gotMethod)
		}
		if gotPath != adminTSQueryPath {
			t.Fatalf("path = %q, want %q", gotPath, adminTSQueryPath)
		}
		if gotContentType != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", gotContentType)
		}
		if string(gotBody) != `{"q":1}` {
			t.Fatalf("request body = %q", string(gotBody))
		}
	})

	t.Run("untrusted TLS certificate is rejected before the handler runs", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		// Same URL and credentials, but no trust root for the self-signed cert.
		tgt := &target.Resolved{
			AdminURL:      srv.URL,
			AdminUser:     "root",
			AdminPassword: "secret",
			AdminCA:       x509.NewCertPool(),
		}
		resp, body, err := doAdminRequest(context.Background(), tgt, http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil {
			t.Fatalf("doAdminRequest() succeeded against untrusted certificate")
		}
		if !strings.HasPrefix(err.Error(), "admin request failed: ") {
			t.Fatalf("error = %q, want admin request failure", err.Error())
		}
		if resp != nil || body != nil {
			t.Fatalf("doAdminRequest() = (%v, %v), want (nil, nil) on error", resp, body)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0 (TLS verification must fail handshake)", n)
		}
	})

	t.Run("HTTPS target without credentials fails before network", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		cases := []struct {
			name string
			user string
			pass string
		}{
			{"no credentials", "", ""},
			{"missing username", "", "secret"},
			{"missing password", "root", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tgt := &target.Resolved{AdminURL: srv.URL, AdminUser: tc.user, AdminPassword: tc.pass, AdminCA: serverCertPool(t, srv)}
				resp, body, err := doAdminRequest(context.Background(), tgt, http.MethodPost, adminTSQueryPath, []byte(`{}`))
				if err == nil {
					t.Fatal("doAdminRequest() error = nil, want credentials error")
				}
				if err.Error() != missingAdminCredentialsError {
					t.Fatalf("error = %q, want %q", err.Error(), missingAdminCredentialsError)
				}
				if resp != nil || body != nil {
					t.Fatalf("doAdminRequest() = (%v, %v), want (nil, nil) on fail-fast", resp, body)
				}
			})
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0 (fail-fast before sending)", n)
		}
	})

	t.Run("plain HTTP target with credentials is rejected before network", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		tgt := &target.Resolved{AdminURL: srv.URL, AdminUser: "root", AdminPassword: "secret"}
		_, _, err := doAdminRequest(context.Background(), tgt, http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil {
			t.Fatal("doAdminRequest() error = nil, want plain-auth rejection")
		}
		if !strings.Contains(err.Error(), "not permitted on a plain HTTP admin endpoint") {
			t.Fatalf("error = %q, want plain-auth rejection", err.Error())
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0", n)
		}
	})

	t.Run("plain HTTP without credentials sends no Authorization header", func(t *testing.T) {
		var (
			calls       atomic.Int32
			gotAuth     string
			authPresent bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			gotAuth = r.Header.Get("Authorization")
			_, authPresent = r.Header["Authorization"]
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		_, _, err := doAdminRequest(context.Background(), adminTargetForHTTP(srv), http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err != nil {
			t.Fatalf("doAdminRequest() unexpected error: %v", err)
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("handler call count = %d, want 1", n)
		}
		if authPresent || gotAuth != "" {
			t.Fatalf("Authorization header = %q (present=%v), want absent", gotAuth, authPresent)
		}
	})

	t.Run("redirects are not followed", func(t *testing.T) {
		var redirectCalls atomic.Int32
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer redirectTarget.Close()

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTarget.URL+"/restapi/ts/query", http.StatusFound)
		}))
		defer srv.Close()

		resp, body, err := doAdminRequest(context.Background(),
			adminTargetForTLS(t, srv, "root", "secret"),
			http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil {
			t.Fatal("doAdminRequest() followed or accepted a redirect")
		}
		if err.Error() != "admin API redirect rejected: status=302" {
			t.Fatalf("error = %q, want redirect rejection", err.Error())
		}
		if resp == nil || resp.StatusCode != http.StatusFound {
			t.Fatalf("resp status = %v, want 302", resp)
		}
		if body != nil {
			t.Fatalf("body = %q, want nil on redirect rejection", string(body))
		}
		if n := redirectCalls.Load(); n != 0 {
			t.Fatalf("redirect target was called %d times, want 0", n)
		}
	})

	t.Run("HTTP error statuses are sanitized and never echo upstream body", func(t *testing.T) {
		const upstreamSecret = "upstream-secret-body-marker"
		cases := []struct {
			status  int
			wantErr string
		}{
			{http.StatusBadRequest, "admin API client error: status=400"},
			{http.StatusUnauthorized, "admin API client error: status=401"},
			{http.StatusForbidden, "admin API client error: status=403"},
			{http.StatusNotFound, "admin API client error: status=404"},
			{http.StatusTooManyRequests, "admin API client error: status=429"},
			{http.StatusInternalServerError, "admin API server error: status=500"},
			{http.StatusBadGateway, "admin API server error: status=502"},
			{http.StatusServiceUnavailable, "admin API server error: status=503"},
		}
		for _, tc := range cases {
			t.Run(http.StatusText(tc.status), func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(upstreamSecret + strings.Repeat("y", 1000)))
				}))
				defer srv.Close()

				resp, body, err := doAdminRequest(context.Background(),
					adminTargetForTLS(t, srv, "root", "secret"),
					http.MethodPost, adminTSQueryPath, []byte(`{}`))
				if err == nil {
					t.Fatal("doAdminRequest() error = nil, want status error")
				}
				if err.Error() != tc.wantErr {
					t.Fatalf("error = %q, want exactly %q", err.Error(), tc.wantErr)
				}
				if strings.Contains(err.Error(), upstreamSecret) {
					t.Fatalf("error leaked upstream body: %q", err.Error())
				}
				if body != nil {
					t.Fatalf("body = %q, want nil on HTTP error", string(body))
				}
				if resp == nil || resp.StatusCode != tc.status {
					t.Fatalf("resp = %+v, want status %d", resp, tc.status)
				}
			})
		}
	})

	t.Run("unexpected 1xx/3xx/other statuses are rejected", func(t *testing.T) {
		// 204 is a 2xx with no body and will fail at parseAdminResponse, but a
		// 304 (not 2xx) must be rejected by the executor.
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotModified)
		}))
		defer srv.Close()

		_, _, err := doAdminRequest(context.Background(),
			adminTargetForTLS(t, srv, "root", "secret"),
			http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil || err.Error() != "admin API redirect rejected: status=304" {
			t.Fatalf("error = %v, want redirect rejection for 3xx", err)
		}
	})

	t.Run("oversized success response is rejected without buffering or echoing", func(t *testing.T) {
		const marker = "oversized-secret-marker"
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(marker))
			_, _ = w.Write(bytes.Repeat([]byte("x"), int(adminMaxResponseBytes)))
		}))
		defer srv.Close()

		resp, body, err := doAdminRequest(context.Background(),
			adminTargetForTLS(t, srv, "root", "secret"),
			http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil {
			t.Fatal("doAdminRequest() error = nil, want oversized response error")
		}
		if err.Error() != "admin response too large" {
			t.Fatalf("error = %q, want %q", err.Error(), "admin response too large")
		}
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("error leaked response content: %q", err.Error())
		}
		if body != nil {
			t.Fatalf("body length = %d, want nil on oversized response", len(body))
		}
		if resp == nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("resp = %+v, want status 200", resp)
		}
	})

	t.Run("connection failure is sanitized", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		pool := serverCertPool(t, srv)
		srv.Close()

		tgt := &target.Resolved{AdminURL: url, AdminUser: "root", AdminPassword: "conn-secret", AdminCA: pool}
		_, _, err := doAdminRequest(context.Background(), tgt, http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil {
			t.Fatal("doAdminRequest() error = nil, want request failure")
		}
		if !strings.HasPrefix(err.Error(), "admin request failed: ") {
			t.Fatalf("error = %q, want prefix %q", err.Error(), "admin request failed: ")
		}
		for _, forbidden := range []string{"conn-secret", "root:"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("error leaked %q: %q", forbidden, err.Error())
			}
		}
	})

	t.Run("cancelled context is reported as request failure", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
		}))
		defer srv.Close()
		defer close(release)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		defer cancel()

		_, _, err := doAdminRequest(ctx,
			adminTargetForTLS(t, srv, "root", "secret"),
			http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil {
			t.Fatal("doAdminRequest() error = nil, want request failure")
		}
		if !strings.HasPrefix(err.Error(), "admin request failed: ") {
			t.Fatalf("error = %q, want admin request failure", err.Error())
		}
		if !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("error = %q, want it to mention context canceled", err.Error())
		}
	})

	t.Run("request without body sends no Content-Type", func(t *testing.T) {
		var gotContentType string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotContentType = r.Header.Get("Content-Type")
			gotBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		if _, _, err := doAdminRequest(context.Background(), adminTargetForHTTP(srv), http.MethodGet, adminTSQueryPath, nil); err != nil {
			t.Fatalf("doAdminRequest() unexpected error: %v", err)
		}
		if gotContentType != "" {
			t.Fatalf("Content-Type = %q, want empty for a body-less request", gotContentType)
		}
		if len(gotBody) != 0 {
			t.Fatalf("request body = %q, want empty", string(gotBody))
		}
	})

	t.Run("only the fixed admin path is accepted", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		_, _, err := doAdminRequest(context.Background(), adminTargetForHTTP(srv), http.MethodGet, "/restapi/ddl", nil)
		if err == nil || err.Error() != "unsupported admin endpoint path" {
			t.Fatalf("error = %v, want unsupported admin endpoint path", err)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0", n)
		}
	})

	t.Run("nil target is denied before network", func(t *testing.T) {
		resp, body, err := doAdminRequest(context.Background(), nil, http.MethodPost, adminTSQueryPath, []byte(`{}`))
		if err == nil || err.Error() != errAdminTargetUnavailable {
			t.Fatalf("error = %v, want %q", err, errAdminTargetUnavailable)
		}
		if resp != nil || body != nil {
			t.Fatalf("doAdminRequest() = (%v, %v), want (nil, nil)", resp, body)
		}
	})

	t.Run("response body is closed by the executor", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		resp, _, err := doAdminRequest(context.Background(),
			adminTargetForTLS(t, srv, "root", "secret"),
			http.MethodGet, adminTSQueryPath, nil)
		if err != nil {
			t.Fatalf("doAdminRequest() unexpected error: %v", err)
		}
		if _, err := io.ReadAll(resp.Body); err == nil {
			t.Fatalf("reading resp.Body succeeded, want error because body is closed")
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("second resp.Body.Close() = %v, want nil (close must be idempotent)", err)
		}
	})

	t.Run("client timeout is 30 seconds", func(t *testing.T) {
		if adminRequestTimeout != 30*time.Second {
			t.Fatalf("adminRequestTimeout = %v, want %v", adminRequestTimeout, 30*time.Second)
		}
	})
}

// TestAdminHTTPClientHardening inspects the transport the executor builds for a
// target. It pins TLS verification (no InsecureSkipVerify), the target CA pool,
// no proxy, no redirect following, and a secure minimum TLS version.
func TestAdminHTTPClientHardening(t *testing.T) {
	pool := x509.NewCertPool()
	ep := &adminEndpoint{baseURL: "https://admin.example.com:8443", user: "root", password: "secret", ca: pool, useTLS: true}
	client := newAdminHTTPClient(ep)
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T, want *http.Transport", client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatalf("Transport.Proxy is non-nil, want nil (no environment proxy)")
	}
	if tr.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig is nil")
	}
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify = true, must never disable certificate verification")
	}
	if tr.TLSClientConfig.RootCAs != pool {
		t.Fatal("TLSClientConfig.RootCAs is not the target's CA pool")
	}
	if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want at least TLS 1.2", tr.TLSClientConfig.MinVersion)
	}
	if client.Timeout != adminRequestTimeout {
		t.Fatalf("client.Timeout = %v, want %v", client.Timeout, adminRequestTimeout)
	}
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil, redirects would be followed")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://admin.example.com:8443/restapi/ts/query", nil)
	if err := client.CheckRedirect(req, nil); err != http.ErrUseLastResponse {
		t.Fatalf("CheckRedirect() = %v, want http.ErrUseLastResponse", err)
	}
}

// TestAdminHTTPClientIgnoresProxyEnvironment proves the executor does not pick
// up HTTP(S)_PROXY environment variables: the target server is reached
// directly and the trap proxy receives no request.
func TestAdminHTTPClientIgnoresProxyEnvironment(t *testing.T) {
	var proxyCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("ALL_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")

	var targetCalls atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer targetSrv.Close()

	if _, _, err := doAdminRequest(context.Background(), adminTargetForHTTP(targetSrv), http.MethodPost, adminTSQueryPath, []byte(`{}`)); err != nil {
		t.Fatalf("doAdminRequest() unexpected error: %v", err)
	}
	if targetCalls.Load() != 1 {
		t.Fatalf("target calls = %d, want 1", targetCalls.Load())
	}
	if proxyCalls.Load() != 0 {
		t.Fatalf("proxy calls = %d, want 0 (proxy must not be used)", proxyCalls.Load())
	}
}
