package netguard

import (
	"strings"
	"testing"
)

func TestParseAllowedHostsValid(t *testing.T) {
	allowlist, err := ParseAllowedHosts(" DB.Example.com , db2.example.com:26257 , 10.0.0.5:5432 , [::1] , [2001:DB8::1]:26257 , 2001:db8::2 ")
	if err != nil {
		t.Fatalf("ParseAllowedHosts: %v", err)
	}
	if allowlist.Len() != 6 {
		t.Fatalf("Len() = %d, want 6", allowlist.Len())
	}
	cases := []struct {
		host string
		port string
		want bool
	}{
		// bare host entry matches every port, case-insensitively
		{"db.example.com", "26257", true},
		{"DB.EXAMPLE.COM", "8080", true},
		{"db.example.com.", "8080", true},
		// host:port entry matches only that exact port
		{"db2.example.com", "26257", true},
		{"db2.example.com", "26258", false},
		{"db2.example.com", "080", false},
		{"10.0.0.5", "5432", true},
		{"10.0.0.5", "26257", false},
		// bracketed IPv6 host-only entry matches every port
		{"::1", "26257", true},
		{"::1", "8080", true},
		// bracketed IPv6 host:port entry
		{"2001:db8::1", "26257", true},
		{"2001:db8::1", "8080", false},
		// bare IPv6 host-only entry
		{"2001:db8::2", "1234", true},
		{"2001:db8::2", "26257", true},
		// unknown hosts and host-only target against host:port entry
		{"evil.example.com", "26257", false},
		{"db2.example.com", "", false},
		{"", "26257", false},
	}
	for _, tc := range cases {
		if got := allowlist.Allows(tc.host, tc.port); got != tc.want {
			t.Errorf("Allows(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
}

func TestParseAllowedHostsDeduplicates(t *testing.T) {
	allowlist, err := ParseAllowedHosts("DB.Example.com,db.example.com,db.example.com.:26257,db.example.com:026257")
	if err != nil {
		t.Fatalf("ParseAllowedHosts: %v", err)
	}
	if allowlist.Len() != 2 {
		t.Fatalf("Len() = %d, want 2 (host-only + host:port)", allowlist.Len())
	}
}

func TestParseAllowedHostsEmptyMeansAllowAll(t *testing.T) {
	for _, raw := range []string{"", "   ", "\t\n"} {
		allowlist, err := ParseAllowedHosts(raw)
		if err != nil {
			t.Fatalf("ParseAllowedHosts(%q): %v", raw, err)
		}
		if allowlist != nil {
			t.Fatalf("ParseAllowedHosts(%q) = %#v, want nil", raw, allowlist)
		}
		if allowlist.Len() != 0 {
			t.Fatalf("nil allowlist Len() = %d, want 0", allowlist.Len())
		}
		if !allowlist.Allows("anything.example.com", "1234") {
			t.Fatal("empty allowlist should allow all hosts")
		}
	}
	// A typed nil must behave identically.
	var nilAllowlist *Allowlist
	if !nilAllowlist.Allows("anything.example.com", "1234") {
		t.Fatal("typed nil allowlist should allow all hosts")
	}
	if err := nilAllowlist.ValidateDatabaseURI("not-even-a-dsn"); err != nil {
		t.Fatalf("typed nil allowlist should not validate DSNs, got %v", err)
	}
	if err := nilAllowlist.ValidateAdminBaseURL("not-even-a-url"); err != nil {
		t.Fatalf("typed nil allowlist should not validate admin URLs, got %v", err)
	}
}

func TestParseAllowedHostsInvalid(t *testing.T) {
	cases := []string{
		"db.example.com,,db2.example.com", // empty item
		"db.example.com,",
		",db.example.com",
		"http://db.example.com", // scheme is not part of an allowlist entry
		"db.example.com/path",
		"user@db.example.com",
		"db.example.com:abc",
		"db.example.com:0",
		"db.example.com:65536",
		"db.example.com:-1",
		"db.example.com:",
		":26257",
		"[::1",
		"::1]",
		"[::1]:",
		"[::1]:abc",
		"[not-an-ip]:26257",
		"[::1]extra",
		"db example.com",
		"*",
		"db..example.com",
		"a:1:2",
		"::ffff:1.2.3.4:26257", // parseable as IPv6, ambiguous only as host-only; not an invalid case below
	}
	// The last entry above is actually a valid bare IPv6 literal, so exclude it.
	cases = cases[:len(cases)-1]
	for _, raw := range cases {
		if _, err := ParseAllowedHosts(raw); err == nil {
			t.Errorf("ParseAllowedHosts(%q) = nil error, want error", raw)
		}
	}
}

func TestValidateDatabaseURI(t *testing.T) {
	allowlist, err := ParseAllowedHosts("db.example.com:26257,admin.example.com,::1")
	if err != nil {
		t.Fatalf("ParseAllowedHosts: %v", err)
	}
	cases := []struct {
		name    string
		uri     string
		wantErr string
	}{
		{
			name: "allowed host and explicit port",
			uri:  "postgresql://user:dummysecret@db.example.com:26257/kwdb",
		},
		{
			name:    "portless DSN is rejected",
			uri:     "postgresql://user:dummysecret@db.example.com/kwdb",
			wantErr: "explicit port is required",
		},
		{
			name:    "unbracketed IPv6 DSN is rejected",
			uri:     "postgresql://user:dummysecret@::1:8080/kwdb",
			wantErr: "IPv6 hosts must be bracketed",
		},
		{
			name:    "query host override is rejected",
			uri:     "postgresql://user:dummysecret@db.example.com:26257/kwdb?sslmode=disable&host=evil.example.com",
			wantErr: "must not override host or port",
		},
		{
			name:    "query port override is rejected",
			uri:     "postgresql://user:dummysecret@db.example.com:26257/kwdb?sslmode=disable&port=6543",
			wantErr: "must not override host or port",
		},
		{
			name:    "allowed host with wrong port is denied",
			uri:     "postgresql://user:dummysecret@db.example.com:26258/kwdb",
			wantErr: "not allowed",
		},
		{
			name: "bare host entry allows any port",
			uri:  "postgresql://user:dummysecret@admin.example.com:9999/kwdb",
		},
		{
			name: "IPv6 DSN target is checked by canonical address",
			uri:  "postgresql://user:dummysecret@[0:0:0:0:0:0:0:1]:26257/kwdb",
		},
		{
			name:    "unknown host is denied",
			uri:     "postgresql://user:dummysecret@evil.example.com:26257/kwdb",
			wantErr: "X-Database-URI target evil.example.com:26257 is not allowed",
		},
		{
			name:    "unknown IPv6 host is denied",
			uri:     "postgresql://user:dummysecret@[2001:db8::99]:26257/kwdb",
			wantErr: "not allowed",
		},
		{
			name:    "malformed DSN is rejected without echoing credentials",
			uri:     "postgresql://user:dummysecret@db.example.com:abc/kwdb",
			wantErr: "invalid X-Database-URI",
		},
		{
			name:    "empty DSN is rejected",
			uri:     "  ",
			wantErr: "empty database URI",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := allowlist.ValidateDatabaseURI(tc.uri)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateDatabaseURI(%q): %v", tc.uri, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateDatabaseURI(%q) = nil, want error containing %q", tc.uri, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(err.Error(), "dummysecret") {
				t.Errorf("error leaked DSN credentials: %q", err.Error())
			}
		})
	}
}

func TestValidateAdminBaseURL(t *testing.T) {
	allowlist, err := ParseAllowedHosts("admin.example.com:8080,metrics.example.com,[::1]:8080")
	if err != nil {
		t.Fatalf("ParseAllowedHosts: %v", err)
	}
	cases := []struct {
		name    string
		rawURL  string
		wantErr string
	}{
		{name: "explicit allowed host and port", rawURL: "http://admin.example.com:8080"},
		{name: "https scheme does not change explicit port check", rawURL: "https://admin.example.com:8080/path"},
		{name: "host:port entry rejects default http port 80", rawURL: "http://admin.example.com", wantErr: "not allowed"},
		{name: "host:port entry rejects default https port 443", rawURL: "https://admin.example.com", wantErr: "not allowed"},
		{name: "bare host entry allows any port", rawURL: "https://metrics.example.com:9443/base"},
		{name: "IPv6 URL", rawURL: "http://[::1]:8080"},
		{name: "IPv6 URL rejected port", rawURL: "http://[::1]:9090", wantErr: "not allowed"},
		{name: "disallowed host", rawURL: "http://evil.example.com:8080", wantErr: "X-Admin-Base-URL target evil.example.com:8080 is not allowed"},
		{name: "bare allowed host:port", rawURL: "admin.example.com:8080"},
		{name: "bare allowed host", rawURL: "metrics.example.com"},
		{name: "bare disallowed host", rawURL: "evil.example.com:8080", wantErr: "not allowed"},
		{name: "malformed URL", rawURL: "http://[::1", wantErr: "malformed admin base URL"},
		{name: "empty URL", rawURL: "  ", wantErr: "empty admin base URL"},
		{name: "credentials in URL are never echoed", rawURL: "http://user:dummysecret@evil.example.com:8080", wantErr: "not allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := allowlist.ValidateAdminBaseURL(tc.rawURL)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateAdminBaseURL(%q): %v", tc.rawURL, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateAdminBaseURL(%q) = nil, want error containing %q", tc.rawURL, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(err.Error(), "dummysecret") {
				t.Errorf("error leaked URL credentials: %q", err.Error())
			}
		})
	}
}

func TestAllowlistPortMatchingAndCaseSensitivity(t *testing.T) {
	allowlist, err := ParseAllowedHosts("DB.Example.COM:26257")
	if err != nil {
		t.Fatalf("ParseAllowedHosts: %v", err)
	}
	if !allowlist.Allows("db.example.com", "26257") {
		t.Fatal("case-insensitive host with matching port should be allowed")
	}
	if !allowlist.Allows("Db.Example.Com", "026257") {
		t.Fatal("canonical numeric port forms should match")
	}
	if !allowlist.Allows("db.example.com", "26257 ") {
		t.Fatal("trailing whitespace in port should be trimmed and match")
	}
}

func TestParseAllowedHostsInvalidEntryDoesNotEchoValue(t *testing.T) {
	raw := "http://user:" + "flagsecretvalue" + "@db.example.com"
	_, err := ParseAllowedHosts(raw)
	if err == nil {
		t.Fatal("invalid allowlist entry was accepted")
	}
	if strings.Contains(err.Error(), "flagsecretvalue") || strings.Contains(err.Error(), "user:") {
		t.Fatalf("allowlist parse error leaked the raw entry: %q", err.Error())
	}
}
