package db

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Target DSN safety limits.
const (
	// DefaultTargetConnectTimeout is the bounded connect_timeout used for a
	// target DSN when the caller did not supply one.
	DefaultTargetConnectTimeout = 10 * time.Second
	// MaxTargetConnectTimeout is the largest connect_timeout a target DSN may
	// request.
	MaxTargetConnectTimeout = 30 * time.Second

	targetApplicationName = "kwdb-mcp-server"
)

// Sentinel errors returned by the defensive connection layer. Their messages
// never contain a raw DSN or credentials.
var (
	// ErrMissingTargetDSN means a request-scoped target carried no database DSN.
	ErrMissingTargetDSN = errors.New("database target DSN is missing")
	// ErrTargetMismatch means an explicit legacy URI disagreed with the
	// request-scoped resolved target.
	ErrTargetMismatch = errors.New("explicit database URI does not match the resolved request target")
	// ErrInvalidTarget means a target DSN failed defensive validation.
	ErrInvalidTarget = errors.New("invalid database target")
	// ErrUnsupportedEnvironment means a lib/pq environment variable that the
	// driver panics on is present in the process environment.
	ErrUnsupportedEnvironment = errors.New("unsupported ambient PostgreSQL environment variable is set")
)

// unsupportedPGEnv lists the PostgreSQL environment variables that lib/pq's
// parseEnviron panics on (or refuses) rather than ignoring. We cannot override
// them through the DSN, so target connections are refused with an actionable
// error instead of allowing a driver panic.
var unsupportedPGEnv = []string{
	"PGHOSTADDR",
	"PGSERVICE",
	"PGSERVICEFILE",
	"PGREALM",
	"PGREQUIRESSL",
	"PGSSLCRL",
	"PGREQUIREPEER",
	"PGKRBSRVNAME",
	"PGGSSLIB",
	"PGSYSCONFDIR",
	"PGLOCALEDIR",
}

// noClientCertPath is a deliberately non-existent path used as an explicit
// sslcert/sslkey value for target connections that did not receive an approved
// client certificate. lib/pq treats an unset sslcert as "load
// ~/.postgresql/postgresql.crt"; passing an explicit missing path makes its
// os.Stat check return ENOENT and skips the default client certificate.
var noClientCertPath = newNoClientCertPath()

func newNoClientCertPath() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return filepath.Join(os.TempDir(), "kwdb-mcp-no-client-cert-"+hex.EncodeToString(buf[:])+".crt")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("kwdb-mcp-no-client-cert-%d-%d.crt", os.Getpid(), time.Now().UnixNano()))
}

// preparedTarget is the normalized, driver-ready description of one database
// target. RawDSN and password are kept only for redaction and pool identity; they
// are never used as map keys, logs or metric labels.
type preparedTarget struct {
	key            string // sha256 of driverDSN; opaque pool cache key
	identity       string // host/port/user/database identity (no credentials)
	driverDSN      string // keyword/value conninfo passed to lib/pq
	rawDSN         string
	request        bool
	host           string
	port           int
	user           string
	database       string
	password       string
	connectTimeout time.Duration
	redactor       *redactor
}

