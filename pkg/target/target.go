// Package target resolves the effective, policy-checked database and admin
// targets for an MCP request.
//
// A Policy is built once at startup from operator configuration (target mode,
// authorization policy, fixed DSN, admin settings, allowed host list and the
// optional static target policy file). Resolve is then called per request with
// the HTTP headers supplied by the caller; it returns the only targets and
// credentials a tool may use. It never reads process defaults, environment
// variables, other requests, or persistent state.
//
// The package is deliberately limited to the standard library and pkg/ctxutil:
// it does not import pkg/db, pkg/tools or pkg/server, and it performs no
// network or database activity.
package target

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
)

// ErrForbidden is the sentinel wrapped by errors returned when a syntactically
// valid request target is not permitted by the configured policy (HTTP 403).
// All other Resolve errors describe malformed or conflicting request input and
// map to HTTP 400.
var ErrForbidden = errors.New("target is not permitted by policy")

// Target modes and request-mode authorization policies accepted by Config.
const (
	ModeFixed   = "fixed"
	ModeRequest = "request"

	AuthorizationAllowlist = "allowlist"
	AuthorizationDelegated = "delegated"
)

// Request header names carrying per-request targets. Both are only accepted in
// request mode; fixed mode rejects their presence.
const (
	HeaderDatabaseURI  = "X-Database-URI"
	HeaderAdminBaseURL = "X-Admin-Base-URL"
)

// Config is the operator configuration consumed by New. Empty Mode defaults to
// fixed; empty Authorization in request mode defaults to allowlist.
type Config struct {
	Mode                  string
	Authorization         string
	DSN                   string
	AdminBaseURL          string
	AdminCAFile           string
	AdminCredentialsFile  string
	AllowedDBHosts        string
	PolicyFile            string
	AdminUseDBCredentials bool
}

// Resolved is the validated, request-scoped target handed to executors. It is
// an alias for ctxutil.Resolved so executors can consume targets stored in the
// request context without an import cycle. DSN is the normalized SQL target
// (fixed DSN in fixed mode, per-request DSN in request mode; empty for
// discovery-only request calls). AdminURL is a validated origin
// (scheme://host[:port], no userinfo/path/query/fragment) or empty when no
// admin target was requested or an inferred one was not approved. AdminCA is
// non-nil only for an approved HTTPS admin target with an operator CA; nil
// means system roots. AdminUser/AdminPassword are empty for plain HTTP admin
// targets and when no usable credential was configured.
type Resolved = ctxutil.Resolved

// Policy is an immutable, startup-validated target policy.
type Policy struct {
	mode          string
	authorization string
	allowed       *hostAllowlist
	rules         map[string]*policyRule
	adminCA       *x509.CertPool
	fixed         *Resolved
}

// New validates cfg and builds an immutable Policy. Every configuration error
// is reported without echoing credentials or raw target values. All
// configuration is validated before any listener or pool should be created.
func New(cfg Config) (*Policy, error) {
	switch cfg.Mode {
	case "", ModeFixed:
		return newFixedPolicy(cfg)
	case ModeRequest:
		return newRequestPolicy(cfg)
	default:
		return nil, errors.New("invalid target mode: must be fixed or request")
	}
}

