package db

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var allPGEnvVars = []string{
	"PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD",
	"PGSERVICE", "PGSERVICEFILE", "PGREALM", "PGOPTIONS", "PGAPPNAME",
	"PGSSLMODE", "PGSSLCERT", "PGSSLKEY", "PGSSLROOTCERT", "PGSSLSNI",
	"PGREQUIRESSL", "PGSSLCRL", "PGREQUIREPEER", "PGKRBSRVNAME", "PGGSSLIB",
	"PGCONNECT_TIMEOUT", "PGCLIENTENCODING", "PGDATESTYLE", "PGTZ", "PGGEQO",
	"PGSYSCONFDIR", "PGLOCALEDIR", "PGPASSFILE",
}

// clearPGEnv unsets every PostgreSQL environment variable for the duration of
// the test so the assertions do not depend on the developer's shell.
func clearPGEnv(t *testing.T) {
	t.Helper()
	for _, name := range allPGEnvVars {
		name := name
		old, ok := os.LookupEnv(name)
		if !ok {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
		t.Cleanup(func() { _ = os.Setenv(name, old) })
	}
}

// parseKeywordOptions decodes the single-quoted keyword/value conninfo that
// prepareTarget produces.
func parseKeywordOptions(t *testing.T, dsn string) map[string]string {
	t.Helper()
	options := make(map[string]string)
	i := 0
	for i < len(dsn) {
		for i < len(dsn) && dsn[i] == ' ' {
			i++
		}
		if i >= len(dsn) {
			break
		}
		start := i
		for i < len(dsn) && dsn[i] != '=' {
			i++
		}
		if i >= len(dsn) {
			t.Fatalf("malformed keyword DSN: missing '=' near %q", dsn[start:])
		}
		key := dsn[start:i]
		i++
		if i >= len(dsn) || dsn[i] != '\'' {
			t.Fatalf("malformed keyword DSN: key %q is not single-quoted", key)
		}
		i++
		var value strings.Builder
		closed := false
		for i < len(dsn) {
			c := dsn[i]
			if c == '\\' && i+1 < len(dsn) {
				value.WriteByte(dsn[i+1])
				i += 2
				continue
			}
			if c == '\'' {
				i++
				closed = true
				break
			}
			value.WriteByte(c)
			i++
		}
		if !closed {
			t.Fatalf("malformed keyword DSN: unterminated value for %q", key)
		}
		if _, duplicate := options[key]; duplicate {
			t.Fatalf("keyword DSN repeats option %q: %s", key, dsn)
		}
		options[key] = value.String()
	}
	return options
}

func TestPrepareTargetDynamicPinsSafeDefaults(t *testing.T) {
	clearPGEnv(t)

	raw := "postgresql://alice:s3cr%27et%5C@db.example.com:26257/appdb"
	prepared, err := prepareTarget(raw, true)
	if err != nil {
		t.Fatalf("prepareTarget returned error: %v", err)
	}
	opts := parseKeywordOptions(t, prepared.driverDSN)

	want := map[string]string{
		"user":             "alice",
		"password":         "s3cr'et\\",
		"host":             "db.example.com",
		"port":             "26257",
		"dbname":           "appdb",
		"sslmode":          "verify-full",
		"connect_timeout":  "10",
		"sslcert":          noClientCertPath,
		"sslkey":           noClientCertPath + ".key",
		"sslrootcert":      "",
		"sslsni":           "1",
		"client_encoding":  "UTF8",
		"datestyle":        "ISO, MDY",
		"application_name": "kwdb-mcp-server",
	}
	for key, value := range want {
		if got := opts[key]; got != value {
			t.Errorf("option %q = %q, want %q", key, got, value)
		}
	}
	if _, ok := opts["password"]; !ok {
		t.Error("empty/explicit password key is required to block .pgpass and PGPASSWORD")
	}
	if len(prepared.key) != 64 {
		t.Errorf("pool key length = %d, want 64 hex characters", len(prepared.key))
	}
	if strings.Contains(prepared.identity, "alice") && strings.Contains(prepared.key, "s3cr") {
		t.Error("pool key must not contain credentials")
	}
	if _, err := os.Stat(noClientCertPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("default client certificate sentinel must not exist, stat error = %v", err)
	}

	// A password-less DSN still emits an explicit empty password option.
	emptyPass, err := prepareTarget("postgresql://alice@db.example.com:26257/appdb", true)
	if err != nil {
		t.Fatalf("password-less prepareTarget returned error: %v", err)
	}
	emptyOpts := parseKeywordOptions(t, emptyPass.driverDSN)
	value, present := emptyOpts["password"]
	if !present || value != "" {
		t.Fatalf("password-less DSN option password = %q (present=%v), want explicit empty value", value, present)
	}
}

func TestPrepareTargetDynamicTLSModes(t *testing.T) {
	clearPGEnv(t)

	tests := []struct {
		name     string
		query    string
		wantMode string
		wantErr  bool
	}{
		{name: "omitted defaults to verify-full", query: "", wantMode: "verify-full"},
		{name: "explicit verify-full", query: "?sslmode=verify-full", wantMode: "verify-full"},
		{name: "policy-approved disable", query: "?sslmode=disable", wantMode: "disable"},
		{name: "require rejected", query: "?sslmode=require", wantErr: true},
		{name: "verify-ca rejected", query: "?sslmode=verify-ca", wantErr: true},
		{name: "allow rejected", query: "?sslmode=allow", wantErr: true},
		{name: "prefer rejected", query: "?sslmode=prefer", wantErr: true},
		{name: "unknown rejected", query: "?sslmode=bogus", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := "postgresql://alice:topsecret@db.example.com:26257/appdb" + tt.query
			prepared, err := prepareTarget(raw, true)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				if !errors.Is(err, ErrInvalidTarget) {
					t.Errorf("error = %v, want ErrInvalidTarget", err)
				}
				if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), raw) {
					t.Errorf("error leaked the DSN/credential: %q", err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			opts := parseKeywordOptions(t, prepared.driverDSN)
			if opts["sslmode"] != tt.wantMode {
				t.Errorf("sslmode = %q, want %q", opts["sslmode"], tt.wantMode)
			}
			if tt.wantMode == "disable" && opts["password"] != "" {
				t.Errorf("sslmode=disable must not send a SQL password, got %q", opts["password"])
			}
			if tt.wantMode == "verify-full" && opts["password"] != "topsecret" {
				t.Errorf("sslmode=verify-full password = %q, want the DSN password", opts["password"])
			}
		})
	}
}

