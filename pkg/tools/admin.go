package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/target"
)

// adminTSQueryPath is the only admin REST endpoint the MCP server calls. The
// executor concatenates it onto a validated scheme://host[:port] origin, so a
// caller can never steer the request to a custom path.
const adminTSQueryPath = "/restapi/ts/query"

var errAdminAuth = errors.New("admin authentication failed")

// adminRequestTimeout bounds a single admin REST call end to end (connect,
// TLS handshake, send, receive). No retries are performed: a failed call is
// surfaced to the caller, which decides whether to try again.
const adminRequestTimeout = 30 * time.Second

// adminMaxResponseBytes bounds how much of an admin response body is read.
// Upstream responses are untrusted; an oversized body is rejected instead of
// being buffered in memory or echoed back to the client.
const adminMaxResponseBytes int64 = 4 << 20

const (
	// missingAdminCredentialsError is returned when an HTTPS admin target has
	// no usable Basic-Auth pair. KaiwuDB secure clusters require Basic Auth,
	// so failing locally avoids sending an unauthenticated request (or a
	// request for a different target's credentials) to the cluster.
	missingAdminCredentialsError = "HTTPS admin endpoint requires credentials"

	// errAdminTargetUnavailable is returned when the request context carries
	// no resolved admin target. The admin tools never derive a target from
	// request headers, startup defaults, or a DSN; only the request-scoped
	// target resolved by the server entrypoint is trusted.
	errAdminTargetUnavailable = "admin target is not available for this request"
)

// adminEndpoint is the validated, canonical form of a request-scoped admin
// target. It carries no secrets beyond the Basic-Auth pair that is already
// approved for this exact HTTPS origin.
type adminEndpoint struct {
	baseURL  string
	user     string
	password string
	ca       *x509.CertPool
	useTLS   bool
}

// adminEndpointFromTarget validates the request-scoped admin target and turns
// it into the exact origin the executor is allowed to contact.
//
// Security rules enforced here (defense in depth on top of pkg/target):
//   - A nil target or an empty AdminURL is denied. There is no derivation from
//     the SQL DSN and no fallback to startup flags or request headers.
//   - AdminURL must be an absolute HTTP(S) origin: a scheme, a host, and an
//     optional port. Userinfo, query strings, fragments, custom paths, and
//     control characters are rejected.
//   - HTTPS targets require both an admin username and password;
//     missing credentials fail before any network activity.
//   - Plain HTTP targets never carry credentials. A plain HTTP target that
//     arrives with credentials is rejected rather than silently downgraded.
//   - Only the target's own AdminCA is used for TLS verification. A nil CA
//     means the system root store; verification is never disabled.
func adminEndpointFromTarget(t *target.Resolved) (*adminEndpoint, error) {
	if t == nil {
		return nil, errors.New(errAdminTargetUnavailable)
	}
	baseURL, useTLS, err := validateAdminBaseURL(t.AdminURL)
	if err != nil {
		return nil, err
	}
	ep := &adminEndpoint{
		baseURL: baseURL,
		ca:      t.AdminCA,
		useTLS:  useTLS,
	}
	if useTLS {
		if t.AdminUser == "" || t.AdminPassword == "" {
			return nil, errors.New(missingAdminCredentialsError)
		}
		ep.user = t.AdminUser
		ep.password = t.AdminPassword
	} else if t.AdminUser != "" || t.AdminPassword != "" {
		return nil, errors.New("admin credentials are not permitted on a plain HTTP admin endpoint")
	}
	return ep, nil
}

// validateAdminBaseURL checks that raw is an absolute HTTP(S) origin and
// returns the canonical origin (lowercased scheme, no trailing slash) plus
// whether TLS is required. Error messages never echo raw because it may carry
// operator-supplied secret material (userinfo, query tokens).
func validateAdminBaseURL(raw string) (string, bool, error) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return "", false, errors.New("invalid admin base URL: an absolute HTTP(S) origin is required")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", false, errors.New("invalid admin base URL: an absolute HTTP(S) origin is required")
		}
	}
	u, err := neturl.Parse(raw)
	if err != nil || u == nil {
		return "", false, errors.New("invalid admin base URL: an absolute HTTP(S) origin is required")
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "", false, errors.New("invalid admin base URL: an absolute HTTP(S) origin is required")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false, errors.New("invalid admin base URL: only HTTP and HTTPS origins are supported")
	}
	if u.User != nil {
		return "", false, errors.New("invalid admin base URL: userinfo is not permitted")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", false, errors.New("invalid admin base URL: query strings and fragments are not permitted")
	}
	if (u.Path != "" && u.Path != "/") || (u.RawPath != "" && u.RawPath != "/") {
		return "", false, errors.New("invalid admin base URL: a custom path is not permitted")
	}
	if strings.ContainsAny(u.Host, " \t\r\n") {
		return "", false, errors.New("invalid admin base URL: an absolute HTTP(S) origin is required")
	}
	if port := u.Port(); port != "" {
		n, parseErr := strconv.Atoi(port)
		if parseErr != nil || n < 1 || n > 65535 {
			return "", false, errors.New("invalid admin base URL: invalid port")
		}
	}
	return scheme + "://" + u.Host, scheme == "https", nil
}

