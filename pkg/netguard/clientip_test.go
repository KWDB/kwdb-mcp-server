package netguard

import (
	"context"
	"testing"
)

func TestClientIPFromRemoteAddr(t *testing.T) {
	cases := []struct {
		remoteAddr string
		want       string
	}{
		{"203.0.113.7:54321", "203.0.113.7"},
		{"[2001:db8::7]:54321", "2001:db8::7"},
		{"[::ffff:192.0.2.10]:1234", "192.0.2.10"},
		{"203.0.113.8", "203.0.113.8"},
		{"  203.0.113.9:1  ", "203.0.113.9"},
		{"", ""},
		{"not-an-address", ""},
	}
	for _, tc := range cases {
		if got := ClientIPFromRemoteAddr(tc.remoteAddr); got != tc.want {
			t.Errorf("ClientIPFromRemoteAddr(%q) = %q, want %q", tc.remoteAddr, got, tc.want)
		}
	}
}

func TestClientIPContext(t *testing.T) {
	if got := ClientIPFromContext(nil); got != "" {
		t.Fatalf("ClientIPFromContext(nil) = %q, want empty", got)
	}
	if got := ClientIPFromContext(context.Background()); got != "" {
		t.Fatalf("ClientIPFromContext(background) = %q, want empty", got)
	}
	ctx := WithClientIP(context.Background(), "198.51.100.4")
	if got := ClientIPFromContext(ctx); got != "198.51.100.4" {
		t.Fatalf("ClientIPFromContext = %q, want 198.51.100.4", got)
	}
	// Invalid or empty addresses must not create a key; those requests fall
	// back to the shared rate-limit bucket.
	ctx = WithClientIP(context.Background(), "")
	if got := ClientIPFromContext(ctx); got != "" {
		t.Fatalf("empty IP produced key %q", got)
	}
	ctx = WithClientIP(context.Background(), "not-an-ip")
	if got := ClientIPFromContext(ctx); got != "" {
		t.Fatalf("invalid IP produced key %q", got)
	}
}
