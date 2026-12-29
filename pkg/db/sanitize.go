package db

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// redactor removes connection secrets from a message before it is returned to
// a caller or written to a log. Database credentials are supplied per request,
// so a driver error must never be allowed to echo the raw DSN, the decoded
// password, or a URL-encoded form of the password.
type redactor struct {
	secrets []string
}

var (
	dsnURLPattern = regexp.MustCompile(`(?i)postgres(?:ql)?://[^\s"'<>]+`)
	// passwordKeyPattern handles both keyword/value conninfo (password=... or
	// password='...') and form-like strings. Values are replaced as a whole,
	// including quoted values containing spaces or escaped quotes.
	passwordKeyPattern  = regexp.MustCompile(`(?i)(password\s*=\s*)(?:'(?:[^'\\]|\\.)*'|\S+)`)
	passwordJSONPattern = regexp.MustCompile(`(?i)("password"\s*:\s*")[^"]*(")`)
)

// newRedactor builds a redactor for rawDSN and any additional secrets (for
// example a password decoded from a keyword/value DSN). It never inspects the
// environment.
func newRedactor(rawDSN string, extraSecrets ...string) *redactor {
	seen := make(map[string]struct{})
	add := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
	}
	if rawDSN != "" {
		add(rawDSN)
		if info, err := ParseDBURL(rawDSN); err == nil {
			if info.Password != "" {
				add(info.Password)
				add(url.QueryEscape(info.Password))
				add(url.PathEscape(info.Password))
			}
		}
	}
	for _, s := range extraSecrets {
		add(s)
		add(url.QueryEscape(s))
		add(url.PathEscape(s))
	}
	secrets := make([]string, 0, len(seen))
	for s := range seen {
		secrets = append(secrets, s)
	}
	// Replace longer secrets first so a secret that contains another secret
	// does not leave a fragment behind.
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return &redactor{secrets: secrets}
}

// sanitize returns message with all known secrets, PostgreSQL URIs and
// password assignments redacted. It is safe to call on a nil redactor.
func (r *redactor) sanitize(message string) string {
	if message == "" {
		return message
	}
	if r != nil {
		for _, secret := range r.secrets {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	message = dsnURLPattern.ReplaceAllString(message, "postgresql://[REDACTED]")
	message = passwordKeyPattern.ReplaceAllString(message, "${1}[REDACTED]")
	message = passwordJSONPattern.ReplaceAllString(message, "${1}[REDACTED]${2}")
	return message
}

// sanitizeError rewrites err so that its Error() string is redacted while
// errors.Is/errors.As still see the original cause. Errors that do not change
// are returned unchanged.
func (r *redactor) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	msg := r.sanitize(err.Error())
	if msg == err.Error() {
		return err
	}
	return &sanitizedError{msg: msg, cause: err}
}

type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.cause }