// prepareTarget validates raw and converts it into a lib/pq keyword/value DSN
// with every ambient default that lib/pq would otherwise read explicitly
// pinned. request selects the strict dynamic-target TLS policy; fixed operator
// DSNs keep the full TLS modes supported by lib/pq.
func prepareTarget(raw string, request bool) (preparedTarget, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return preparedTarget{}, ErrMissingTargetDSN
	}
	if err := checkUnsupportedPGEnv(); err != nil {
		return preparedTarget{}, err
	}
	if strings.ContainsRune(raw, 0) {
		return preparedTarget{}, invalidTarget("database URI contains a NUL byte")
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Never wrap url.Error verbatim: its Error() embeds the raw input.
		return preparedTarget{}, invalidTarget("malformed database URI")
	}
	if u.Scheme != "postgresql" {
		return preparedTarget{}, invalidTarget("database URI must start with postgresql://")
	}
	if u.Opaque != "" || u.Fragment != "" || u.RawFragment != "" {
		return preparedTarget{}, invalidTarget("opaque or fragment components are not allowed in a database URI")
	}
	if err := rejectUnencodedAtInUserinfo(raw); err != nil {
		return preparedTarget{}, invalidTarget(err.Error())
	}
	if u.User == nil || u.User.Username() == "" {
		return preparedTarget{}, invalidTarget("missing user in database URI")
	}
	user := u.User.Username()
	if !validDSNComponent(user) {
		return preparedTarget{}, invalidTarget("invalid user in database URI")
	}
	pass, hasPass := u.User.Password()
	if hasPass && strings.ContainsRune(pass, 0) {
		return preparedTarget{}, invalidTarget("invalid password in database URI")
	}
	if !hasPass {
		pass = ""
	}

	host := u.Hostname()
	if host == "" || !validDSNComponent(host) {
		return preparedTarget{}, invalidTarget("missing or invalid host in database URI")
	}
	if strings.HasPrefix(host, "/") {
		return preparedTarget{}, invalidTarget("Unix socket database URIs are not supported")
	}
	port := defaultDBPort
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil {
			return preparedTarget{}, invalidTarget("invalid port in database URI")
		}
	}
	if port < 1 || port > 65535 {
		return preparedTarget{}, invalidTarget("port in database URI is out of range")
	}

	if len(u.Path) < 2 {
		return preparedTarget{}, invalidTarget("empty database name in database URI")
	}
	database := u.Path[1:]
	if !validDSNComponent(database) || strings.Contains(database, "/") {
		return preparedTarget{}, invalidTarget("invalid database name in database URI")
	}

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return preparedTarget{}, invalidTarget("malformed query parameters in database URI")
	}
	for key, values := range query {
		if len(values) != 1 {
			return preparedTarget{}, invalidTarget("duplicate connection parameter in database URI")
		}
		if !allowedTargetParam(key, request) {
			return preparedTarget{}, invalidTarget(fmt.Sprintf("unsupported connection parameter %q in database URI", key))
		}
	}

	sslmode, sslmodeSet := queryParam(query, "sslmode")
	if sslmodeSet && sslmode == "" {
		return preparedTarget{}, invalidTarget("sslmode must not be empty")
	}
	if request {
		if sslmode == "" {
			// Targets normalize this already; keep the safe default at the
			// DB boundary so an omitted value never falls through to lib/pq's
			// ambient-facing default.
			sslmode = "verify-full"
		}
		if sslmode != "verify-full" && sslmode != "disable" {
			return preparedTarget{}, invalidTarget("dynamic database targets require sslmode=verify-full or policy-approved sslmode=disable")
		}
	} else {
		if sslmode == "" {
			// Match lib/pq's documented built-in default while overriding any
			// ambient PGSSLMODE.
			sslmode = "require"
		}
		switch sslmode {
		case "disable", "require", "verify-ca", "verify-full":
		default:
			return preparedTarget{}, invalidTarget("unsupported sslmode in database URI")
		}
	}

	certPath, certSet := queryParam(query, "sslcert")
	keyPath, keySet := queryParam(query, "sslkey")
	rootPath, rootSet := queryParam(query, "sslrootcert")
	if (certSet && certPath == "") || (keySet && keyPath == "") || (rootSet && rootPath == "") {
		return preparedTarget{}, invalidTarget("certificate connection parameters must not be empty")
	}
	if (certPath == "") != (keyPath == "") {
		return preparedTarget{}, invalidTarget("sslcert and sslkey must be provided together")
	}
	if certPath != "" {
		if !validFilePath(certPath) || !validFilePath(keyPath) {
			return preparedTarget{}, invalidTarget("invalid client certificate path in database URI")
		}
		if request && sslmode != "verify-full" {
			return preparedTarget{}, invalidTarget("dynamic client certificates require sslmode=verify-full")
		}
	}
	if rootPath != "" && !validFilePath(rootPath) {
		return preparedTarget{}, invalidTarget("invalid root certificate path in database URI")
	}
	if certPath != "" {
		// lib/pq silently skips a missing sslcert and falls back to no client
		// certificate. An explicitly approved policy certificate must fail
		// closed instead of downgrading the connection identity.
		if !existingRegularFile(certPath) || !existingRegularFile(keyPath) {
			return preparedTarget{}, invalidTarget("approved client certificate or key is unavailable")
		}
	}
	if rootPath != "" && !existingRegularFile(rootPath) {
		return preparedTarget{}, invalidTarget("approved root certificate is unavailable")
	}

	connectTimeout := DefaultTargetConnectTimeout
	if rawTimeout, timeoutSet := queryParam(query, "connect_timeout"); timeoutSet {
		seconds, convErr := strconv.Atoi(rawTimeout)
		maxSeconds := int(MaxTargetConnectTimeout / time.Second)
		if convErr != nil || seconds < 1 || seconds > maxSeconds {
			return preparedTarget{}, invalidTarget("connect_timeout must be an integer between 1 and 30 seconds")
		}
		connectTimeout = time.Duration(seconds) * time.Second
	}

	// P0: never send a reusable password over a plaintext SQL connection. The
	// original credential stays in the redactor so errors/logs remain safe.
	driverPassword := pass
	if sslmode == "disable" {
		driverPassword = ""
	}

	// Pin every option lib/pq would otherwise read from PG* variables. Core
	// connection and TLS identity options are always explicit.
	opts := make([]dsnOption, 0, 20)
	addOpt := func(k, v string) {
		opts = append(opts, dsnOption{key: k, value: v})
	}
	addOpt("user", user)
	addOpt("password", driverPassword)
	addOpt("host", host)
	addOpt("port", strconv.Itoa(port))
	addOpt("dbname", database)
	addOpt("sslmode", sslmode)
	addOpt("connect_timeout", strconv.FormatInt(int64(connectTimeout/time.Second), 10))
	if certPath != "" {
		addOpt("sslcert", certPath)
		addOpt("sslkey", keyPath)
	} else {
		addOpt("sslcert", noClientCertPath)
		addOpt("sslkey", noClientCertPath+".key")
	}
	addOpt("sslrootcert", rootPath)
	sslSNI := "1"
	if !request {
		if v := queryValue(query, "sslsni"); v != "" {
			sslSNI = v
		}
	}
	addOpt("sslsni", sslSNI)

	// lib/pq overrides these two internally unless the DSN says otherwise;
	// setting them explicitly stops ambient values from changing session setup.
	clientEncoding := "UTF8"
	dateStyle := "ISO, MDY"
	if !request {
		if v := queryValue(query, "client_encoding"); v != "" {
			clientEncoding = v
		}
		if v := queryValue(query, "datestyle"); v != "" {
			dateStyle = v
		}
	}
	addOpt("client_encoding", clientEncoding)
	addOpt("datestyle", dateStyle)
	appName := targetApplicationName
	if v := queryValue(query, "application_name"); v != "" {
		appName = v
	}
	addOpt("application_name", appName)

	// Ambient-only options get neutral explicit values when present so an
	// operator's shell PG* settings cannot alter a service connection. We only
	// add them when needed to avoid changing the startup packet for clean
	// environments.
	if _, ok := os.LookupEnv("PGOPTIONS"); ok {
		if _, explicit := query["options"]; !explicit {
			addOpt("options", "")
		}
	}
	if _, ok := os.LookupEnv("PGTZ"); ok {
		if _, explicit := query["timezone"]; !explicit {
			addOpt("timezone", "UTC")
		}
	}
	if _, ok := os.LookupEnv("PGGEQO"); ok {
		if _, explicit := query["geqo"]; !explicit {
			addOpt("geqo", "on")
		}
	}

	// Preserve explicitly configured fixed-mode extra parameters. They are
	// still escaped and were validated against the fixed allowlist above.
	// Iterate in sorted order so the resulting driverDSN (and its pool key)
	// is deterministic.
	if !request {
		extraKeys := make([]string, 0, len(query))
		for key := range query {
			if handledFixedParam[key] {
				continue
			}
			if fixedExtraParams[key] {
				extraKeys = append(extraKeys, key)
			}
		}
		sort.Strings(extraKeys)
		for _, key := range extraKeys {
			addOpt(key, queryValue(query, key))
		}
	}

	var b strings.Builder
	for _, opt := range opts {
		writeKeywordOption(&b, opt.key, opt.value)
	}
	driverDSN := strings.TrimSpace(b.String())
	// Never share the fixed pool's idle-session policy with a dynamic call.
	mode := strconv.FormatBool(request) + "\x00"
	sum := sha256.Sum256([]byte(mode + driverDSN))
	return preparedTarget{
		key:            hex.EncodeToString(sum[:]),
		identity:       mode + strings.ToLower(host) + "\x00" + strconv.Itoa(port) + "\x00" + user + "\x00" + database,
		driverDSN:      driverDSN,
		rawDSN:         raw,
		request:        request,
		host:           host,
		port:           port,
		user:           user,
		database:       database,
		password:       pass,
		connectTimeout: connectTimeout,
		redactor:       newRedactor(raw, pass),
	}, nil
}

