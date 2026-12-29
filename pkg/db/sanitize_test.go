package db

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

const redactionTestPassword = "p@ss'word\\Z"

func redactionTestDSN(t *testing.T) string {
	t.Helper()
	u := url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword("alice", redactionTestPassword),
		Host:     "db.example.com:26257",
		Path:     "/appdb",
		RawQuery: "sslmode=verify-full",
	}
	return u.String()
}

func TestRedactorRemovesSecretsAndURIs(t *testing.T) {
	raw := redactionTestDSN(t)
	red := newRedactor(raw, redactionTestPassword)
	encoded := url.QueryEscape(redactionTestPassword)
	pathEncoded := url.PathEscape(redactionTestPassword)

	messages := []string{
		"connect failed for " + raw,
		"bad password=" + redactionTestPassword,
		"user=alice password='" + redactionTestPassword + "' host=db.example.com",
		"quoted password='othersecret' rejected",
		"encoded " + encoded + " and " + pathEncoded,
		"URL postgresql://bob:hunter2@other.example:5432/db",
		`{"password":"jssecret"}`,
	}
	for _, message := range messages {
		got := red.sanitize(message)
		for _, secret := range []string{redactionTestPassword, encoded, pathEncoded, "othersecret", "hunter2", "jssecret"} {
			if secret != "" && strings.Contains(got, secret) {
				t.Errorf("sanitize(%q) leaked %q: %q", message, secret, got)
			}
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Errorf("sanitize(%q) = %q, expected redaction marker", message, got)
		}
	}

	if got := red.sanitize("plain failure without secrets"); got != "plain failure without secrets" {
		t.Errorf("safe message changed: %q", got)
	}
	var nilRedactor *redactor
	if got := nilRedactor.sanitize("postgresql://u:topsecret@h/db"); strings.Contains(got, "topsecret") || !strings.Contains(got, "[REDACTED]") {
		t.Errorf("nil redactor did not redact URL: %q", got)
	}
}

func TestSanitizeErrorPreservesIdentity(t *testing.T) {
	raw := redactionTestDSN(t)
	red := newRedactor(raw, redactionTestPassword)

	base := fmt.Errorf("driver failed for %s password=%s: %w", raw, redactionTestPassword, context.DeadlineExceeded)
	got := red.sanitizeError(base)
	if got == nil {
		t.Fatal("sanitizeError returned nil")
	}
	if strings.Contains(got.Error(), redactionTestPassword) || strings.Contains(got.Error(), raw) {
		t.Errorf("sanitized error leaked credentials: %q", got.Error())
	}
	if !errors.Is(got, context.DeadlineExceeded) {
		t.Error("sanitizeError lost errors.Is(context.DeadlineExceeded)")
	}

	limitErr := fmt.Errorf("outer: %w: row limit", ErrResultTooLarge)
	wrapped := red.sanitizeError(fmt.Errorf("postgresql://u:topsecret@h/db failed: %w", limitErr))
	if !errors.Is(wrapped, ErrResultTooLarge) {
		t.Error("sanitizeError lost ErrResultTooLarge identity")
	}
	if strings.Contains(wrapped.Error(), "topsecret") {
		t.Errorf("sanitized error leaked URL credential: %q", wrapped.Error())
	}

	safe := errors.New("database pool not initialized")
	if got := red.sanitizeError(safe); got != safe {
		t.Errorf("safe error should be returned unchanged, got %v", got)
	}
	if red.sanitizeError(nil) != nil {
		t.Error("sanitizeError(nil) must return nil")
	}
}
