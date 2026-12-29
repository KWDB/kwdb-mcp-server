package target

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
)

// Resolved must stay an alias of ctxutil.Resolved so executors and target
// resolution share one concrete type without an import cycle.
var _ *ctxutil.Resolved = (*Resolved)(nil)

const fixedTestDSN = "postgresql://sqluser:sqlpass@db.example.com:26257/app"

func writeTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// generateTestCerts returns a self-signed CA certificate plus a client
// certificate/key pair signed by that CA, all PEM encoded.
func generateTestCerts(t *testing.T) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "target-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "target-test-client"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func mustNewPolicy(t *testing.T, cfg Config) *Policy {
	t.Helper()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New(%+v) returned error: %v", cfg, err)
	}
	return p
}

func wantForbidden(t *testing.T, err error, forbidden bool) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if got := errors.Is(err, ErrForbidden); got != forbidden {
		t.Fatalf("errors.Is(err, ErrForbidden) = %v, want %v (err: %v)", got, forbidden, err)
	}
}

func header(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h[kv[i]] = append(h[kv[i]], kv[i+1])
	}
	return h
}

func parseDSNQuery(t *testing.T, dsn string) url.Values {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("normalized DSN is not parseable: %v", err)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		t.Fatalf("normalized DSN query is not parseable: %v", err)
	}
	return q
}

func TestAdminCredentialsFileStrictJSON(t *testing.T) {
	dir := t.TempDir()
	valid := writeTestFile(t, dir, "valid.json", []byte(`{"username":"ops","password":"s3cret-value"}`))
	p := mustNewPolicy(t, Config{
		Mode:                 ModeFixed,
		DSN:                  fixedTestDSN,
		AdminBaseURL:         "https://ops.example.com:8443",
		AdminCredentialsFile: valid,
	})
	res, err := p.Resolve(nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.AdminUser != "ops" || res.AdminPassword != "s3cret-value" {
		t.Fatalf("admin credentials = %q/%q, want file values", res.AdminUser, res.AdminPassword)
	}

	unicode := writeTestFile(t, dir, "unicode.json", []byte(`{"username":"运维","password":"p@ss\"word\\"}`))
	p = mustNewPolicy(t, Config{
		Mode:                 ModeFixed,
		DSN:                  fixedTestDSN,
		AdminBaseURL:         "https://ops.example.com:8443",
		AdminCredentialsFile: unicode,
	})
	res, err = p.Resolve(nil)
	if err != nil {
		t.Fatalf("Resolve unicode: %v", err)
	}
	if res.AdminUser != "运维" || res.AdminPassword != `p@ss"word\` {
		t.Fatalf("unicode admin credentials = %q/%q", res.AdminUser, res.AdminPassword)
	}

	invalid := []struct {
		name string
		body []byte
	}{
		{"unknown field", []byte(`{"username":"ops","password":"TOPSECRET123","extra":true}`)},
		{"duplicate key", []byte(`{"username":"ops","username":"ops2","password":"TOPSECRET123"}`)},
		{"missing password", []byte(`{"username":"ops"}`)},
		{"missing username", []byte(`{"password":"TOPSECRET123"}`)},
		{"empty username", []byte(`{"username":"","password":"TOPSECRET123"}`)},
		{"whitespace password", []byte(`{"username":"ops","password":"   "}`)},
		{"non-string username", []byte(`{"username":123,"password":"TOPSECRET123"}`)},
		{"non-string password", []byte(`{"username":"ops","password":["TOPSECRET123"]}`)},
		{"null password", []byte(`{"username":"ops","password":null}`)},
		{"trailing content", []byte(`{"username":"ops","password":"TOPSECRET123"} trailing`)},
		{"second value", []byte(`{"username":"ops","password":"TOPSECRET123"}{}`)},
		{"top-level array", []byte(`["username","TOPSECRET123"]`)},
		{"top-level null", []byte(`null`)},
		{"malformed", []byte(`{"username":"ops","password":"TOPSECRET123"`)},
		{"invalid utf8", append([]byte(`{"username":"ops","password":"`), 0xff, 0xfe, '"', '}')},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestFile(t, dir, "invalid-"+strings.ReplaceAll(tc.name, " ", "-")+".json", tc.body)
			_, err := New(Config{
				Mode:                 ModeFixed,
				DSN:                  fixedTestDSN,
				AdminBaseURL:         "https://ops.example.com:8443",
				AdminCredentialsFile: path,
			})
			if err == nil {
				t.Fatalf("expected admin credentials error for %s", tc.name)
			}
			for _, secret := range []string{"TOPSECRET123", "ops2", "运维"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("credentials error leaks value %q: %v", secret, err)
				}
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := New(Config{
			Mode:                 ModeFixed,
			DSN:                  fixedTestDSN,
			AdminBaseURL:         "https://ops.example.com:8443",
			AdminCredentialsFile: filepath.Join(dir, "does-not-exist.json"),
		})
		if err == nil {
			t.Fatal("expected error for missing credentials file")
		}
	})
}

