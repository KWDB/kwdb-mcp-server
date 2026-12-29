package server

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestParseAllowedOrigins(t *testing.T) {
	got, err := ParseAllowedOrigins("https://App.Example.com, http://localhost:3000, https://app.example.com:443")
	if err != nil {
		t.Fatalf("ParseAllowedOrigins: %v", err)
	}
	want := []string{"https://app.example.com:443", "http://localhost:3000"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseAllowedOrigins = %#v, want %#v", got, want)
	}

	empty, err := ParseAllowedOrigins("   ")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty allowlist = %#v, %v; want nil, nil", empty, err)
	}

	for _, raw := range []string{"*", "null", "https://app.example.com/", "ftp://example.com", "http://example.com:0", "https://app.example.com,,"} {
		if _, err := ParseAllowedOrigins(raw); err == nil {
			t.Errorf("ParseAllowedOrigins(%q) succeeded, want error", raw)
		}
	}
}

func originTestHandler(t *testing.T, origins ...string) http.Handler {
	t.Helper()
	guard, err := newGuard("127.0.0.1:0", HTTPOptions{AllowedOrigins: origins, AuthTokenFile: testTokenFile(t)})
	if err != nil {
		t.Fatal(err)
	}
	return guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
}

func TestOriginGuard(t *testing.T) {
	handler := originTestHandler(t, "https://app.example.com:443", "http://localhost:3000")

	tests := []struct {
		name    string
		origins []string
		want    int
	}{
		{name: "no origin", want: http.StatusNoContent},
		{name: "allowed origin", origins: []string{"https://app.example.com"}, want: http.StatusNoContent},
		{name: "case-insensitive allowed origin", origins: []string{"https://APP.EXAMPLE.COM:443"}, want: http.StatusNoContent},
		{name: "second allowed origin", origins: []string{"http://localhost:3000"}, want: http.StatusNoContent},
		{name: "disallowed origin", origins: []string{"http://evil.example"}, want: http.StatusForbidden},
		{name: "opaque origin", origins: []string{"null"}, want: http.StatusForbidden},
		{name: "origin with path", origins: []string{"https://app.example.com/evil"}, want: http.StatusForbidden},
		{name: "multiple origin headers", origins: []string{"https://app.example.com", "http://localhost:3000"}, want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil)
			req.Header.Set("Authorization", testBearer)
			for _, origin := range tt.origins {
				req.Header.Add("Origin", origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}

func TestOriginGuardRejectsOriginWhenAllowlistEmpty(t *testing.T) {
	handler := originTestHandler(t)
	req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil)
	req.Header.Set("Authorization", testBearer)
	req.Header.Set("Origin", "http://localhost:3000")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestServeHTTPWithOptionsRejectsInvalidAllowedOrigin(t *testing.T) {
	s, err := CreateServer(testFixedDSN)
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	t.Cleanup(Cleanup)

	err = ServeHTTPWithOptions(s, "127.0.0.1:0", HTTPOptions{AuthTokenFile: testTokenFile(t), AllowedOrigins: []string{"*"}})
	if err == nil {
		t.Fatal("ServeHTTPWithOptions accepted wildcard origin")
	}
}
