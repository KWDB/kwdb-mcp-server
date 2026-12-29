package target

import (
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
)

func TestFixedPolicyBasics(t *testing.T) {
	p := mustNewPolicy(t, Config{DSN: fixedTestDSN})

	res, err := p.Resolve(nil)
	if err != nil {
		t.Fatalf("Resolve(nil): %v", err)
	}
	wantDSN := "postgresql://sqluser:sqlpass@db.example.com:26257/app"
	if res.DSN != wantDSN {
		t.Fatalf("fixed DSN = %q, want %q", res.DSN, wantDSN)
	}
	if res.AdminURL != "https://db.example.com:8080" {
		t.Fatalf("derived admin URL = %q, want https://db.example.com:8080", res.AdminURL)
	}
	if res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
		t.Fatalf("fixed admin fields = %q/%q/%v, want empty without credentials or CA", res.AdminUser, res.AdminPassword, res.AdminCA)
	}
	if res.Request {
		t.Fatal("fixed Resolve marked Request=true")
	}

	// A second call returns an independent copy.
	res.DSN = "mutated"
	res2, err := p.Resolve(nil)
	if err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if res2.DSN != wantDSN {
		t.Fatalf("policy state was mutated by caller: %q", res2.DSN)
	}

	// Empty Mode defaults to fixed.
	p2 := mustNewPolicy(t, Config{Mode: "", DSN: fixedTestDSN})
	res2, err = p2.Resolve(nil)
	if err != nil || res2.DSN != wantDSN || res2.Request {
		t.Fatalf("empty Mode did not default to fixed: %+v, %v", res2, err)
	}
}

func TestFixedRejectsAnyTargetHeader(t *testing.T) {
	p := mustNewPolicy(t, Config{DSN: fixedTestDSN})
	cases := []struct {
		name string
		h    http.Header
	}{
		{"database header", http.Header{HeaderDatabaseURI: []string{"postgresql://u:p@other.example.com:26257/db"}}},
		{"empty database header", http.Header{HeaderDatabaseURI: []string{""}}},
		{"admin header", http.Header{HeaderAdminBaseURL: []string{"https://ops.example.com:8443"}}},
		{"empty admin header", http.Header{HeaderAdminBaseURL: []string{""}}},
		{"lowercase key", http.Header{"x-database-uri": []string{"postgresql://u:p@other.example.com:26257/db"}}},
		{"multiple values", http.Header{HeaderDatabaseURI: []string{"a", "b"}}},
		{"key with no values", http.Header{HeaderAdminBaseURL: []string{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := p.Resolve(tc.h)
			if res != nil {
				t.Fatalf("expected nil Resolved, got %+v", res)
			}
			wantForbidden(t, err, false)
			if strings.Contains(err.Error(), "sqluser") || strings.Contains(err.Error(), "other.example.com") {
				t.Fatalf("fixed-mode error leaks target detail: %v", err)
			}
		})
	}

	t.Run("unrelated headers allowed", func(t *testing.T) {
		res, err := p.Resolve(http.Header{"X-Request-Id": []string{"abc"}})
		if err != nil || res == nil || res.DSN == "" {
			t.Fatalf("unrelated header rejected: %+v, %v", res, err)
		}
	})
}

func TestFixedModeConfigValidation(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := generateTestCerts(t)
	caPath := writeTestFile(t, dir, "ca.pem", caPEM)
	credPath := writeTestFile(t, dir, "admin.json", []byte(`{"username":"ops","password":"admin-secret"}`))
	badCAPath := writeTestFile(t, dir, "bad-ca.pem", []byte("garbage"))

	cases := []struct {
		name string
		cfg  Config
	}{
		{"unknown mode", Config{Mode: "bogus", DSN: fixedTestDSN}},
		{"missing DSN", Config{Mode: ModeFixed}},
		{"fixed with authorization allowlist", Config{Mode: ModeFixed, Authorization: AuthorizationAllowlist, DSN: fixedTestDSN}},
		{"fixed with authorization delegated", Config{Mode: ModeFixed, Authorization: AuthorizationDelegated, DSN: fixedTestDSN}},
		{"fixed with unknown authorization", Config{Mode: ModeFixed, Authorization: "other", DSN: fixedTestDSN}},
		{"fixed with policy file", Config{Mode: ModeFixed, DSN: fixedTestDSN, PolicyFile: credPath}},
		{"credentials file and reuse", Config{Mode: ModeFixed, DSN: fixedTestDSN, AdminCredentialsFile: credPath, AdminUseDBCredentials: true}},
		{"plain admin with credentials file", Config{Mode: ModeFixed, DSN: fixedTestDSN, AdminBaseURL: "http://ops.example.com:8080", AdminCredentialsFile: credPath}},
		{"plain admin with reuse", Config{Mode: ModeFixed, DSN: fixedTestDSN, AdminBaseURL: "http://ops.example.com:8080", AdminUseDBCredentials: true}},
		{"invalid admin CA", Config{Mode: ModeFixed, DSN: fixedTestDSN, AdminCAFile: badCAPath}},
		{"invalid admin base URL", Config{Mode: ModeFixed, DSN: fixedTestDSN, AdminBaseURL: "ops.example.com:8443"}},
		{"invalid allowed hosts", Config{Mode: ModeFixed, DSN: fixedTestDSN, AllowedDBHosts: ","}},
		{"DSN outside allowlist", Config{Mode: ModeFixed, DSN: fixedTestDSN, AllowedDBHosts: "other.example.com:26257"}},
		{"admin outside allowlist", Config{Mode: ModeFixed, DSN: fixedTestDSN, AdminBaseURL: "https://ops.example.com:8443", AllowedDBHosts: "db.example.com:26257"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg); err == nil {
				t.Fatalf("expected config error for %s", tc.name)
			}
		})
	}

	// Valid combinations that must remain accepted.
	valid := []Config{
		{Mode: ModeFixed, DSN: fixedTestDSN, AdminCAFile: caPath},
		{Mode: ModeFixed, DSN: fixedTestDSN, AdminCredentialsFile: credPath, AdminBaseURL: "https://ops.example.com:8443"},
		{Mode: ModeFixed, DSN: fixedTestDSN, AdminUseDBCredentials: true, AdminBaseURL: "https://ops.example.com:8443"},
		{Mode: ModeFixed, DSN: fixedTestDSN, AdminBaseURL: "http://ops.example.com:8080"},
	}
	for i, cfg := range valid {
		if _, err := New(cfg); err != nil {
			t.Fatalf("valid fixed config %d rejected: %v", i, err)
		}
	}
}