func TestPolicyFileStrictJSON(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := generateTestCerts(t)
	caPath := writeTestFile(t, dir, "ca.pem", caPEM)

	valid := fmt.Sprintf(`[
 {"sql":"DB-A.example.com:26257","adminOrigins":["https://OPS-A.example.com:8443/","https://ops-a.example.com:8443"],"adminCAFile":%q,"sqlCAFile":%q},
 {"sql":"db-b.example.com:26257","adminOrigins":["http://db-b.example.com:8080"],"allowInsecureSQL":true,"allowPlainAdmin":true},
 {"sql":"db-c.example.com:26257","adminOrigins":[]}
]`, caPath, caPath)
	policyPath := writeTestFile(t, dir, "targets.json", []byte(valid))
	p := mustNewPolicy(t, Config{
		Mode:          ModeRequest,
		Authorization: AuthorizationDelegated,
		PolicyFile:    policyPath,
	})
	if p.rules == nil {
		t.Fatal("policy rules not loaded")
	}

	dsnA := header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app")
	res, err := p.Resolve(dsnA)
	if err != nil {
		t.Fatalf("Resolve db-a: %v", err)
	}
	if q := parseDSNQuery(t, res.DSN); q.Get("sslmode") != "verify-full" || q.Get("sslrootcert") != caPath {
		t.Fatalf("db-a query = %v, want verify-full with sqlCAFile injected", q)
	}
	if res.AdminURL != "" {
		t.Fatalf("db-a derived admin = %q, want empty because only ops-a:8443 is approved", res.AdminURL)
	}

	res, err = p.Resolve(header(
		HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app",
		HeaderAdminBaseURL, "https://OPS-A.example.com:8443/",
	))
	if err != nil {
		t.Fatalf("Resolve db-a with approved admin: %v", err)
	}
	if res.AdminURL != "https://ops-a.example.com:8443" {
		t.Fatalf("db-a admin URL = %q", res.AdminURL)
	}
	if res.AdminCA == nil || res.AdminCA != p.rules["db-a.example.com:26257"].AdminCA {
		t.Fatal("db-a admin CA did not come from the rule's adminCAFile")
	}
	if res.AdminUser != "user" || res.AdminPassword != "pw" {
		t.Fatalf("db-a admin credentials = %q/%q", res.AdminUser, res.AdminPassword)
	}

	t.Run("unlisted admin origin for rule", func(t *testing.T) {
		_, err := p.Resolve(header(
			HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app",
			HeaderAdminBaseURL, "https://db-a.example.com:8080",
		))
		wantForbidden(t, err, true)
	})

	t.Run("allowInsecureSQL gating", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app?sslmode=disable"))
		wantForbidden(t, err, true)

		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app?sslmode=require"))
		wantForbidden(t, err, false)
		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app?sslmode=verify-ca"))
		wantForbidden(t, err, false)

		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-b.example.com:26257/app?sslmode=disable"))
		if err != nil {
			t.Fatalf("Resolve db-b disable: %v", err)
		}
		if q := parseDSNQuery(t, res.DSN); q.Get("sslmode") != "disable" {
			t.Fatalf("db-b sslmode = %q, want disable", q.Get("sslmode"))
		}
		if res.AdminURL != "" {
			t.Fatalf("db-b derived admin = %q, want empty (only plain HTTP origin approved)", res.AdminURL)
		}

		res, err = p.Resolve(header(
			HeaderDatabaseURI, "postgresql://user:pw@db-b.example.com:26257/app",
			HeaderAdminBaseURL, "http://db-b.example.com:8080",
		))
		if err != nil {
			t.Fatalf("Resolve db-b plain admin: %v", err)
		}
		if res.AdminURL != "http://db-b.example.com:8080" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
			t.Fatalf("plain admin result = %+v, want URL with no credentials and no CA", res)
		}
	})

	t.Run("policy file disables automatic pairing", func(t *testing.T) {
		_, err := p.Resolve(header(
			HeaderDatabaseURI, "postgresql://user:pw@db-c.example.com:26257/app",
			HeaderAdminBaseURL, "https://db-c.example.com:8080",
		))
		wantForbidden(t, err, true)
		res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-c.example.com:26257/app"))
		if err != nil {
			t.Fatalf("Resolve db-c: %v", err)
		}
		if res.AdminURL != "" || res.AdminUser != "" || res.AdminPassword != "" || res.AdminCA != nil {
			t.Fatalf("db-c admin fields = %+v, want all empty", res)
		}
	})

	t.Run("unlisted SQL target", func(t *testing.T) {
		_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-unknown.example.com:26257/app"))
		wantForbidden(t, err, true)
		_, err = p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26258/app"))
		wantForbidden(t, err, true)
	})

	invalid := []struct {
		name string
		body string
	}{
		{"top-level object", `{"sql":"db.example.com:26257","adminOrigins":[]}`},
		{"top-level null", `null`},
		{"missing adminOrigins", `[{"sql":"db.example.com:26257"}]`},
		{"null adminOrigins", `[{"sql":"db.example.com:26257","adminOrigins":null}]`},
		{"unknown field", `[{"sql":"db.example.com:26257","adminOrigins":[],"password":"TOPSECRET123"}]`},
		{"unknown field token", `[{"sql":"db.example.com:26257","adminOrigins":[],"token":"TOPSECRET123"}]`},
		{"duplicate JSON key", `[{"sql":"db.example.com:26257","sql":"db2.example.com:26257","adminOrigins":[]}]`},
		{"missing port", `[{"sql":"db.example.com","adminOrigins":[]}]`},
		{"wildcard", `[{"sql":"*.example.com:26257","adminOrigins":[]}]`},
		{"wildcard port", `[{"sql":"db.example.com:*","adminOrigins":[]}]`},
		{"scheme in sql", `[{"sql":"postgresql://db.example.com:26257","adminOrigins":[]}]`},
		{"empty sql", `[{"sql":"","adminOrigins":[]}]`},
		{"duplicate sql canonical", `[{"sql":"db.example.com:26257","adminOrigins":[]},{"sql":"DB.example.com.:26257","adminOrigins":[]}]`},
		{"plain admin without approval", `[{"sql":"db.example.com:26257","adminOrigins":["http://ops.example.com:8080"]}]`},
		{"admin userinfo", `[{"sql":"db.example.com:26257","adminOrigins":["https://user:TOPSECRET123@ops.example.com:8443"]}]`},
		{"admin path", `[{"sql":"db.example.com:26257","adminOrigins":["https://ops.example.com:8443/restapi"]}]`},
		{"admin query", `[{"sql":"db.example.com:26257","adminOrigins":["https://ops.example.com:8443?token=TOPSECRET123"]}]`},
		{"admin relative", `[{"sql":"db.example.com:26257","adminOrigins":["ops.example.com:8443"]}]`},
		{"admin non-http scheme", `[{"sql":"db.example.com:26257","adminOrigins":["ftp://ops.example.com:8443"]}]`},
		{"wrong bool type", `[{"sql":"db.example.com:26257","adminOrigins":[],"allowInsecureSQL":"true"}]`},
		{"wrong path type", `[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCAFile":5}]`},
		{"empty path", `[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCAFile":""}]`},
		{"missing CA file", `[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCAFile":"/nonexistent/kwdb-ca.pem"}]`},
		{"trailing content", `[] []`},
		{"malformed", `[{"sql":"db.example.com:26257","adminOrigins":[]}`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestFile(t, dir, "bad-"+strings.ReplaceAll(tc.name, " ", "-")+".json", []byte(tc.body))
			_, err := New(Config{
				Mode:          ModeRequest,
				Authorization: AuthorizationDelegated,
				PolicyFile:    path,
			})
			if err == nil {
				t.Fatalf("expected policy error for %s", tc.name)
			}
			for _, secret := range []string{"TOPSECRET123", "TOPSECRET123"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("policy error leaks secret value: %v", err)
				}
			}
		})
	}

	t.Run("invalid utf8", func(t *testing.T) {
		path := writeTestFile(t, dir, "bad-utf8.json", append([]byte(`[{"sql":"db.example.com:26257","adminOrigins":[],"sqlUser":"`), 0xff, '"', '}'))
		_, err := New(Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: path})
		if err == nil {
			t.Fatal("expected error for invalid UTF-8 policy file")
		}
	})
}