func newFixedPolicy(cfg Config) (*Policy, error) {
	if cfg.Authorization != "" {
		return nil, errors.New("target authorization policy is only valid in request mode")
	}
	if cfg.PolicyFile != "" {
		return nil, errors.New("target policy file is only valid in request mode")
	}
	if cfg.AdminCredentialsFile != "" && cfg.AdminUseDBCredentials {
		return nil, errors.New("admin credentials file and admin database credential reuse are mutually exclusive")
	}
	if cfg.DSN == "" {
		return nil, errors.New("fixed target mode requires a database DSN")
	}

	dsn, err := parseDSN(cfg.DSN, false)
	if err != nil {
		return nil, fmt.Errorf("invalid fixed database DSN: %v", err)
	}
	allowed, err := parseAllowedDBHosts(cfg.AllowedDBHosts)
	if err != nil {
		return nil, fmt.Errorf("invalid allowed-db-hosts: %v", err)
	}
	if allowed != nil && !allowed.Allows(dsn.host, strconv.Itoa(dsn.port)) {
		return nil, errors.New("fixed database target is outside the configured allowed-db-hosts list")
	}

	var instanceCA *x509.CertPool
	if cfg.AdminCAFile != "" {
		instanceCA, err = loadCertPool(cfg.AdminCAFile)
		if err != nil {
			return nil, fmt.Errorf("invalid admin CA file: %v", err)
		}
	}

	var adminOrigin *origin
	if cfg.AdminBaseURL != "" {
		o, err := parseAdminOrigin(cfg.AdminBaseURL)
		if err != nil {
			return nil, fmt.Errorf("invalid admin base URL: %v", err)
		}
		if allowed != nil && !allowed.Allows(o.host, strconv.Itoa(o.port)) {
			return nil, errors.New("fixed admin target is outside the configured allowed-db-hosts list")
		}
		if o.scheme == "http" && (cfg.AdminCredentialsFile != "" || cfg.AdminUseDBCredentials) {
			return nil, errors.New("admin credentials cannot be used with a plain HTTP admin target")
		}
		adminOrigin = &o
	} else {
		// Fixed mode always infers an HTTPS admin target on port 8080 from the
		// fixed SQL host. If the operator's host list does not permit that
		// derived target, SQL still works and only metrics fails (AdminURL is
		// left empty) instead of fabricating an unapproved destination.
		derived := origin{scheme: "https", host: dsn.host, port: defaultAdminPort}
		if allowed == nil || allowed.Allows(derived.host, strconv.Itoa(derived.port)) {
			adminOrigin = &derived
		}
	}

	var adminUser, adminPassword string
	if cfg.AdminCredentialsFile != "" {
		adminUser, adminPassword, err = loadAdminCredentials(cfg.AdminCredentialsFile)
		if err != nil {
			return nil, err
		}
	} else if cfg.AdminUseDBCredentials {
		adminUser, adminPassword = dsn.user, dsn.password
	}

	resolved := &Resolved{DSN: dsn.build(nil), Request: false}
	if adminOrigin != nil {
		resolved.AdminURL = adminOrigin.String()
		if adminOrigin.scheme == "https" {
			resolved.AdminUser = adminUser
			resolved.AdminPassword = adminPassword
			resolved.AdminCA = instanceCA
		}
	}
	return &Policy{mode: ModeFixed, fixed: resolved}, nil
}

func newRequestPolicy(cfg Config) (*Policy, error) {
	if cfg.DSN != "" {
		return nil, errors.New("request target mode must not configure a startup DSN")
	}
	if cfg.AdminBaseURL != "" {
		return nil, errors.New("request target mode must not configure an admin base URL")
	}
	if cfg.AdminCredentialsFile != "" {
		return nil, errors.New("request target mode must not configure admin credentials")
	}
	if cfg.AdminUseDBCredentials {
		return nil, errors.New("admin database credential reuse is only valid in fixed mode")
	}

	auth := cfg.Authorization
	if auth == "" {
		auth = AuthorizationAllowlist
	}
	if auth != AuthorizationAllowlist && auth != AuthorizationDelegated {
		return nil, errors.New("invalid target authorization policy: must be allowlist or delegated")
	}

	allowed, err := parseAllowedDBHosts(cfg.AllowedDBHosts)
	if err != nil {
		return nil, fmt.Errorf("invalid allowed-db-hosts: %v", err)
	}
	if auth == AuthorizationAllowlist && (allowed == nil || allowed.Len() == 0) {
		return nil, errors.New("request mode with allowlist authorization requires a non-empty allowed-db-hosts list")
	}

	var rules map[string]*policyRule
	if cfg.PolicyFile != "" {
		loaded, err := loadPolicyFile(cfg.PolicyFile)
		if err != nil {
			return nil, err
		}
		if allowed != nil {
			// The static file and the host list intersect: a rule or origin
			// outside the list is a configuration error, not a silent grant.
			for _, rule := range loaded.list {
				if !allowed.Allows(rule.SQLHost, rule.SQLPort) {
					return nil, fmt.Errorf("target policy entry %d: sql target is outside allowed-db-hosts", rule.index)
				}
				for _, o := range rule.originList {
					if !allowed.Allows(o.host, strconv.Itoa(o.port)) {
						return nil, fmt.Errorf("target policy entry %d: admin origin is outside allowed-db-hosts", rule.index)
					}
				}
			}
		}
		rules = loaded.byKey
	}

	var instanceCA *x509.CertPool
	if cfg.AdminCAFile != "" {
		instanceCA, err = loadCertPool(cfg.AdminCAFile)
		if err != nil {
			return nil, fmt.Errorf("invalid admin CA file: %v", err)
		}
	}

	return &Policy{
		mode:          ModeRequest,
		authorization: auth,
		allowed:       allowed,
		rules:         rules,
		adminCA:       instanceCA,
	}, nil
}