func TestFixedDSNParsing(t *testing.T) {
	t.Run("default port is explicit", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://user:pw@db.example.com/app"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN != "postgresql://user:pw@db.example.com:26257/app" {
			t.Fatalf("normalized DSN = %q", res.DSN)
		}
		if strings.Contains(res.DSN, "sslmode") {
			t.Fatalf("fixed DSN gained an unexpected sslmode default: %q", res.DSN)
		}
	})

	t.Run("fixed parameters are preserved", func(t *testing.T) {
		raw := "postgresql://user:pw@db.example.com:26257/app?sslmode=require&connect_timeout=05&sslcert=%2Ftmp%2Fclient.crt&sslkey=%2Ftmp%2Fclient.key&sslrootcert=%2Ftmp%2Fca.crt"
		p := mustNewPolicy(t, Config{DSN: raw})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		q := parseDSNQuery(t, res.DSN)
		if q.Get("sslmode") != "require" || q.Get("connect_timeout") != "5" ||
			q.Get("sslcert") != "/tmp/client.crt" || q.Get("sslkey") != "/tmp/client.key" || q.Get("sslrootcert") != "/tmp/ca.crt" {
			t.Fatalf("fixed query parameters = %v", q)
		}
	})

	for _, mode := range []string{"disable", "require", "verify-ca", "verify-full"} {
		t.Run("fixed sslmode "+mode, func(t *testing.T) {
			p := mustNewPolicy(t, Config{DSN: "postgresql://user:pw@db.example.com:26257/app?sslmode=" + mode})
			res, err := p.Resolve(nil)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if q := parseDSNQuery(t, res.DSN); q.Get("sslmode") != mode {
				t.Fatalf("sslmode = %q, want %q", q.Get("sslmode"), mode)
			}
		})
	}

	const secret = "TOPSECRET123"
	for _, tc := range []struct {
		name string
		dsn  string
	}{
		{"wrong scheme", "postgres://user:" + secret + "@db.example.com:26257/app"},
		{"invalid port", "postgresql://user:" + secret + "@db.example.com:notaport/app"},
		{"zero port", "postgresql://user:" + secret + "@db.example.com:0/app"},
		{"missing db", "postgresql://user:" + secret + "@db.example.com:26257"},
		{"missing host", "postgresql://user:" + secret + "@:26257/app"},
		{"missing user", "postgresql://:" + secret + "@db.example.com:26257/app"},
		{"no userinfo", "postgresql://db.example.com:26257/app"},
		{"unknown param", "postgresql://user:" + secret + "@db.example.com:26257/app?foo=bar"},
		{"host override param", "postgresql://user:" + secret + "@db.example.com:26257/app?host=evil.example.com"},
		{"port override param", "postgresql://user:" + secret + "@db.example.com:26257/app?port=1"},
		{"duplicate sslmode", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=verify-full&sslmode=disable"},
		{"duplicate connect_timeout", "postgresql://user:" + secret + "@db.example.com:26257/app?connect_timeout=5&connect_timeout=6"},
		{"connect_timeout too high", "postgresql://user:" + secret + "@db.example.com:26257/app?connect_timeout=31"},
		{"connect_timeout zero", "postgresql://user:" + secret + "@db.example.com:26257/app?connect_timeout=0"},
		{"connect_timeout non-numeric", "postgresql://user:" + secret + "@db.example.com:26257/app?connect_timeout=abc"},
		{"connect_timeout signed", "postgresql://user:" + secret + "@db.example.com:26257/app?connect_timeout=%2B5"},
		{"sslmode allow", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=allow"},
		{"sslmode prefer", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=prefer"},
		{"sslmode empty", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode="},
		{"sslmode uppercase key", "postgresql://user:" + secret + "@db.example.com:26257/app?SSLMODE=verify-full"},
		{"fragment", "postgresql://user:" + secret + "@db.example.com:26257/app#frag"},
		{"empty sslcert", "postgresql://user:" + secret + "@db.example.com:26257/app?sslcert="},
		{"unescaped at", "postgresql://user:sec@ret@db.example.com:26257/app"},
		{"leading whitespace", " postgresql://user:" + secret + "@db.example.com:26257/app"},
		{"unbracketed ipv6", "postgresql://user:" + secret + "@::1:26257/app"},
		{"trailing colon port", "postgresql://user:" + secret + "@db.example.com:/app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Config{DSN: tc.dsn})
			if err == nil {
				t.Fatalf("expected DSN error for %s", tc.name)
			}
			if errors.Is(err, ErrForbidden) {
				t.Fatalf("configuration error must not be ErrForbidden: %v", err)
			}
			for _, leak := range []string{secret, "sec@ret"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("DSN error leaks %q: %v", leak, err)
				}
			}
		})
	}
}

func TestFixedAdminCredentialMatrix(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := generateTestCerts(t)
	caPath := writeTestFile(t, dir, "ca.pem", caPEM)
	credPath := writeTestFile(t, dir, "admin.json", []byte(`{"username":"ops","password":"admin-secret"}`))

	t.Run("reuse fixed SQL credentials for HTTPS admin", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://sqluser:sqlpass@db.example.com:26257/app", AdminBaseURL: "https://ops.example.com:8443", AdminUseDBCredentials: true})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://ops.example.com:8443" || res.AdminUser != "sqluser" || res.AdminPassword != "sqlpass" {
			t.Fatalf("reused admin fields = %q %q/%q", res.AdminURL, res.AdminUser, res.AdminPassword)
		}
	})

	t.Run("reuse with passwordless SQL", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://sqluser@db.example.com:26257/app", AdminBaseURL: "https://ops.example.com:8443", AdminUseDBCredentials: true})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminUser != "sqluser" || res.AdminPassword != "" {
			t.Fatalf("passwordless reuse admin fields = %q/%q", res.AdminUser, res.AdminPassword)
		}
	})

	t.Run("reuse for derived HTTPS admin", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://sqluser:sqlpass@db.example.com:26257/app", AdminUseDBCredentials: true})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" || res.AdminUser != "sqluser" || res.AdminPassword != "sqlpass" {
			t.Fatalf("derived reuse admin fields = %q %q/%q", res.AdminURL, res.AdminUser, res.AdminPassword)
		}
	})

	t.Run("IPv6 explicit admin origin", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://sqluser:sqlpass@[::1]:26257/app", AdminBaseURL: "https://[::1]:8443"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://[::1]:8443" {
			t.Fatalf("IPv6 admin URL = %q", res.AdminURL)
		}
	})

	t.Run("credentials file for HTTPS admin", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AdminBaseURL: "https://ops.example.com:8443", AdminCredentialsFile: credPath})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminUser != "ops" || res.AdminPassword != "admin-secret" {
			t.Fatalf("file admin fields = %q/%q", res.AdminUser, res.AdminPassword)
		}
	})

	t.Run("plain HTTP admin strips credentials", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AdminBaseURL: "http://db.example.com:8080", AdminCAFile: caPath})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "http://db.example.com:8080" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
			t.Fatalf("plain admin fields = %+v", res)
		}
	})

	t.Run("HTTPS admin without credentials stays empty", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AdminBaseURL: "https://ops.example.com:8443", AdminCAFile: caPath})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://ops.example.com:8443" || res.AdminUser != "" || res.AdminPassword != "" {
			t.Fatalf("unconfigured admin fields = %+v", res)
		}
		if res.AdminCA == nil {
			t.Fatal("HTTPS admin did not receive the configured admin CA")
		}
	})

	t.Run("admin origin normalization", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AdminBaseURL: "HTTPS://OPS.Example.com:443/"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://ops.example.com" {
			t.Fatalf("admin URL = %q, want https://ops.example.com", res.AdminURL)
		}
	})

	t.Run("derived admin is HTTPS even with SQL disable", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://sqluser:sqlpass@db.example.com:26257/app?sslmode=disable"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin = %q, want https://db.example.com:8080", res.AdminURL)
		}
	})

	badAdmins := []struct {
		name string
		url  string
	}{
		{"relative", "ops.example.com:8443"},
		{"userinfo", "https://user:TOPSECRET456@ops.example.com:8443"},
		{"path", "https://ops.example.com:8443/restapi"},
		{"double slash path", "https://ops.example.com:8443//"},
		{"query", "https://ops.example.com:8443?token=TOPSECRET456"},
		{"empty query", "https://ops.example.com:8443?"},
		{"fragment", "https://ops.example.com:8443#x"},
		{"ftp scheme", "ftp://ops.example.com:8443"},
		{"missing host", "https://:8443"},
		{"bad port", "https://ops.example.com:99999"},
		{"empty port", "https://ops.example.com:"},
		{"unbracketed ipv6", "https://::1:8443"},
	}
	for _, tc := range badAdmins {
		t.Run("bad admin "+tc.name, func(t *testing.T) {
			_, err := New(Config{DSN: fixedTestDSN, AdminBaseURL: tc.url})
			if err == nil {
				t.Fatalf("expected admin URL error for %s", tc.name)
			}
			if strings.Contains(err.Error(), "TOPSECRET456") {
				t.Fatalf("admin URL error leaks secret: %v", err)
			}
		})
	}
}