func TestPolicyMTLS(t *testing.T) {
	dir := t.TempDir()
	caPEM, certPEM, keyPEM := generateTestCerts(t)
	caPath := writeTestFile(t, dir, "ca.pem", caPEM)
	certPath := writeTestFile(t, dir, "client.crt", certPEM)
	keyPath := writeTestFile(t, dir, "client.key", keyPEM)

	body := fmt.Sprintf(`[{"sql":"db.example.com:26257","adminOrigins":["https://db.example.com:8080"],"sqlCAFile":%q,"sqlCertFile":%q,"sqlKeyFile":%q,"sqlUser":"mtlsuser"}]`, caPath, certPath, keyPath)
	policyPath := writeTestFile(t, dir, "mtls.json", []byte(body))
	p := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: policyPath})

	res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://mtlsuser:sqlpass@db.example.com:26257/app"))
	if err != nil {
		t.Fatalf("Resolve mTLS: %v", err)
	}
	q := parseDSNQuery(t, res.DSN)
	if q.Get("sslmode") != "verify-full" || q.Get("sslcert") != certPath || q.Get("sslkey") != keyPath || q.Get("sslrootcert") != caPath {
		t.Fatalf("mTLS DSN query = %v, want verify-full with policy cert/key/root", q)
	}
	if res.AdminURL != "https://db.example.com:8080" || res.AdminUser != "mtlsuser" || res.AdminPassword != "sqlpass" {
		t.Fatalf("mTLS derived admin = %q user=%q", res.AdminURL, res.AdminUser)
	}

	if _, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://other:sqlpass@db.example.com:26257/app")); err == nil {
		t.Fatal("expected bound user mismatch to fail")
	} else {
		wantForbidden(t, err, true)
	}
	if _, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://MTLSUSER:sqlpass@db.example.com:26257/app")); err == nil {
		t.Fatal("expected case-different bound user to fail")
	} else {
		wantForbidden(t, err, true)
	}
	if _, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://mtlsuser:sqlpass@db.example.com:26257/app?sslmode=disable")); err == nil {
		t.Fatal("expected disable to fail for mTLS target")
	} else {
		wantForbidden(t, err, true)
	}

	badPolicies := []struct {
		name string
		body string
	}{
		{"two rules with mTLS", fmt.Sprintf(`[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCertFile":%q,"sqlKeyFile":%q,"sqlUser":"mtlsuser"},{"sql":"db2.example.com:26257","adminOrigins":[]}]`, certPath, keyPath)},
		{"missing key", fmt.Sprintf(`[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCertFile":%q,"sqlUser":"mtlsuser"}]`, certPath)},
		{"missing user", fmt.Sprintf(`[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCertFile":%q,"sqlKeyFile":%q}]`, certPath, keyPath)},
		{"insecure mTLS", fmt.Sprintf(`[{"sql":"db.example.com:26257","adminOrigins":[],"allowInsecureSQL":true,"sqlCertFile":%q,"sqlKeyFile":%q,"sqlUser":"mtlsuser"}]`, certPath, keyPath)},
		{"invalid cert pair", fmt.Sprintf(`[{"sql":"db.example.com:26257","adminOrigins":[],"sqlCertFile":%q,"sqlKeyFile":%q,"sqlUser":"mtlsuser"}]`, certPath, writeTestFile(t, dir, "garbage.key", []byte("not a key")))},
	}
	for _, tc := range badPolicies {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestFile(t, dir, "bad-mtls-"+strings.ReplaceAll(tc.name, " ", "-")+".json", []byte(tc.body))
			_, err := New(Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: path})
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestPolicyAllowlistIntersection(t *testing.T) {
	dir := t.TempDir()
	body := `[{"sql":"db-a.example.com:26257","adminOrigins":["https://ops-a.example.com:8443"]}]`
	policyPath := writeTestFile(t, dir, "targets.json", []byte(body))

	t.Run("rule SQL outside allowlist", func(t *testing.T) {
		_, err := New(Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "other.example.com:26257,ops-a.example.com:8443",
			PolicyFile:     policyPath,
		})
		if err == nil {
			t.Fatal("expected configuration error when policy SQL is outside allowed-db-hosts")
		}
	})

	t.Run("rule admin origin outside allowlist", func(t *testing.T) {
		_, err := New(Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db-a.example.com:26257",
			PolicyFile:     policyPath,
		})
		if err == nil {
			t.Fatal("expected configuration error when policy admin origin is outside allowed-db-hosts")
		}
	})

	t.Run("intersection satisfied", func(t *testing.T) {
		p := mustNewPolicy(t, Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationAllowlist,
			AllowedDBHosts: "db-a.example.com:26257,ops-a.example.com:8443",
			PolicyFile:     policyPath,
		})
		res, err := p.Resolve(header(
			HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app",
			HeaderAdminBaseURL, "https://ops-a.example.com:8443",
		))
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.AdminURL != "https://ops-a.example.com:8443" {
			t.Fatalf("admin URL = %q", res.AdminURL)
		}
	})

	t.Run("delegated with allowlist also intersects", func(t *testing.T) {
		_, err := New(Config{
			Mode:           ModeRequest,
			Authorization:  AuthorizationDelegated,
			AllowedDBHosts: "db-a.example.com:26257",
			PolicyFile:     policyPath,
		})
		if err == nil {
			t.Fatal("expected error when delegated allowlist does not cover policy admin origin")
		}
	})

	t.Run("empty policy array denies every SQL target", func(t *testing.T) {
		emptyPath := writeTestFile(t, dir, "empty.json", []byte(`[]`))
		p := mustNewPolicy(t, Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: emptyPath})
		_, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app"))
		wantForbidden(t, err, true)
	})
}