// Resolve validates the supplied request headers against the policy. A nil
// header map is allowed. In request mode a request carrying neither target
// header yields an empty Resolved with Request set (discovery-only calls).
//
// Header handling:
//   - fixed mode rejects any X-Database-URI / X-Admin-Base-URL header, even an
//     empty one, because silently ignoring it would run with default authority;
//   - request mode rejects duplicate fields and an explicit admin header
//     without a database URI;
//   - every present target header is parsed and policy-checked before it can
//     be returned to an executor.
//
// Errors that wrap ErrForbidden mean the request is denied by policy (HTTP
// 403); all other errors are malformed input or mode conflicts (HTTP 400).
func (p *Policy) Resolve(h http.Header) (*Resolved, error) {
	if p == nil {
		return nil, errors.New("target policy is not configured")
	}
	dsnVals, adminVals := collectTargetHeaders(h)

	if p.mode == ModeFixed {
		if len(dsnVals) > 0 || len(adminVals) > 0 {
			return nil, errors.New("fixed target mode does not accept X-Database-URI or X-Admin-Base-URL headers; remove them or switch to request mode")
		}
		if p.fixed == nil {
			return nil, errors.New("target policy is not configured")
		}
		resolved := *p.fixed
		return &resolved, nil
	}

	if len(dsnVals) > 1 {
		return nil, fmt.Errorf("duplicate %s header", HeaderDatabaseURI)
	}
	if len(adminVals) > 1 {
		return nil, fmt.Errorf("duplicate %s header", HeaderAdminBaseURL)
	}
	if len(dsnVals) == 0 && len(adminVals) == 0 {
		return &Resolved{Request: true}, nil
	}

	// Validate every present target header's format, even when the other
	// header is missing, so an explicit bad value is never treated as absent.
	var explicitAdmin *origin
	if len(adminVals) == 1 {
		if strings.TrimSpace(adminVals[0]) == "" {
			return nil, fmt.Errorf("invalid %s: empty admin base URL", HeaderAdminBaseURL)
		}
		o, err := parseAdminOrigin(adminVals[0])
		if err != nil {
			return nil, fmt.Errorf("invalid %s: %v", HeaderAdminBaseURL, err)
		}
		explicitAdmin = &o
	}
	if len(dsnVals) == 0 {
		return nil, fmt.Errorf("%s requires %s in request mode", HeaderAdminBaseURL, HeaderDatabaseURI)
	}
	if dsnVals[0] == "" {
		return nil, fmt.Errorf("invalid %s: empty database URI", HeaderDatabaseURI)
	}

	parsed, err := parseDSN(dsnVals[0], true)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %v", HeaderDatabaseURI, err)
	}

	sqlHost := parsed.host
	sqlPort := strconv.Itoa(parsed.port)
	if p.allowed != nil && !p.allowed.Allows(sqlHost, sqlPort) {
		return nil, forbidden("%s target is not allowed by the configured host allowlist", HeaderDatabaseURI)
	}

	var rule *policyRule
	if p.rules != nil {
		rule = p.rules[sqlTargetKey(sqlHost, sqlPort)]
		if rule == nil {
			return nil, forbidden("%s target is not permitted by the target policy", HeaderDatabaseURI)
		}
	}
	if rule != nil && rule.SQLUser != "" && parsed.user != rule.SQLUser {
		return nil, forbidden("%s user is not permitted by the target policy", HeaderDatabaseURI)
	}
	if parsed.sslmode == "disable" && (rule == nil || !rule.AllowInsecureSQL) {
		return nil, forbidden("%s sslmode=disable is not permitted for this target", HeaderDatabaseURI)
	}
	if rule != nil && rule.mtls && parsed.sslmode != "verify-full" {
		return nil, forbidden("%s must use sslmode=verify-full for this target", HeaderDatabaseURI)
	}

	resolved := &Resolved{DSN: parsed.build(rule), Request: true}

	if explicitAdmin != nil {
		o := *explicitAdmin
		if p.allowed != nil && !p.allowed.Allows(o.host, strconv.Itoa(o.port)) {
			return nil, forbidden("%s target is not allowed by the configured host allowlist", HeaderAdminBaseURL)
		}
		if p.rules != nil {
			if !rule.adminAllowed(o) {
				return nil, forbidden("%s target is not permitted for this database target", HeaderAdminBaseURL)
			}
		} else if o.scheme != "https" || o.host != sqlHost {
			// Without a static policy file only an HTTPS admin origin on the
			// same canonical host is paired with the SQL target; plain HTTP
			// requires an explicit allowPlainAdmin policy rule.
			return nil, forbidden("%s target is not permitted for this database target", HeaderAdminBaseURL)
		}
		if o.scheme == "http" && (rule == nil || !rule.AllowPlainAdmin) {
			return nil, forbidden("%s plain HTTP target is not permitted", HeaderAdminBaseURL)
		}
		resolved.AdminURL = o.String()
		if o.scheme == "https" {
			resolved.AdminCA = p.adminCAPool(rule)
			resolved.AdminUser = parsed.user
			resolved.AdminPassword = parsed.password
		}
		return resolved, nil
	}

	// No admin header: only try the inferred https://<sql host>:8080 origin.
	// When that origin is not approved, leave AdminURL empty so SQL operations
	// keep working and only metrics fails (never try other origins).
	derived := origin{scheme: "https", host: sqlHost, port: defaultAdminPort}
	approved := true
	if p.allowed != nil && !p.allowed.Allows(derived.host, strconv.Itoa(derived.port)) {
		approved = false
	}
	if p.rules != nil && !rule.adminAllowed(derived) {
		approved = false
	}
	if approved {
		resolved.AdminURL = derived.String()
		resolved.AdminCA = p.adminCAPool(rule)
		resolved.AdminUser = parsed.user
		resolved.AdminPassword = parsed.password
	}
	return resolved, nil
}

func (p *Policy) adminCAPool(rule *policyRule) *x509.CertPool {
	if rule != nil && rule.AdminCA != nil {
		return rule.AdminCA
	}
	return p.adminCA
}

// sqlTargetKey renders the canonical lookup key for an exact SQL host:port.
func sqlTargetKey(host, port string) string {
	return net.JoinHostPort(host, port)
}

// collectTargetHeaders gathers all values for the two target headers across
// case-insensitive key spellings. A present key with no values counts as one
// empty value so it is still treated as an explicit (invalid) header.
func collectTargetHeaders(h http.Header) (dsnVals, adminVals []string) {
	for key, values := range h {
		canonical := ""
		switch {
		case strings.EqualFold(key, HeaderDatabaseURI):
			canonical = "dsn"
		case strings.EqualFold(key, HeaderAdminBaseURL):
			canonical = "admin"
		default:
			continue
		}
		collected := values
		if len(collected) == 0 {
			collected = []string{""}
		}
		if canonical == "dsn" {
			dsnVals = append(dsnVals, collected...)
		} else {
			adminVals = append(adminVals, collected...)
		}
	}
	return dsnVals, adminVals
}

func forbidden(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrForbidden, fmt.Sprintf(format, args...))
}