func TestPrepareTargetDisableClearsPasswordButKeepsRedaction(t *testing.T) {
	clearPGEnv(t)

	raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=disable"
	prepared, err := prepareTarget(raw, true)
	if err != nil {
		t.Fatalf("prepareTarget returned error: %v", err)
	}
	opts := parseKeywordOptions(t, prepared.driverDSN)
	if value, present := opts["password"]; !present || value != "" {
		t.Fatalf("sslmode=disable driver password = %q (present=%v), want explicit empty value", value, present)
	}
	if strings.Contains(prepared.driverDSN, "topsecret") {
		t.Fatal("driver DSN for sslmode=disable still contains the SQL password")
	}
	if got := prepared.redactor.sanitize("failed for topsecret at " + raw); strings.Contains(got, "topsecret") || strings.Contains(got, raw) {
		t.Errorf("redactor lost the original password after disable stripping: %q", got)
	}
}

func TestPrepareTargetIgnoresAmbientPGEnv(t *testing.T) {
	clearPGEnv(t)

	ambient := map[string]string{
		"PGHOST":            "evil-host.example",
		"PGPORT":            "1",
		"PGDATABASE":        "evil_db",
		"PGUSER":            "evil_user",
		"PGPASSWORD":        "evil_pg_password",
		"PGSSLMODE":         "disable",
		"PGSSLCERT":         "/evil/client.crt",
		"PGSSLKEY":          "/evil/client.key",
		"PGSSLROOTCERT":     "/evil/ca.crt",
		"PGSSLSNI":          "0",
		"PGCONNECT_TIMEOUT": "5",
		"PGOPTIONS":         "-c evil.setting=1",
		"PGAPPNAME":         "evil-app",
		"PGTZ":              "Evil/Zone",
		"PGGEQO":            "off",
		"PGCLIENTENCODING":  "LATIN1",
		"PGDATESTYLE":       "SQL, DMY",
		"PGPASSFILE":        "/evil/pgpass",
	}
	for name, value := range ambient {
		t.Setenv(name, value)
	}

	raw := "postgresql://alice:correct-horse@db.example.com:26257/appdb"
	prepared, err := prepareTarget(raw, true)
	if err != nil {
		t.Fatalf("prepareTarget returned error: %v", err)
	}
	opts := parseKeywordOptions(t, prepared.driverDSN)

	if opts["host"] != "db.example.com" || opts["port"] != "26257" || opts["dbname"] != "appdb" || opts["user"] != "alice" {
		t.Errorf("target identity was influenced by ambient env: %+v", opts)
	}
	if opts["password"] != "correct-horse" {
		t.Errorf("password = %q, want explicit DSN password", opts["password"])
	}
	if opts["sslmode"] != "verify-full" {
		t.Errorf("sslmode = %q, want verify-full", opts["sslmode"])
	}
	if opts["sslcert"] != noClientCertPath || opts["sslkey"] != noClientCertPath+".key" {
		t.Errorf("default client certificate path was not pinned: sslcert=%q sslkey=%q", opts["sslcert"], opts["sslkey"])
	}
	if opts["sslrootcert"] != "" {
		t.Errorf("sslrootcert = %q, want explicit empty system-root selection", opts["sslrootcert"])
	}
	if opts["connect_timeout"] != "10" {
		t.Errorf("connect_timeout = %q, want 10", opts["connect_timeout"])
	}
	if opts["application_name"] != "kwdb-mcp-server" {
		t.Errorf("application_name = %q, want fixed application name", opts["application_name"])
	}
	if opts["client_encoding"] != "UTF8" || opts["datestyle"] != "ISO, MDY" {
		t.Errorf("session defaults were influenced by ambient env: encoding=%q datestyle=%q", opts["client_encoding"], opts["datestyle"])
	}
	if value, ok := opts["options"]; !ok || value != "" {
		t.Errorf("options = %q (present=%v), want explicit empty override", value, ok)
	}
	if opts["timezone"] != "UTC" {
		t.Errorf("timezone = %q, want UTC override", opts["timezone"])
	}
	if opts["geqo"] != "on" {
		t.Errorf("geqo = %q, want on override", opts["geqo"])
	}
	for _, forbidden := range []string{"evil", "LATIN1", "SQL, DMY", "Evil/Zone"} {
		if strings.Contains(prepared.driverDSN, forbidden) {
			t.Errorf("ambient value %q leaked into driver DSN", forbidden)
		}
	}
}