func TestFixedAllowedHosts(t *testing.T) {
	t.Run("exact SQL and derived admin ports allowed", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AllowedDBHosts: "db.example.com:26257,db.example.com:8080"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN == "" || res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("Resolve = %+v", res)
		}
	})

	t.Run("denied derived admin only empties AdminURL", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AllowedDBHosts: "db.example.com:26257", AdminUseDBCredentials: true})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN == "" {
			t.Fatal("SQL DSN must remain available when derived admin is denied")
		}
		if res.AdminURL != "" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
			t.Fatalf("denied derived admin fields = %+v, want all empty", res)
		}
	})

	t.Run("bare host allows every port", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: fixedTestDSN, AllowedDBHosts: "db.example.com"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin = %q", res.AdminURL)
		}
	})

	t.Run("case-insensitive host matching", func(t *testing.T) {
		p := mustNewPolicy(t, Config{DSN: "postgresql://user:pw@DB.Example.com:26257/app", AllowedDBHosts: "db.example.com:26257,db.example.com:8080"})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin = %q", res.AdminURL)
		}
	})

	t.Run("IPv6 allowed hosts and derived URL", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			DSN:            "postgresql://user:pw@[::1]:26257/app",
			AllowedDBHosts: "[::1]:26257,[::1]:8080",
		})
		res, err := p.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN != "postgresql://user:pw@[::1]:26257/app" {
			t.Fatalf("IPv6 DSN = %q", res.DSN)
		}
		if res.AdminURL != "https://[::1]:8080" {
			t.Fatalf("IPv6 derived admin = %q", res.AdminURL)
		}
	})

	for _, bad := range []string{",", "db.example.com:", "db.example.com:99999", "http://db.example.com", "*", "db..example.com", "db.example.com:26257,"} {
		t.Run("invalid allowed hosts "+bad, func(t *testing.T) {
			_, err := New(Config{DSN: fixedTestDSN, AllowedDBHosts: bad})
			if err == nil {
				t.Fatalf("expected invalid allowlist error for %q", bad)
			}
		})
	}

	t.Run("allowlist entries and separators are trimmed", func(t *testing.T) {
		if _, err := New(Config{DSN: fixedTestDSN, AllowedDBHosts: "  db.example.com:26257 , db.example.com:8080  "}); err != nil {
			t.Fatalf("trimmed valid allowlist rejected: %v", err)
		}
	})
}