// buildAuthHeader returns the HTTP Basic Authorization value for a non-empty
// password. Callers must only use it for verified HTTPS endpoints.
func buildAuthHeader(password, user string) string {
	if password == "" {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// AdminResponse is a parsed KaiwuDB admin REST response. KaiwuDB surfaces
// success and failure through the body's `code` field rather than HTTP
// status codes, so callers must inspect Code instead of relying on the
// transport layer. Raw preserves the response body so downstream code can
// reach into extra payload fields the parser does not model; the body is
// already bounded by doAdminRequest.
type AdminResponse struct {
	Code int             `json:"code"`
	Desc string          `json:"desc"`
	Raw  json.RawMessage `json:"-"`
}

// parseAdminResponse decodes a KaiwuDB admin REST response body.
//
// Upstream payloads are untrusted data. Error messages therefore never echo
// the response body, the upstream "desc" text, or an unexpected non-JSON
// prefix: they report only a safe category (and, for business errors, the
// integer code). Code 0 (or missing) is treated as success and the raw bytes
// are preserved as a copy. Bodies larger than adminMaxResponseBytes are
// rejected as defense in depth even if a caller bypassed doAdminRequest.
func parseAdminResponse(body []byte) (*AdminResponse, error) {
	if int64(len(body)) > adminMaxResponseBytes {
		return nil, errors.New("admin response too large")
	}
	resp := &AdminResponse{Raw: json.RawMessage(append([]byte(nil), body...))}
	if err := json.Unmarshal(body, resp); err != nil {
		return nil, errors.New("unexpected admin response format")
	}
	switch {
	case resp.Code == 0:
		return resp, nil
	case resp.Code == -1:
		return nil, errAdminAuth
	default:
		return nil, fmt.Errorf("admin API error: code=%d", resp.Code)
	}
}

// newAdminHTTPClient builds the HTTP client for a single admin call. The
// client is deliberately created per call so that no connection, TLS session,
// or trust configuration is ever shared across targets or requests.
//
//   - TLS verification is always enabled. RootCAs comes from the resolved
//     target (nil means the system root store); InsecureSkipVerify is never set.
//   - Proxy is nil so environment-configured proxies are never used to reach
//     an approved admin origin.
//   - Redirects are never followed. Returning http.ErrUseLastResponse makes
//     the client surface the 3xx response, which doAdminRequest rejects.
func newAdminHTTPClient(ep *adminEndpoint) *http.Client {
	transport := &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			RootCAs:    ep.ca,
			MinVersion: tls.VersionTLS12,
		},
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          1,
		MaxConnsPerHost:       1,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	return &http.Client{
		Timeout:   adminRequestTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// doAdminRequest performs a single admin REST call against the request-scoped
// target and returns the response, its bounded body, and an error.
//
// Security properties:
//   - The target is validated by adminEndpointFromTarget before any network
//     activity. A nil target, empty AdminURL, malformed origin, or HTTPS
//     target without credentials fails fast with no request on the wire.
//   - Basic Auth is attached only for HTTPS endpoints. Plain HTTP endpoints
//     are rejected if they carry credentials and never receive an
//     Authorization header.
//   - Redirects are not followed; a 3xx status is reported as an error.
//   - Upstream bodies are never echoed in errors. Non-2xx responses report
//     only the HTTP status category and code; JSON business errors are
//     translated by parseAdminResponse.
//   - Success bodies are read with a hard size cap (adminMaxResponseBytes).
func doAdminRequest(ctx context.Context, t *target.Resolved, method, path string, body []byte) (*http.Response, []byte, error) {
	ep, err := adminEndpointFromTarget(t)
	if err != nil {
		return nil, nil, err
	}
	if path != adminTSQueryPath {
		return nil, nil, errors.New("unsupported admin endpoint path")
	}

	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	rawURL := ep.baseURL + path
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, nil, sanitizeAdminRequestError(rawURL, err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if ep.useTLS {
		req.Header.Set("Authorization", buildAuthHeader(ep.password, ep.user))
	}

	client := newAdminHTTPClient(ep)
	if transport, ok := client.Transport.(*http.Transport); ok {
		defer transport.CloseIdleConnections()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, sanitizeAdminRequestError(rawURL, err)
	}
	// Always close the body; doAdminRequest returns a fully-read body so
	// callers never need to (and must not) stream from it.
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return resp, nil, fmt.Errorf("admin API redirect rejected: status=%d", resp.StatusCode)
	case resp.StatusCode >= 500:
		return resp, nil, fmt.Errorf("admin API server error: status=%d", resp.StatusCode)
	case resp.StatusCode >= 400:
		return resp, nil, fmt.Errorf("admin API client error: status=%d", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return resp, nil, fmt.Errorf("admin API unexpected status: status=%d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, adminMaxResponseBytes+1)
	respBody, err := io.ReadAll(limited)
	if err != nil {
		return nil, nil, sanitizeAdminRequestError(rawURL, err)
	}
	if int64(len(respBody)) > adminMaxResponseBytes {
		return resp, nil, errors.New("admin response too large")
	}
	return resp, respBody, nil
}

// sanitizeAdminRequestError keeps transport errors actionable without echoing
// URL credentials, paths, query parameters, or fragments. The executor only
// ever builds a validated origin plus the fixed adminTSQueryPath, but this
// scrub remains as defense in depth for errors that include the raw URL.
func sanitizeAdminRequestError(rawURL string, err error) error {
	if err == nil {
		return nil
	}
	safeURL := "admin endpoint"
	if parsed, parseErr := neturl.Parse(rawURL); parseErr == nil && parsed != nil {
		// Keep only scheme and host so path/query/fragment tokens cannot leak.
		safeURL = (&neturl.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
	}
	message := err.Error()
	if rawURL != "" {
		message = strings.ReplaceAll(message, rawURL, safeURL)
	}
	return fmt.Errorf("admin request failed: %s", message)
}