func TestPrepareTargetRejectsUnsupportedPGEnv(t *testing.T) {
	clearPGEnv(t)

	// These variables make lib/pq's parseEnviron panic instead of ignoring
	// them; the DB layer must fail closed before the driver is called.
	for _, name := range unsupportedPGEnv {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "set-by-test")
			raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=verify-full"
			_, err := prepareTarget(raw, true)
			if err == nil {
				t.Fatalf("expected error when %s is set", name)
			}
			if !errors.Is(err, ErrUnsupportedEnvironment) {
				t.Errorf("error = %v, want ErrUnsupportedEnvironment", err)
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error should name the offending variable: %v", err)
			}
			if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), raw) {
				t.Errorf("error leaked the DSN/credential: %q", err.Error())
			}
		})
	}
}

func TestPrepareTargetApprovedCertAndTimeoutParams(t *testing.T) {
	clearPGEnv(t)

	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.crt")
	keyPath := filepath.Join(dir, "client.key")
	rootPath := filepath.Join(dir, "ca.crt")
	for _, path := range []string{certPath, keyPath, rootPath} {
		if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
			t.Fatalf("write temp cert file: %v", err)
		}
	}
	query := "sslmode=verify-full&sslcert=" + url.QueryEscape(certPath) +
		"&sslkey=" + url.QueryEscape(keyPath) +
		"&sslrootcert=" + url.QueryEscape(rootPath) + "&connect_timeout=30"
	raw := fmt.Sprintf("postgresql://alice:%s@db.example.com:26257/appdb?%s", url.QueryEscape("topsecret"), query)
	prepared, err := prepareTarget(raw, true)
	if err != nil {
		t.Fatalf("prepareTarget returned error: %v", err)
	}
	opts := parseKeywordOptions(t, prepared.driverDSN)
	if opts["sslcert"] != certPath {
		t.Errorf("sslcert = %q", opts["sslcert"])
	}
	if opts["sslkey"] != keyPath {
		t.Errorf("sslkey = %q", opts["sslkey"])
	}
	if opts["sslrootcert"] != rootPath {
		t.Errorf("sslrootcert = %q", opts["sslrootcert"])
	}
	if opts["connect_timeout"] != "30" {
		t.Errorf("connect_timeout = %q, want 30", opts["connect_timeout"])
	}
	if opts["sslcert"] == noClientCertPath || opts["sslkey"] == noClientCertPath+".key" {
		t.Error("approved client certificate paths were replaced by the no-cert sentinel")
	}

	// One half of a client certificate pair must be rejected; otherwise
	// lib/pq would pair it with its home-directory default.
	halfCert := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=verify-full&sslcert=%2Fetc%2Fclient.crt"
	if _, err := prepareTarget(halfCert, true); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("sslcert without sslkey error = %v, want ErrInvalidTarget", err)
	}
	halfKey := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=verify-full&sslkey=%2Fetc%2Fclient.key"
	if _, err := prepareTarget(halfKey, true); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("sslkey without sslcert error = %v, want ErrInvalidTarget", err)
	}

	// P0 dynamic mTLS requires verify-full.
	insecureCert := raw[:strings.Index(raw, "?")] + "?sslmode=disable&sslcert=" + url.QueryEscape(certPath) + "&sslkey=" + url.QueryEscape(keyPath)
	if _, err := prepareTarget(insecureCert, true); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("mTLS with sslmode=disable error = %v, want ErrInvalidTarget", err)
	}

	// A missing approved client certificate must fail closed instead of
	// letting lib/pq silently proceed without a client certificate.
	missingCert := filepath.Join(dir, "missing.crt")
	missingKey := filepath.Join(dir, "missing.key")
	missing := fmt.Sprintf("postgresql://alice:%s@db.example.com:26257/appdb?sslmode=verify-full&sslcert=%s&sslkey=%s",
		url.QueryEscape("topsecret"), url.QueryEscape(missingCert), url.QueryEscape(missingKey))
	_, err = prepareTarget(missing, true)
	if !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("missing approved certificate error = %v, want ErrInvalidTarget", err)
	}
	if err != nil && (strings.Contains(err.Error(), missingCert) || strings.Contains(err.Error(), "topsecret")) {
		t.Errorf("missing certificate error leaked path/credential: %v", err)
	}
}