func TestRequestModeConfigValidation(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := generateTestCerts(t)
	caPath := writeTestFile(t, dir, "ca.pem", caPEM)
	badCAPath := writeTestFile(t, dir, "bad-ca.pem", []byte("garbage"))

	invalid := []struct {
		name string
		cfg  Config
	}{
		{"allowlist default without hosts", Config{Mode: ModeRequest}},
		{"allowlist with whitespace hosts", Config{Mode: ModeRequest, Authorization: AuthorizationAllowlist, AllowedDBHosts: "  "}},
		{"allowlist with empty list", Config{Mode: ModeRequest, Authorization: AuthorizationAllowlist, AllowedDBHosts: ","}},
		{"unknown authorization", Config{Mode: ModeRequest, Authorization: "bogus", AllowedDBHosts: "db.example.com"}},
		{"request with startup DSN", Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, DSN: fixedTestDSN}},
		{"request with admin base URL", Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, AdminBaseURL: "https://ops.example.com:8443"}},
		{"request with admin credentials file", Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, AdminCredentialsFile: "/tmp/admin.json"}},
		{"request with reuse flag", Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, AdminUseDBCredentials: true}},
		{"request with invalid allowed hosts", Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, AllowedDBHosts: "http://db.example.com"}},
		{"request with invalid admin CA", Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, AdminCAFile: badCAPath}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg); err == nil {
				t.Fatalf("expected config error for %s", tc.name)
			}
		})
	}

	valid := []Config{
		{Mode: ModeRequest, Authorization: AuthorizationDelegated},
		{Mode: ModeRequest, Authorization: AuthorizationDelegated, AllowedDBHosts: "db.example.com:26257"},
		{Mode: ModeRequest, Authorization: AuthorizationAllowlist, AllowedDBHosts: "db.example.com"},
		{Mode: ModeRequest, Authorization: AuthorizationAllowlist, AllowedDBHosts: "db.example.com:26257", AdminCAFile: caPath},
		{Mode: ModeRequest, Authorization: AuthorizationDelegated, AdminCAFile: caPath},
	}
	for i, cfg := range valid {
		if _, err := New(cfg); err != nil {
			t.Fatalf("valid request config %d rejected: %v", i, err)
		}
	}
}