type dsnOption struct {
	key   string
	value string
}

// fixedExtraParams is a conservative allowlist of additional libpq/pq options
// that an operator-provided fixed DSN may carry. Dynamic request DSNs never
// accept them.
var fixedExtraParams = map[string]bool{
	"application_name":          true,
	"fallback_application_name": true,
	"options":                   true,
	"client_encoding":           true,
	"datestyle":                 true,
	"timezone":                  true,
	"search_path":               true,
	"sslsni":                    true,
}

// handledFixedParam marks fixed-mode options that are emitted in the
// canonical base section above and must not be appended twice.
var handledFixedParam = map[string]bool{
	"sslmode":          true,
	"connect_timeout":  true,
	"sslcert":          true,
	"sslkey":           true,
	"sslrootcert":      true,
	"sslsni":           true,
	"client_encoding":  true,
	"datestyle":        true,
	"application_name": true,
	"options":          true,
	"timezone":         true,
}

func allowedTargetParam(key string, request bool) bool {
	switch key {
	case "sslmode", "connect_timeout", "sslcert", "sslkey", "sslrootcert":
		return true
	case "host", "port", "hostaddr", "user", "dbname", "password", "sslinline":
		return false
	}
	if request {
		return false
	}
	return fixedExtraParams[key]
}