func TestPrepareTargetConnectTimeoutBounds(t *testing.T) {
	clearPGEnv(t)

	for _, value := range []string{"1", "10", "30"} {
		raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?connect_timeout=" + value
		prepared, err := prepareTarget(raw, true)
		if err != nil {
			t.Fatalf("connect_timeout=%s returned error: %v", value, err)
		}
		opts := parseKeywordOptions(t, prepared.driverDSN)
		if opts["connect_timeout"] != value {
			t.Errorf("connect_timeout = %q, want %q", opts["connect_timeout"], value)
		}
	}
	for _, value := range []string{"0", "-1", "31", "999", "abc", "1.5", ""} {
		raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?connect_timeout=" + value
		_, err := prepareTarget(raw, true)
		if err == nil {
			t.Errorf("connect_timeout=%q should be rejected", value)
			continue
		}
		if !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("connect_timeout=%q error = %v, want ErrInvalidTarget", value, err)
		}
		if strings.Contains(err.Error(), "topsecret") {
			t.Errorf("error leaked credential: %v", err)
		}
	}
}

func TestPrepareTargetFixedPolicy(t *testing.T) {
	clearPGEnv(t)

	prepared, err := prepareTarget("postgresql://alice:topsecret@db.example.com:26257/appdb", false)
	if err != nil {
		t.Fatalf("fixed prepareTarget returned error: %v", err)
	}
	opts := parseKeywordOptions(t, prepared.driverDSN)
	if opts["sslmode"] != "require" {
		t.Errorf("fixed omitted sslmode = %q, want explicit require default", opts["sslmode"])
	}

	for _, mode := range []string{"disable", "require", "verify-ca", "verify-full"} {
		raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=" + mode
		prepared, err := prepareTarget(raw, false)
		if err != nil {
			t.Fatalf("fixed sslmode=%s returned error: %v", mode, err)
		}
		if got := parseKeywordOptions(t, prepared.driverDSN)["sslmode"]; got != mode {
			t.Errorf("fixed sslmode = %q, want %q", got, mode)
		}
	}
	for _, mode := range []string{"allow", "prefer", "bogus"} {
		raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=" + mode
		if _, err := prepareTarget(raw, false); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("fixed sslmode=%s error = %v, want ErrInvalidTarget", mode, err)
		}
	}

	// Fixed operator DSNs may carry a conservative set of extra options.
	extra := "postgresql://alice:topsecret@db.example.com:26257/appdb?application_name=ops&search_path=public"
	prepared, err = prepareTarget(extra, false)
	if err != nil {
		t.Fatalf("fixed extra params returned error: %v", err)
	}
	opts = parseKeywordOptions(t, prepared.driverDSN)
	if opts["application_name"] != "ops" || opts["search_path"] != "public" {
		t.Errorf("fixed extra params not preserved: application_name=%q search_path=%q", opts["application_name"], opts["search_path"])
	}

	// Dynamic DSNs do not accept those extra params.
	if _, err := prepareTarget(extra, true); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("dynamic extra params error = %v, want ErrInvalidTarget", err)
	}
}