func TestRequestResolveNoPolicyDelegated(t *testing.T) {
	p := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated})

	t.Run("missing both headers yields empty resolved", func(t *testing.T) {
		for _, h := range []http.Header{nil, {}, {"X-Request-Id": []string{"abc"}}} {
			res, err := p.Resolve(h)
			if err != nil {
				t.Fatalf("Resolve(%v): %v", h, err)
			}
			if res == nil || !res.Request || res.DSN != "" || res.AdminURL != "" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
				t.Fatalf("Resolve(%v) = %+v, want empty Resolved with Request=true", h, res)
			}
		}
	})

	t.Run("DSN only normalizes and infers admin", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@DB.Example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN != "postgresql://user:pw@db.example.com:26257/app?sslmode=verify-full" {
			t.Fatalf("normalized request DSN = %q", res.DSN)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin URL = %q", res.AdminURL)
		}
		if res.AdminUser != "user" || res.AdminPassword != "pw" || res.AdminCA != nil {
			t.Fatalf("derived admin fields = %q/%q/%v", res.AdminUser, res.AdminPassword, res.AdminCA)
		}
		if !res.Request {
			t.Fatal("request Resolve did not set Request=true")
		}
	})

	t.Run("passwordless DSN keeps admin user with empty password", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN != "postgresql://user@db.example.com:26257/app?sslmode=verify-full" {
			t.Fatalf("passwordless DSN = %q", res.DSN)
		}
		if res.AdminURL != "https://db.example.com:8080" || res.AdminUser != "user" || res.AdminPassword != "" {
			t.Fatalf("passwordless admin fields = %+v", res)
		}
	})

	t.Run("explicit empty password segment is normalized away", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN != "postgresql://user@db.example.com:26257/app?sslmode=verify-full" {
			t.Fatalf("empty-password DSN = %q", res.DSN)
		}
		if res.AdminPassword != "" {
			t.Fatalf("empty-password admin password = %q", res.AdminPassword)
		}
	})

	t.Run("connect_timeout is bounded and normalized", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app?sslmode=verify-full&connect_timeout=05"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		q := parseDSNQuery(t, res.DSN)
		if q.Get("sslmode") != "verify-full" || q.Get("connect_timeout") != "5" {
			t.Fatalf("normalized query = %v", q)
		}
	})

	t.Run("userinfo percent-encoding round-trips", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://us%40er:p%40ss%3Aword@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		u, err := url.Parse(res.DSN)
		if err != nil {
			t.Fatalf("parse normalized DSN: %v", err)
		}
		if u.User.Username() != "us@er" {
			t.Fatalf("username = %q", u.User.Username())
		}
		if got, _ := u.User.Password(); got != "p@ss:word" {
			t.Fatalf("password = %q", got)
		}
		if res.AdminUser != "us@er" || res.AdminPassword != "p@ss:word" {
			t.Fatalf("admin creds = %q/%q", res.AdminUser, res.AdminPassword)
		}
	})

	t.Run("IPv6 DSN and derived admin URL", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@[::1]:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN != "postgresql://user:pw@[::1]:26257/app?sslmode=verify-full" {
			t.Fatalf("IPv6 DSN = %q", res.DSN)
		}
		if res.AdminURL != "https://[::1]:8080" {
			t.Fatalf("IPv6 derived admin = %q", res.AdminURL)
		}
	})

	const secret = "TOPSECRET123"
	badDSNs := []struct {
		name string
		dsn  string
	}{
		{"disable without policy", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=disable"},
		{"require", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=require"},
		{"verify-ca", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=verify-ca"},
		{"allow", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=allow"},
		{"prefer", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=prefer"},
		{"unknown sslmode", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=bogus"},
		{"empty sslmode", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode="},
		{"missing port", "postgresql://user:" + secret + "@db.example.com/app"},
		{"unknown param", "postgresql://user:" + secret + "@db.example.com:26257/app?foo=bar"},
		{"duplicate sslmode", "postgresql://user:" + secret + "@db.example.com:26257/app?sslmode=verify-full&sslmode=disable"},
		{"client sslrootcert", "postgresql://user:" + secret + "@db.example.com:26257/app?sslrootcert=%2Fetc%2Fpasswd"},
		{"client sslcert", "postgresql://user:" + secret + "@db.example.com:26257/app?sslcert=%2Ftmp%2Fc"},
		{"client sslkey", "postgresql://user:" + secret + "@db.example.com:26257/app?sslkey=%2Ftmp%2Fk"},
		{"connect_timeout too high", "postgresql://user:" + secret + "@db.example.com:26257/app?connect_timeout=31"},
		{"fragment", "postgresql://user:" + secret + "@db.example.com:26257/app#x"},
		{"wrong scheme", "postgres://user:" + secret + "@db.example.com:26257/app"},
		{"missing db", "postgresql://user:" + secret + "@db.example.com:26257"},
		{"empty value", ""},
		{"whitespace", "   "},
	}
	for _, tc := range badDSNs {
		t.Run("bad DSN "+tc.name, func(t *testing.T) {
			res, err := p.Resolve(header(HeaderDatabaseURI, tc.dsn))
			if res != nil {
				t.Fatalf("expected nil Resolved, got %+v", res)
			}
			wantForbidden(t, err, tc.name == "disable without policy")
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks secret: %v", err)
			}
		})
	}

	t.Run("duplicate and malformed headers", func(t *testing.T) {
		dup := http.Header{}
		dup.Add(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app")
		dup.Add(HeaderDatabaseURI, "postgresql://user:pw@db2.example.com:26257/app")
		_, err := p.Resolve(dup)
		wantForbidden(t, err, false)

		cased := http.Header{}
		cased[HeaderDatabaseURI] = []string{"postgresql://user:pw@db.example.com:26257/app"}
		cased["x-database-uri"] = []string{"postgresql://user:pw@db2.example.com:26257/app"}
		_, err = p.Resolve(cased)
		wantForbidden(t, err, false)

		dupAdmin := http.Header{}
		dupAdmin.Add(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app")
		dupAdmin.Add(HeaderAdminBaseURL, "https://db.example.com:8443")
		dupAdmin.Add(HeaderAdminBaseURL, "https://db.example.com:9443")
		_, err = p.Resolve(dupAdmin)
		wantForbidden(t, err, false)
	})

	t.Run("admin header without DSN", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderAdminBaseURL, "https://db.example.com:8443"))
		wantForbidden(t, err, false)
		_, err = p.Resolve(header(HeaderAdminBaseURL, "not-a-url"))
		wantForbidden(t, err, false)
		_, err = p.Resolve(header(HeaderAdminBaseURL, ""))
		wantForbidden(t, err, false)
	})
}

func TestRequestResolveAdminPairing(t *testing.T) {
	p := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated})
	dsn := "postgresql://user:pw@db.example.com:26257/app"

	t.Run("explicit same-host HTTPS admin", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, "https://DB.Example.com:8443/"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8443" {
			t.Fatalf("admin URL = %q", res.AdminURL)
		}
		if res.AdminUser != "user" || res.AdminPassword != "pw" || res.AdminCA != nil {
			t.Fatalf("admin fields = %+v", res)
		}
	})

	t.Run("default HTTPS port omitted", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, "https://db.example.com:443"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com" {
			t.Fatalf("admin URL = %q", res.AdminURL)
		}
	})

	t.Run("cross-host admin is forbidden", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, "https://ops.example.com:8443"))
		wantForbidden(t, err, true)
	})

	t.Run("same-host plain HTTP admin is forbidden without policy", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, "http://db.example.com:8080"))
		wantForbidden(t, err, true)
	})

	t.Run("IPv6 same-host admin", func(t *testing.T) {
		ipv6DSN := "postgresql://user:pw@[::1]:26257/app"
		res, err := p.Resolve(header(HeaderDatabaseURI, ipv6DSN, HeaderAdminBaseURL, "https://[::1]:8443"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://[::1]:8443" {
			t.Fatalf("IPv6 admin URL = %q", res.AdminURL)
		}
		res, err = p.Resolve(header(HeaderDatabaseURI, ipv6DSN, HeaderAdminBaseURL, "https://[::1]:443"))
		if err != nil {
			t.Fatalf("Resolve default-port IPv6: %v", err)
		}
		if res.AdminURL != "https://[::1]" {
			t.Fatalf("default-port IPv6 admin URL = %q", res.AdminURL)
		}
	})

	t.Run("malformed admin headers never echo secrets", func(t *testing.T) {
		for _, bad := range []string{
			"https://user:TOPSECRET456@db.example.com:8443",
			"https://db.example.com:8443/path?token=TOPSECRET456",
			"https://db.example.com:8443#TOPSECRET456",
			"db.example.com:8443",
			"https://db.example.com:",
			"https://db.example.com:99999",
			"https://::1:8443",
		} {
			_, err := p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, bad))
			wantForbidden(t, err, false)
			if strings.Contains(err.Error(), "TOPSECRET456") {
				t.Fatalf("admin header error leaks secret: %v", err)
			}
		}
	})
}