func TestAdminCAAndSQLCA(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := generateTestCerts(t)
	instanceCAPath := writeTestFile(t, dir, "instance-ca.pem", caPEM)
	ruleCAPath := writeTestFile(t, dir, "rule-ca.pem", caPEM)
	badPath := writeTestFile(t, dir, "bad-ca.pem", []byte("not pem"))

	p := mustNewPolicy(t, Config{
		Mode:          ModeRequest,
		Authorization: AuthorizationDelegated,
		AdminCAFile:   instanceCAPath,
	})
	res, err := p.Resolve(header(HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.AdminCA == nil || res.AdminCA != p.adminCA {
		t.Fatal("derived admin did not use the instance admin CA")
	}

	body := fmt.Sprintf(`[
 {"sql":"db-a.example.com:26257","adminOrigins":["https://ops-a.example.com:8443"],"adminCAFile":%q},
 {"sql":"db-b.example.com:26257","adminOrigins":["https://ops-b.example.com:8443"]}
]`, ruleCAPath)
	policyPath := writeTestFile(t, dir, "targets.json", []byte(body))
	p = mustNewPolicy(t, Config{
		Mode:          ModeRequest,
		Authorization: AuthorizationDelegated,
		PolicyFile:    policyPath,
		AdminCAFile:   instanceCAPath,
	})
	res, err = p.Resolve(header(
		HeaderDatabaseURI, "postgresql://user:pw@db-a.example.com:26257/app",
		HeaderAdminBaseURL, "https://ops-a.example.com:8443",
	))
	if err != nil {
		t.Fatalf("Resolve db-a: %v", err)
	}
	ruleA := p.rules["db-a.example.com:26257"]
	if res.AdminCA == nil || res.AdminCA != ruleA.AdminCA || res.AdminCA == p.adminCA {
		t.Fatal("rule adminCAFile did not take precedence over the instance CA")
	}
	res, err = p.Resolve(header(
		HeaderDatabaseURI, "postgresql://user:pw@db-b.example.com:26257/app",
		HeaderAdminBaseURL, "https://ops-b.example.com:8443",
	))
	if err != nil {
		t.Fatalf("Resolve db-b: %v", err)
	}
	if res.AdminCA == nil || res.AdminCA != p.adminCA {
		t.Fatal("rule without adminCAFile did not fall back to the instance CA")
	}

	_, err = New(Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, AdminCAFile: badPath})
	if err == nil {
		t.Fatal("expected invalid instance admin CA file to fail startup")
	}

	t.Run("plain admin gets no CA", func(t *testing.T) {
		plainBody := `[{"sql":"db.example.com:26257","adminOrigins":["http://db.example.com:8080"],"allowPlainAdmin":true}]`
		plainPath := writeTestFile(t, dir, "plain.json", []byte(plainBody))
		pp := mustNewPolicy(t, Config{
			Mode:          ModeRequest,
			Authorization: AuthorizationDelegated,
			PolicyFile:    plainPath,
			AdminCAFile:   instanceCAPath,
		})
		r, err := pp.Resolve(header(
			HeaderDatabaseURI, "postgresql://user:pw@db.example.com:26257/app",
			HeaderAdminBaseURL, "http://db.example.com:8080",
		))
		if err != nil {
			t.Fatalf("Resolve plain: %v", err)
		}
		if r.AdminCA != nil || r.AdminUser != "" || r.AdminPassword != "" {
			t.Fatalf("plain admin result = %+v, want nil CA and empty credentials", r)
		}
	})

	t.Run("cert pool parsing rejects non-certificates", func(t *testing.T) {
		keyPath := writeTestFile(t, dir, "key-only.pem", []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"))
		if _, err := loadCertPool(keyPath); err == nil {
			t.Fatal("expected non-certificate PEM to be rejected")
		}
		if _, err := loadCertPool(badPath); err == nil {
			t.Fatal("expected garbage CA file to be rejected")
		}
		emptyPath := writeTestFile(t, dir, "empty.pem", []byte("  \n"))
		if _, err := loadCertPool(emptyPath); err == nil {
			t.Fatal("expected empty CA file to be rejected")
		}
	})
}

func TestPolicyFileRecordsDoNotLeakCredentials(t *testing.T) {
	// Valid policy JSON has no credential fields; make sure an accidental
	// credential field is rejected and its value is not echoed.
	dir := t.TempDir()
	path := writeTestFile(t, dir, "bad.json", []byte(`[{"sql":"db.example.com:26257","adminOrigins":[],"dsn":"postgresql://u:TOPSECRET123@db/app"}]`))
	_, err := New(Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: path})
	if err == nil {
		t.Fatal("expected credential-like field to be rejected")
	}
	for _, secret := range []string{"TOPSECRET123", "TOPSECRET123"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("policy error leaks secret: %v", err)
		}
	}
}

func TestPolicyFileJSONParseErrors(t *testing.T) {
	dir := t.TempDir()
	// Duplicate nested object keys must also be rejected even though rules only
	// contain arrays/strings; use an unknown nested object to exercise it.
	path := writeTestFile(t, dir, "nested.json", []byte(`[{"sql":"db.example.com:26257","adminOrigins":[{"a":1,"a":2}]}]`))
	num, err := decodeStrictJSON([]byte(`{"a":1,"a":2}`))
	if err == nil || num != nil {
		t.Fatalf("decodeStrictJSON duplicate key = %v, %v; want error", num, err)
	}
	if _, err := New(Config{Mode: ModeRequest, Authorization: AuthorizationDelegated, PolicyFile: path}); err == nil {
		t.Fatal("expected nested duplicate/object adminOrigins to fail")
	}
}