func TestPrepareTargetConfigurableFixedOptionsPreserveSemantics(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("PGOPTIONS", "-c work_mem=1GB")
	t.Setenv("PGTZ", "Pacific/Kiritimati")

	raw := "postgresql://alice:topsecret@db.example.com:26257/appdb?sslmode=disable&application_name=ops"
	prepared, err := prepareTarget(raw, false)
	if err != nil {
		t.Fatalf("prepareTarget returned error: %v", err)
	}
	opts := parseKeywordOptions(t, prepared.driverDSN)
	if opts["application_name"] != "ops" {
		t.Errorf("explicit application_name was overwritten: %q", opts["application_name"])
	}
	if value, ok := opts["options"]; !ok || value != "" {
		t.Errorf("options = %q (present=%v), want explicit empty override", value, ok)
	}
	if opts["timezone"] != "UTC" {
		t.Errorf("timezone = %q, want UTC override", opts["timezone"])
	}
}

func TestPrepareTargetRejectsMalformedWithoutLeakingSecrets(t *testing.T) {
	clearPGEnv(t)

	const secret = "supersecrettoken"
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"wrong scheme", "mysql://alice:" + secret + "@db.example.com:26257/appdb"},
		{"missing user", "postgresql://db.example.com:26257/appdb"},
		{"missing host", "postgresql://alice:" + secret + "@/appdb"},
		{"empty database", "postgresql://alice:" + secret + "@db.example.com:26257/"},
		{"invalid port", "postgresql://alice:" + secret + "@db.example.com:70000/appdb"},
		{"non-numeric port", "postgresql://alice:" + secret + "@db.example.com:abc/appdb"},
		{"unencoded at", "postgresql://alice:" + secret + "@x@db.example.com:26257/appdb"},
		{"fragment", "postgresql://alice:" + secret + "@db.example.com:26257/appdb#frag"},
		{"unknown param", "postgresql://alice:" + secret + "@db.example.com:26257/appdb?foo=bar"},
		{"duplicate sslmode", "postgresql://alice:" + secret + "@db.example.com:26257/appdb?sslmode=verify-full&sslmode=disable"},
		{"target override host", "postgresql://alice:" + secret + "@db.example.com:26257/appdb?host=evil.example"},
		{"target override user", "postgresql://alice:" + secret + "@db.example.com:26257/appdb?user=evil"},
		{"sslinline", "postgresql://alice:" + secret + "@db.example.com:26257/appdb?sslinline=true"},
		{"malformed percent", "postgresql://alice:" + secret + "@%zz/appdb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareTarget(tc.raw, true)
			if err == nil {
				t.Fatalf("expected an error for %q", tc.name)
			}
			if !errors.Is(err, ErrInvalidTarget) && !errors.Is(err, ErrMissingTargetDSN) {
				t.Errorf("error = %v, want ErrInvalidTarget/ErrMissingTargetDSN", err)
			}
			if strings.Contains(err.Error(), secret) || (tc.raw != "" && strings.Contains(err.Error(), tc.raw)) {
				t.Errorf("error leaked the DSN/credential: %q", err.Error())
			}
		})
	}
}

func TestPrepareTargetPoolKeyAndIdentity(t *testing.T) {
	clearPGEnv(t)

	a, err := prepareTarget("postgresql://alice:one@db.example.com:26257/appdb?sslmode=verify-full", true)
	if err != nil {
		t.Fatalf("prepare a: %v", err)
	}
	b, err := prepareTarget("postgresql://alice:two@db.example.com:26257/appdb?sslmode=verify-full", true)
	if err != nil {
		t.Fatalf("prepare b: %v", err)
	}
	if a.key == b.key {
		t.Error("different credentials must produce different pool keys")
	}
	if a.identity != b.identity {
		t.Errorf("same target identity expected, got %q vs %q", a.identity, b.identity)
	}
	if strings.Contains(a.identity, "one") || strings.Contains(a.identity, "two") {
		t.Errorf("target identity must not contain credentials: %q", a.identity)
	}
	for _, key := range []string{a.key, b.key} {
		if strings.Contains(key, "alice") || strings.Contains(key, "db.example.com") || strings.Contains(key, "one") {
			t.Errorf("pool key is not opaque: %q", key)
		}
	}
}