func TestRequestResolveAllowlist(t *testing.T) {
	t.Run("exact SQL and admin ports", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db.example.com:26257,db.example.com:8080",
		})
		dsn := "postgresql://user:pw@db.example.com:26257/app"
		res, err := p.Resolve(header(HeaderDatabaseURI, dsn))
		if err != nil {
			t.Fatalf("Resolve DSN only: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin = %q", res.AdminURL)
		}
		res, err = p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, "https://db.example.com:8080"))
		if err != nil {
			t.Fatalf("Resolve explicit admin: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("explicit admin = %q", res.AdminURL)
		}
		res, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26258/app"))
		if err == nil {
			t.Fatalf("expected non-listed SQL port to fail, got %+v", res)
		}
		wantForbidden(t, err, true)
		_, err = p.Resolve(header(HeaderDatabaseURI, dsn, HeaderAdminBaseURL, "https://db.example.com:8443"))
		wantForbidden(t, err, true)
	})

	t.Run("theoretical allowlist lists SQL only", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db.example.com:26257",
		})
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN == "" {
			t.Fatal("SQL DSN missing")
		}
		if res.AdminURL != "" || res.AdminUser != "" || res.AdminPassword != "" {
			t.Fatalf("derived unapproved admin = %+v, want empty", res)
		}
		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app", HeaderAdminBaseURL, "https://db.example.com:8080"))
		wantForbidden(t, err, true)
	})

	t.Run("bare host entry permits derived admin", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db.example.com",
		})
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin = %q", res.AdminURL)
		}
	})

	t.Run("SQL host outside allowlist is forbidden", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db.example.com:26257,db.example.com:8080",
		})
		_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@other.example.com:26257/app"))
		wantForbidden(t, err, true)
	})
}