func queryValue(q url.Values, key string) string {
	if values := q[key]; len(values) == 1 {
		return values[0]
	}
	return ""
}

func queryParam(q url.Values, key string) (string, bool) {
	values, ok := q[key]
	if !ok || len(values) != 1 {
		return "", ok
	}
	return values[0], true
}

func invalidTarget(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidTarget, reason)
}

func validDSNComponent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == 0 || r == '\n' || r == '\r' {
			return false
		}
	}
	return true
}

func validFilePath(s string) bool {
	if s == "" || !validDSNComponent(s) {
		return false
	}
	return true
}

func existingRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// writeKeywordOption appends a lib/pq keyword/value option with single-quoted
// escaping of backslashes and quotes.
func writeKeywordOption(b *strings.Builder, key, value string) {
	b.WriteString(key)
	b.WriteString("='")
	b.WriteString(escapeConnValue(value))
	b.WriteString("' ")
}

func escapeConnValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	return value
}

// checkUnsupportedPGEnv refuses target connections when lib/pq would panic on
// an unsupported ambient environment variable. Supported PG* variables are
// neutralized structurally by prepareTarget instead.
func checkUnsupportedPGEnv() error {
	for _, name := range unsupportedPGEnv {
		if _, ok := os.LookupEnv(name); ok {
			return fmt.Errorf("%w: %s; unset it before starting the server", ErrUnsupportedEnvironment, name)
		}
	}
	return nil
}
