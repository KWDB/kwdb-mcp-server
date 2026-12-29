---
title: Troubleshooting
id: troubleshooting_en
---

# Troubleshooting

## Startup or Listener Failures

- **Missing token**: HTTP/SSE requires `--auth-token-file`, or `KWDB_MCP_AUTH_TOKEN_FILE` when the flag is omitted. An explicit empty value or invalid file does not fall back to the environment variable.
- **Token file rejected**: Make sure it is a regular file containing one line of at least 43 printable characters (the base64 encoding of 32 random bytes; for example `head -c 32 /dev/urandom | base64 > /run/secrets/mcp.token`). Only permissions `0400`, `0600`, `0440`, or `0640` are allowed; other modes reject startup.
- **Non-loopback bind rejected**: `--host 0.0.0.0`, `::`, hostnames, and wildcard interfaces are not provably loopback. They require `--tls-cert`, `--tls-key`, and a non-empty `--allowed-hosts`. Only loopback binds (`127.0.0.0/8` or `::1`) may use plain HTTP.
- **TLS configuration rejected**: `--tls-cert` and `--tls-key` must be supplied together as a PEM certificate and private key. Missing either one rejects startup. TLS applies to HTTP and standalone SSE.
- **Unsupported option combination**: `stdio` supports fixed mode only and rejects `--target-mode=request` as well as network options (`--auth-token-file`, TLS, Host/Origin settings). `--target-mode=request` rejects a startup DSN, default admin URL, fixed admin credentials, or the credential reuse flag. Fixed mode rejects `--target-authorization` and `--target-policy-file`.
- **DSN file error**: `--dsn-file` and a positional DSN are mutually exclusive. The DSN file must be a regular, restricted, non-empty one-line file. Prefer the file over passing a connection string on the command line.

## HTTP 401 / 403 / 400

| Symptom | What to check |
|---|---|
| HTTP `401` with `WWW-Authenticate: Bearer` | The Bearer token is missing or invalid. Every `/mcp` request, the `/sse` GET, and every `/message` POST must carry exactly one `Authorization: Bearer <token>` header. Never put the token in a URL, tool argument, or message body. Restart the listener after replacing the token file. |
| HTTP `403`, Host rejected | The inbound `Host` is checked. A non-loopback listener requires `--allowed-hosts`; entries must exactly match the `Host` the client sends (including a port when used) and support no wildcards or schemes. On loopback without `--allowed-hosts`, only `localhost` and loopback IP literals are accepted. |
| HTTP `403`, Origin rejected | `--allowed-origins` is an exact list of `scheme://host[:port]` values; when empty, every request carrying `Origin` is rejected. Do not confuse Origin with `--allowed-db-hosts` or `--allowed-hosts`. CORS preflight never bypasses authentication; actual requests still need the Bearer token. |
| HTTP `403`, target denied | A request-mode target failed `--allowed-db-hosts` or `--target-policy-file`. Check that both the SQL `host:port` and the admin origin are approved. Cross-host targets, plaintext admin, private CA trust, and client certificates require explicit policy rules. In delegated mode, an allowlist can only narrow policy, never broaden it. |
| HTTP `400`, invalid or conflicting target headers | Fixed mode rejects `X-Database-URI` and `X-Admin-Base-URL` (including empty values). Request mode rejects missing, duplicate, conflicting, or malformed target headers. Do not send dynamic target headers in fixed mode or mix the modes; set targets only in trusted HTTP client configuration, not in tool arguments or model output. |
| HTTP `413` / `415` / entry `429` | Request body over 4 MiB, a non-JSON `POST`, or an entry concurrency/request limit. Entry HTTP `429` is different from the JSON-RPC tool-limit code `4290`; honor `Retry-After` and check the request body. |

## Database Connection or Target Errors

- Check the database address, port, user, password, database name, network reachability, and that the database user has sufficient privileges.
- **Fixed mode**: `read-query`, `write-query`, database-reading resources/prompts, and `query-slow-sql` use the fixed SQL target; `query-metrics` uses the fixed admin target. Do not send `X-Database-URI` in fixed mode; its presence is rejected as a mode conflict.
- **Request mode**: every SQL call must carry `X-Database-URI` (a full PostgreSQL URI) from the trusted client; resources/prompts that read the database use the same request DSN. `query-slow-sql` needs only that SQL target and never calls admin. `query-metrics` uses the request DSN and may also carry `X-Admin-Base-URL`.
- Request mode with `--target-authorization=allowlist` (the default) requires a non-empty `--allowed-db-hosts`, and every SQL and admin target must match. Matching is literal by host and port; DNS is not resolved. Combine the allowlist with network egress controls.
- Dynamic request-mode DSNs must include an explicit port; bracket IPv6 literals when a port is present. Omitting `sslmode` makes the server require `verify-full`; `require`, `verify-ca`, duplicate keys, and unknown target overrides are rejected. `disable` is accepted only when the matching `--target-policy-file` rule sets `allowInsecureSQL=true`; never bypass TLS verification as a workaround.
- Fixed-mode DSNs accept `disable`, `require`, `verify-ca`, and `verify-full`; `allow` and `prefer` are not supported values. Prefer `verify-full` with the proper trust roots.
- Rejected targets should expose only the necessary target information and never echo the database password or the full connection string; do not log raw DSNs.
- Check whether another process occupies the listening port, and verify that the client points to the correct protocol and port.

## Metrics (`query-metrics`) and the Admin Endpoint