func TestRequestResolvePolicyDecisions(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := generateTestCerts(t)
	instanceCAPath := writeTestFile(t, dir, "instance-ca.pem", caPEM)
	policyBody := `[
 {"sql":"db-a.example.com:26257","adminOrigins":["https://db-a.example.com:8080","https://ops-a.example.com:8443"]},
 {"sql":"db-b.example.com:26257","adminOrigins":["https://db-b.example.com:8080"],"allowInsecureSQL":true},
 {"sql":"db-c.example.com:26257","adminOrigins":[]}
]`
	policyPath := writeTestFile(t, dir, "targets.json", []byte(policyBody))
	p := mustNewPolicy(t, Config{
		Mode:          ModeRequest,
		Authorization: AuthorizationDelegated,
		PolicyFile:    policyPath,
		AdminCAFile:   instanceCAPath,
	})

	t.Run("derived admin for approved rule uses instance CA", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://userA:pwA@db-a.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db-a.example.com:8080" || res.AdminUser != "userA" || res.AdminPassword != "pwA" {
			t.Fatalf("derived admin fields = %+v", res)
		}
		if res.AdminCA == nil || res.AdminCA != p.adminCA {
			t.Fatal("derived admin did not use instance AdminCAFile")
		}
	})

	t.Run("explicit approved admin and per-request isolation", func(t *testing.T) {
		resA, err := p.Resolve(header(
			HeaderDatabaseURI, "postgresql://userA:pwA@db-a.example.com:26257/app",
			HeaderAdminBaseURL, "https://ops-a.example.com:8443",
		))
		if err != nil {
			t.Fatalf("Resolve A: %v", err)
		}
		resB, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://userB:pwB@db-b.example.com:26257/app?sslmode=disable"))
		if err != nil {
			t.Fatalf("Resolve B: %v", err)
		}
		if resA.DSN == resB.DSN {
			t.Fatalf("requests shared DSN: %q", resA.DSN)
		}
		if resA.AdminURL != "https://ops-a.example.com:8443" || resA.AdminUser != "userA" || resA.AdminPassword != "pwA" {
			t.Fatalf("request A admin fields = %+v", resA)
		}
		if resB.AdminURL != "https://db-b.example.com:8080" || resB.AdminUser != "userB" || resB.AdminPassword != "pwB" {
			t.Fatalf("request B admin fields = %+v", resB)
		}
		if !strings.Contains(resB.DSN, "sslmode=disable") {
			t.Fatalf("request B DSN = %q, want approved disable", resB.DSN)
		}
	})

	t.Run("rule without admin origins has no admin", func(t *testing.T) {
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-c.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
			t.Fatalf("db-c admin fields = %+v, want empty", res)
		}
		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-c.example.com:26257/app", HeaderAdminBaseURL, "https://db-c.example.com:8080"))
		wantForbidden(t, err, true)
	})

	t.Run("disable approved only for allowInsecureSQL rule", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app?sslmode=disable"))
		wantForbidden(t, err, true)
		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app?sslmode=require"))
		wantForbidden(t, err, false)
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app?sslmode=verify-full"))
		if err != nil {
			t.Fatalf("verify-full rejected: %v", err)
		}
		if q := parseDSNQuery(t, res.DSN); q.Get("sslmode") != "verify-full" {
			t.Fatalf("sslmode = %q", q.Get("sslmode"))
		}
	})

	t.Run("unlisted cross-host SQL is forbidden", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26258/app"))
		wantForbidden(t, err, true)
		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@evil.example.com:26257/app"))
		wantForbidden(t, err, true)
	})

	t.Run("derived admin denied when only non-8080 origin approved", func(t *testing.T) {
		body := `[{"sql":"db.example.com:26257","adminOrigins":["https://ops.example.com:8443","http://db.example.com:8080"],"allowPlainAdmin":true}]`
		path := writeTestFile(t, dir, "derived-denied.json", []byte(body))
		pp := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: path})
		res, err := pp.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.DSN == "" {
			t.Fatal("SQL DSN missing")
		}
		if res.AdminURL != "" {
			t.Fatalf("derived admin = %q, want empty (plain HTTP origin must not be inferred)", res.AdminURL)
		}
		// Explicitly requesting the approved plain HTTP origin succeeds.
		res, err = pp.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app", HeaderAdminBaseURL, "http://db.example.com:8080"))
		if err != nil {
			t.Fatalf("Resolve explicit plain admin: %v", err)
		}
		if res.AdminURL != "http://db.example.com:8080" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
			t.Fatalf("plain admin fields = %+v", res)
		}
	})
}