- **Known limitation predating this upgrade**: `query-metrics` requires the KaiwuDB Enterprise `POST /restapi/ts/query` API. Open-source KWDB builds exposing only `POST /ts/query` are not supported by this tool. There is no automatic fallback or path override via `--admin-base-url`. SQL and slow SQL queries are unaffected.
- **SQL works but metrics report `admin authentication failed`**: check API availability for your database edition first. HTTP 200 with application code `-1` can come from the general REST authentication handler and does not prove that the metrics route exists or that the password is wrong. This is distinct from an MCP 401. Configure trusted HTTPS and credentials only for an existing API requiring authentication. Plain HTTP never carries credentials.
- `query-metrics` calls admin `/restapi/ts/query`. `query-slow-sql` is only a SQL `SELECT` over `kwdb_internal.node_statement_statistics` and does **not** use the admin endpoint or admin credentials, so an admin configuration problem should not break slow SQL queries.
- **Fixed HTTPS admin missing credentials**: provide either `--admin-credentials-file` or `--admin-use-db-credentials`; they are mutually exclusive. Without either, the server still starts, but `query-metrics` returns a missing-credentials error and sends no anonymous or fallback HTTPS request. SQL and slow SQL are unaffected.
- **Invalid fixed-mode credentials file**: it must be a UTF-8 JSON object with exactly two non-empty string fields, `username` and `password`; duplicate keys, unknown keys, wrong types, empty values, or trailing content are rejected. Errors do not echo file contents.
- **Fixed-mode admin address/CA**: without `--admin-base-url`, the admin origin is derived as HTTPS port `8080` on the fixed SQL host; other hosts/ports require an explicit `--admin-base-url`. Use `--admin-ca-file` for a private PEM trust bundle (admin HTTPS only); the default is system roots. Redirects are not followed automatically; configure the final URL.
- **Fixed plaintext HTTP admin**: set the final URL explicitly with `--admin-base-url http://...` and do not configure admin credentials or `--admin-use-db-credentials`; combining them rejects startup. Never send credentials to plaintext admin.
- **Request-mode admin**: use only the current request's `X-Database-URI` credentials (for an HTTPS admin target) and optional `X-Admin-Base-URL`; never use fixed admin settings, startup credentials, or another request's target. If the admin target needs Basic credentials and the request DSN has none, only metrics fails. A derived admin URL still defaults to HTTPS port `8080` and must pass target policy.
- **Admin certificate verification failure**: check that the admin URL host matches the certificate, the certificate is not expired, and `--admin-ca-file` or the `adminCAFile` rule field is the correct PEM trust bundle. The server does not skip certificate verification or fall back to another CA or plaintext.
- **Policy file errors**: `--target-policy-file` is request-mode only. The top level must be an array; each rule requires an exact `sql` (`host:port`) and an `adminOrigins` array. Unknown fields, duplicate `sql` keys, and credential fields are rejected. `sqlCertFile`, `sqlKeyFile`, and `sqlUser` must appear together; a rule with SQL client-certificate settings must be the only rule. `allowPlainAdmin` permits only the rule's listed HTTP origins; `allowInsecureSQL` permits `sslmode=disable` only for that rule.

## Tool-Call Rate Limiting (`4290`)

- JSON-RPC error **`4290`** with message `rate limit exceeded: too many tool calls` means `tools/call` exceeded the tool-call rate limit; it does not mean authentication failed. A missing/invalid token returns HTTP `401` before the tool limiter.
- Defaults are `--rate-limit-rps 20` and `--rate-limit-burst 40`. Only `tools/call` is limited; discovery, resources, prompts, and other MCP methods are unaffected. `--rate-limit-rps 0` disables only the tool-call limit, not authentication or entry limits.
- Streamable HTTP keys the bucket by the direct peer IP (`RemoteAddr`); `X-Forwarded-For` and `X-Real-IP` are **not** trusted. Behind a reverse proxy all clients share the proxy's bucket; rate-limit per authenticated identity at the gateway or adjust the server limit instead of parsing forwarding headers.
- `stdio`, SSE, and calls without a usable client IP share one bucket; standalone SSE traffic can hit `4290` sooner.
- Do not automatically retry write operations after `4290`. Reduce call frequency, raise `--rate-limit-rps` / `--rate-limit-burst`, or apply per-client limits at the gateway.

## SSE Mode Issues

| Issue | What to do |
|---|---|
| Connection refused | Ensure KWDB MCP Server is running and listening on the specified address. Check the scheme (HTTPS for non-loopback; plaintext HTTP only on loopback), host, and port. |
| Client tries to use `BASE_URL` for messages | The standalone SSE message endpoint is now advertised as the relative path `/message` on the same origin as `/sse`. No `BASE_URL` setting is used; submit messages to the advertised relative path on the same origin. |
| HTTP `401` | Both the `/sse` GET and **every** `/message` POST require `Authorization: Bearer <token>`. In request mode, `X-Database-URI` / `X-Admin-Base-URL` must also be sent on each `/message` POST, not only on the stream GET. |
| Non-loopback SSE will not start | Configure `--tls-cert`, `--tls-key`, and a non-empty `--allowed-hosts`; plaintext non-loopback SSE is rejected. |
| Browser CORS/Origin errors | Configure exact `--allowed-origins` values without wildcards; verify the browser's scheme, host, and port. |
| Frequent `4290` on SSE | Standalone SSE has no per-client HTTP key, so all SSE tool calls share one rate-limit bucket. Reduce concurrency, adjust limits, or move to `/mcp`. |

> SSE is deprecated. Use Streamable HTTP `/mcp` for new integrations. Legacy SSE clients must support custom authentication headers on both the GET stream and every `/message` POST.