func TestRequestPolicyAllowlistNarrows(t *testing.T) {
	dir := t.TempDir()
	body := `[{"sql":"db.example.com:26257","adminOrigins":["https://db.example.com:8080"]}]`
	path := writeTestFile(t, dir, "targets.json", []byte(body))

	t.Run("allowlist must cover rule admin origin", func(t *testing.T) {
		if _, err := New(Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db.example.com:26257",
			PolicyFile:     path,
		}); err == nil {
			t.Fatal("expected startup failure because the rule admin origin is outside allowed-db-hosts")
		}
	})

	t.Run("allowlist includes derived admin port", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db.example.com:26257,db.example.com:8080",
			PolicyFile:     path,
		})
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://db.example.com:8080" {
			t.Fatalf("derived admin = %q", res.AdminURL)
		}
	})
}

func TestPolicyIPv6AdminOrigin(t *testing.T) {
	dir := t.TempDir()
	body := `[{"sql":"[::1]:26257","adminOrigins":["https://[::1]:8443"]}]`
	path := writeTestFile(t, dir, "ipv6.json", []byte(body))
	p := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: path})
	res, err := p.Resolve(header(
		HeaderDatabaseURI, "postgresql://user:pw@[::1]:26257/app",
		HeaderAdminBaseURL, "https://[::1]:8443",
	))
	if err != nil {
		t.Fatalf("Resolve IPv6 policy target: %v", err)
	}
	if res.AdminURL != "https://[::1]:8443" || res.AdminUser != "user" || res.AdminPassword != "pw" {
		t.Fatalf("IPv6 policy admin fields = %+v", res)
	}
}

func TestErrorRedactionAndNilPolicy(t *testing.T) {
	p := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated})
	const secret = "TOPSECRET123"

	_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:"+secret+"@db.example.com:26257/app?sslmode=require"))
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("request DSN error missing or leaks secret: %v", err)
	}
	_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app", HeaderAdminBaseURL, "https://user:"+secret+"@db.example.com:8443"))
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("admin URL error missing or leaks secret: %v", err)
	}
	_, err = New(Config{DSN: "postgresql://user:" + secret + "@db.example.com:26257/app?unknown=1"})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("config DSN error missing or leaks secret: %v", err)
	}
	_, err = New(Config{DSN: fixedTestDSN, AdminBaseURL: "https://user:" + secret + "@ops.example.com:8443"})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("config admin URL error missing or leaks secret: %v", err)
	}

	var nilPolicy *Policy
	if _, err := nilPolicy.Resolve(nil); err == nil {
		t.Fatal("nil Policy.Resolve returned nil error")
	}
}

func TestResolvedAliasesCtxutil(t *testing.T) {
	want := &ctxutil.Resolved{DSN: "dsn", AdminURL: "https://admin.example.com", AdminUser: "u", AdminPassword: "p", AdminCA: x509.NewCertPool(), Request: true}
	var got *Resolved = want
	if got.DSN != want.DSN || got.AdminURL != want.AdminURL || got.Request != want.Request {
		t.Fatalf("Resolved alias fields mismatch: %+v", got)
	}
	_ = errors.Is(ErrForbidden, ErrForbidden)
}
