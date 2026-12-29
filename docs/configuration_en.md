# Configuration and MCP reference

[Home](../README.md) · [Client setup](integrate-llm-agent_en.md) · [Troubleshooting](troubleshooting_en.md)

## Security

### Authentication (`--auth-token-file`)

- HTTP and SSE require a Bearer token on every request: `/mcp`, `/sse`, and `/message` all require exactly one `Authorization: Bearer <token>` header. stdio does not use an HTTP token. A missing or invalid token returns HTTP `401` with `WWW-Authenticate: Bearer`.
- Start an HTTP or SSE listener with `--auth-token-file <path>`, or set `KWDB_MCP_AUTH_TOKEN_FILE` when the flag is omitted. An explicit `--auth-token-file` value must name a valid readable token file; an empty or invalid explicit value is rejected and does not fall back to the environment variable or anonymous access.
- The token file must be a regular file containing one line of at least 43 printable characters — the base64 encoding of 32 random bytes (for example `(umask 077; set -C; openssl rand -base64 32 > /run/secrets/mcp.token)`). A trailing newline is ignored. Only permissions `0400`, `0600`, `0440`, or `0640` are accepted; any other mode rejects startup. Never log or echo the token, and do not put it in a URL, tool argument, or model prompt.
- One token represents one service identity, not an end user. Use a dedicated token and isolated instance per trust boundary; untrusted tenants must not share an instance or token. Rotate by preparing a new token file and restarting the listener; old sessions are closed with the old listener.
- An authenticated reverse proxy or API gateway can still be used: have it authenticate end users, remove untrusted identity headers, inject a backend-only token, and protect the proxy-to-server hop with HTTPS when they are on different hosts. Do not rely only on loopback, `Host`, `Origin`, forwarding headers, or a session ID for access control.

### Listener TLS, Host, and Origin

- `--host` defaults to `127.0.0.1`. Plain HTTP is accepted only on a provably loopback bind (`127.0.0.0/8` or `::1`). Any non-loopback bind — including `0.0.0.0`, `::`, hostnames, or wildcard interfaces — must configure both `--tls-cert` and `--tls-key` and a non-empty `--allowed-hosts`; otherwise startup fails. The TLS flags apply to HTTP and standalone SSE, must be supplied together, and never downgrade to HTTP.
- `--allowed-hosts`: comma-separated exact `Host` names or `host:port` entries (no wildcards, schemes, or paths). When set, only matching `Host` values are accepted. Without it, a loopback listener accepts only `localhost` and loopback IP literals; a non-loopback listener cannot start. For a public name or reverse proxy, list the exact host names (and ports if applicable) that clients send in `Host`. Rejected `Host` values return HTTP `403`.
- `--allowed-origins`: comma-separated exact browser origins of the form `scheme://host[:port]`. A request with an `Origin` header is accepted only if it matches exactly; an empty list rejects every request carrying `Origin`. Approved origins are echoed exactly with `Vary: Origin`; `*` is never returned. CORS preflight only validates the approved origin, method, and allowed headers and does not execute MCP or bypass authentication. A request without `Origin` must still authenticate.

### Target modes and authorization (`--target-mode`, `--target-authorization`)

- `--target-mode=fixed` (default) needs one startup database URI: pass `--dsn-file <path>` (recommended; a regular restricted file containing one PostgreSQL URI) or put the URI as the only positional argument. The two are mutually exclusive. `read-query`, `write-query`, database resources/prompts, and `query-slow-sql` use the fixed SQL target; `query-metrics` uses the fixed admin target. Do not send `X-Database-URI` or `X-Admin-Base-URL` in fixed mode: their presence, even empty, is rejected.
- `--target-mode=request` accepts no startup DSN, no default admin URL, and no startup admin credentials or reuse flag. It is allowed on HTTP and SSE only. Discovery needs no target header; SQL tools and database-reading resources/dynamic prompts must receive `X-Database-URI` on every request; `query-metrics` uses that request's `X-Database-URI` and may also use `X-Admin-Base-URL`; `query-slow-sql` uses only the SQL target and never calls admin. Put both target headers in the trusted client's HTTP configuration, never in tool arguments, model prompts, or URLs. Missing, empty, duplicate, conflicting, or invalid target headers fail closed: there is no fallback to a startup or previous request target, and targets never carry over between requests or sessions.
- Request-mode authorization: `--target-authorization=allowlist` is the default and requires a non-empty `--allowed-db-hosts` list; a missing list rejects startup. `--target-authorization=delegated` must be selected explicitly. It is for a dedicated trusted backend that approves data-source targets itself; it may start with no data sources and omit `--allowed-db-hosts`. Delegated authorization does not authenticate end users and does not loosen TLS, target pairing, or egress limits; do not give this token to users, browsers, models, or generic connectors. `request` with `stdio`, a startup DSN, a default admin URL, default admin credentials, or a credential reuse flag is rejected. Fixed mode with a dynamic authorization mode or `--target-policy-file` is rejected.
- `--allowed-db-hosts`: comma-separated exact SQL/admin hosts or `host:port` entries (for example `db.example.com:26257,ops.example.com:8443,[::1]:26257`). In request mode every client-selected SQL and admin target must match; list explicit ports and bracket IPv6 literals that carry a port. In `delegated` mode it is optional and, when present, can only narrow policy. An empty list does not mean allow-all in request mode; `allowlist` cannot start without it. Matching is literal, does not resolve DNS, and does not restrict the IP addresses a permitted hostname may resolve to; combine it with network egress controls.
- `--target-policy-file` (optional, request mode): a JSON array of rules. Each rule requires `sql` (an exact `host:port`) and `adminOrigins` (an array of exact admin origins; an empty array means SQL only), plus optional `sqlCAFile`, `adminCAFile`, `allowInsecureSQL`, `allowPlainAdmin`, and the mTLS trio `sqlCertFile`, `sqlKeyFile`, `sqlUser` (all three together). Credential fields, wildcards, duplicate `sql` keys, unknown fields, and malformed values are rejected. When configured, only listed SQL targets and paired admin origins are accepted (and `--allowed-db-hosts`, if also set, only narrows them); do not rely on two independently allowlisted hosts to justify cross-host credentials. Without a policy file, request mode allows only the same normalized host for SQL and HTTPS admin (different approved ports are allowed); cross-host use, plaintext admin, per-target CA, or SQL client-certificate use requires explicit policy rules. `allowInsecureSQL=true` allows `sslmode=disable` only for that rule; it never permits `require` or `verify-ca` in request mode. `allowPlainAdmin=true` permits only the explicitly listed HTTP admin origins. A rule with SQL client-certificate fields must be the only rule, bind one SQL endpoint/user, and cannot set `allowInsecureSQL`.
- SQL TLS in request mode: omitting `sslmode` makes the server require `verify-full`; `verify-full` is accepted; `require` and `verify-ca` are rejected; `disable` is accepted only with `allowInsecureSQL=true` for that target. Fixed mode keeps the driver's `disable`, `require`, `verify-ca`, and `verify-full`; `verify-full` is recommended, and `allow`/`prefer` are not supported values. TLS trust is never downgraded automatically.

### Admin endpoint credentials and trust

- `query-metrics` uses the admin `/restapi/ts/query` endpoint; `query-slow-sql` is a SQL `SELECT` over `kwdb_internal.node_statement_statistics` and does not use the admin endpoint or admin credentials.
- In fixed mode, `--admin-base-url` optionally sets the final admin origin; when omitted, the admin origin is derived from the fixed SQL host as HTTPS port `8080`. A plain HTTP admin endpoint must be set explicitly with `--admin-base-url`; it must not be given admin credentials. `--admin-ca-file` is a PEM trust bundle used only for admin HTTPS; the default is the system trust store. Redirects are not followed automatically; configure the final URL.
- Fixed-mode HTTPS admin requires credentials from either `--admin-credentials-file` or `--admin-use-db-credentials` (the latter explicitly allows reusing the fixed SQL credentials for the bound HTTPS admin origin). The two are mutually exclusive. Without either, the server still starts, but `query-metrics` returns a missing-credentials error and sends no anonymous or fallback HTTPS request; SQL tools and `query-slow-sql` are unaffected. Supplying credentials together with a plain HTTP admin target is rejected at startup.
- The credentials file is a UTF-8 JSON object with exactly two non-empty string fields, `username` and `password`; duplicate keys, unknown keys, wrong types, empty values, and trailing content are rejected. Keep it readable only by the server process.
- In request mode, `query-metrics` uses only the current request's `X-Database-URI` credentials (when the admin target is HTTPS) and optionally `X-Admin-Base-URL`; it never reads fixed admin settings, startup credentials, or another request's target. If the request's admin target needs Basic credentials and the request DSN has none, only the metrics call fails; there is no fallback.

### Tool-call rate limiting (`--rate-limit-rps`, `--rate-limit-burst`)

- Only `tools/call` requests are limited; discovery, resources, prompts, and other MCP methods are not affected by these flags. A denied call is rejected with a JSON-RPC error and the tool handler does not run.
- Defaults are `--rate-limit-rps 20` (sustained requests per second per key) and `--rate-limit-burst 40` (bucket size). `--rate-limit-rps 0` disables tool-call rate limiting (authentication and resource limits remain active). RPS must be a finite non-negative number; when RPS is greater than 0, burst must be at least 1. Invalid values are rejected at startup.
- The limiter is per key. For Streamable HTTP and standalone SSE, the key is the direct peer IP from the connection (`RemoteAddr`); `X-Forwarded-For` and `X-Real-IP` are deliberately **not** trusted. For stdio or any request without a usable client IP, all calls share one bucket.
- **Reverse-proxy caveat:** behind a gateway or reverse proxy, the direct peer is normally the proxy, so all clients share the proxy's IP bucket. Use per-client rate limiting at the gateway (for example by authenticated identity) or adjust this server-side limit as appropriate. Do not add trusted-proxy header parsing inside this server as a way to recover client IPs; it would make the limiter spoofable.
- Denied calls return JSON-RPC error code **`4290`** with message `rate limit exceeded: too many tool calls`. This application-defined code is outside the JSON-RPC reserved range (`-32768` to `-32000`) and the MCP reserved server-error range (`-32020` to `-32099`). The mcp-go default `-32029` is intentionally overridden because it lies in that reserved range. Do not automatically retry write tool calls after a `4290`.

## Target policy examples

Save one JSON array as the `--target-policy-file` and replace the example hosts, ports and certificate paths. With `allowlist`, include each SQL and admin address in `--allowed-db-hosts` as well. Omitting the admin header selects only HTTPS port 8080 on the SQL host, never another origin.

**Cross-host HTTPS**: send `X-Admin-Base-URL: https://ops.example.com:8443` for metrics. The instance-wide `--admin-ca-file` works in both modes; a rule's `adminCAFile` takes precedence.

```json
[
  {
    "sql": "db.example.com:26257",
    "adminOrigins": ["https://ops.example.com:8443"],
    "sqlCAFile": "/etc/kwdb/sql-ca.crt",
    "adminCAFile": "/etc/kwdb/admin-ca.crt"
  }
]
```

**Isolated tests**: approve a single SQL target without admin access. `sslmode=disable` sends no SQL password.

```json
[{"sql":"test.example.com:26257","adminOrigins":[],"allowInsecureSQL":true}]
```

**Dedicated SQL mTLS instance**: exactly one rule. The request user and endpoint must match. Use `verify-full` and never supply local file paths in client headers.

```json
[
  {
    "sql": "db.example.com:26257",
    "adminOrigins": ["https://db.example.com:8080"],
    "sqlUser": "reader",
    "sqlCAFile": "/etc/kwdb/ca.crt",
    "sqlCertFile": "/etc/kwdb/client.reader.crt",
    "sqlKeyFile": "/run/secrets/client.reader.key"
  }
]
```

## Tools and resources

Check `isError` for tool failures even after HTTP 200. Unmatched resource URIs return `-32602` for modern requests and `-32002` for legacy sessions.

### MCP Resources

MCP Resources allow the KWDB MCP Server to expose data and content that can be read by MCP clients and used as context for LLM interactions. The KWDB MCP Server provides the following MCP Resources:

| Resources           | URI Format                       | Description                                                                            | Example                     |
|---------------------|----------------------------------|----------------------------------------------------------------------------------------|-----------------------------|
| Product information | `kwdb://product_info`            | Product information, including the version and supported features                      | `kwdb://product_info`      |
| Database metadata   | `kwdb://db_info/{database_name}` | Information about a specific database, including the engine type, comments, and tables | `kwdb://db_info/db_shig`    |
| Table schema        | `kwdb://table/{table_name}`      | Schema of a specific table, including columns and example queries                      | `kwdb://table/user_profile` |

### MCP Tools

The MCP Tools enable the KWDB MCP Server to expose executable functionality to MCP clients. Through MCP Tools, LLMs can interact with external systems. The KWDB MCP Server provides the following MCP Tools.

#### read-query

`read-query` returns an array of rows for queries such as `SELECT`, `SHOW` and `EXPLAIN`. It adds `LIMIT 20` to simple `SELECT` queries without a limit. **The tool name and SQL classification do not enforce database read-only access.** This release also registers `write-query`. For reporting, use a dedicated least-privilege database account and keep write credentials out of the reporting deployment.

Examples:

```sql
-- Query table data.
SELECT * FROM users LIMIT 10;

-- List all created tables.
SHOW TABLES;

-- Execute a SQL query and generate details about the SQL query.
EXPLAIN ANALYZE SELECT * FROM orders WHERE user_id = 1;
```

#### write-query

The KWDB MCP Server executes data modification queries, including DML and DDL operations.

Examples:

```sql
-- Insert data into the table.
INSERT INTO users (name, email) VALUES ('John Doe', 'john@example.com');

-- Update data in the table.
UPDATE users SET email = 'new-email@example.com' WHERE id = 1;

-- Remove data from the table.
DELETE FROM users WHERE id = 1;

-- Create a table.
CREATE TABLE products (id SERIAL PRIMARY KEY, name TEXT, price DECIMAL);

-- Add a column to a table.
ALTER TABLE products ADD COLUMN description TEXT;

-- Remove a table.
DROP TABLE products;
```

#### query-metrics

The KWDB MCP Server can query historical runtime metrics through the database admin `/restapi/ts/query` API. The tool accepts a fixed catalog of 32 inspection metrics (QPS, CPU, memory, latency, storage, cluster, network). Each call requires `metric_names`, `start_ms`, `end_ms`, and `sample_ms`.

The admin target and its credentials depend on the target mode:

- In `fixed` mode, the admin origin comes from `--admin-base-url` or is derived from the fixed SQL host as HTTPS port `8080`. Fixed HTTPS admin requires either `--admin-credentials-file` or `--admin-use-db-credentials`; without either, the call returns a missing-credentials error and no HTTPS admin request is sent. `--admin-ca-file` supplies an optional PEM trust bundle; HTTPS certificates are always verified.
- In `request` mode, `query-metrics` uses only the current request's `X-Database-URI` credentials; `X-Admin-Base-URL` is optional. It never uses fixed admin settings, startup credentials, or another request's target. Metrics require Basic credentials for an HTTPS admin target; plain HTTP admin targets are accepted only when explicitly approved by policy.

The 32-metric catalog spans these categories (all `derivative: "none"`):

| Category   | Examples |
|------------|---------|
| Basic      | `cr.node.liveness.livenodes`, `cr.node.sys.uptime` |
| System     | `cr.node.sys.cpu.user.percent`, `cr.store.capacity`, `cr.node.sys.rss` |
| SQL workload | `cr.node.sql.query.count`, `cr.node.exec.latency-p99` |
| Storage    | `cr.store.totalbytes`, `cr.store.livebytes` |
| Cluster    | `cr.store.replicas`, `cr.store.ranges.unavailable` |
| Network    | `cr.node.clock-offset.meannanos` |

Examples:

```json
{
  "metric_names": ["cr.node.sql.query.count", "cr.node.sys.cpu.user.percent"],
  "start_ms": 1775035140000,
  "end_ms": 1775035740000,
  "sample_ms": 60000
}
```

Requires the KaiwuDB `/restapi/ts/query` API. Open-source KWDB builds with only `/ts/query` are not supported by this tool. Example response (one series and one sample shown):

```json
{
  "status": "success",
  "type": "metrics_inspection",
  "data": {
    "results": [{
      "query": {"name": "cr.node.sys.cpu.user.percent"},
      "datapoints": [{"timestamp_nanos": 1775035140000000000, "value": 0.12}]
    }]
  },
  "error": null
}
```

#### query-slow-sql

The KWDB MCP Server can query slow SQL statements by running a SELECT against the cluster-side system table `kwdb_internal.node_statement_statistics`. The tool accepts optional `limit` (default 10), `min_latency_ms` (default 0), and `sort_by` (default `service_lat`; supports `run_lat`, `plan_lat`, `count`). Results include query text, latency fields (in milliseconds), and execution count.

Filtering always runs against `service_latency_ms`, regardless of the chosen `sort_by`. The default call returns the top 10 statements sorted by mean service latency.

Examples:

```json
{
  "limit": 10,
  "min_latency_ms": 100,
  "sort_by": "service_lat"
}
```

Successful response (truncated for brevity):

```json
{
  "data": [
    {
      "id": "1",
      "fingerprint": "1",
      "query": "SELECT count(_), max(\"timestamp\") FROM [DELETE FROM system.rangelog WHERE ...]",
      "service_latency_ms": 103.805022,
      "run_latency_ms": 0.649384,
      "plan_latency_ms": 1.041746,
      "count": 1
    }
  ],
  "status": "success",
  "type": "slow_sql_inspection"
}
```

`query-slow-sql` is SQL-only: in `fixed` mode it uses the fixed SQL target; in `request` mode it uses the current request's `X-Database-URI`. It never calls the admin endpoint and does not require `X-Admin-Base-URL`, `--admin-base-url`, or admin credentials.

### MCP Prompts

MCP Prompts enable the KWDB MCP Server to define reusable prompt templates and workflows that MCP clients can easily surface to users and LLMs. They provide a powerful way to standardize and share common LLM interactions. The KWDB MCP Server provides the following MCP Prompts:

| Type                 | Prompt Name          | Description                                                                                                          |
|----------------------|----------------------|----------------------------------------------------------------------------------------------------------------------|
| Database description | `db_description`     | A comprehensive description of KWDB database, including core functions, supported features, and use cases.           |
| Syntax guide         | `syntax_guide`       | A comprehensive syntax guide for KWDB, including examples of common queries and best practices.                      |
| Cluster management   | `cluster_management` | A comprehensive guide for managing KWDB clusters, including node management, load balancing, and monitoring.         |
| Data migration       | `data_migration`     | A guide for migrating data to and from KWDB, including import/export methods and best practices.                     |
| Installation         | `installation`       | A step-by-step guide for installing and deploying KWDB in various environments.                                      |
| Performance tuning  | `performance_tuning` | A guide for optimizing KWDB performance, including query optimization, indexing strategies, and system-level tuning. |
| Troubleshooting      | `troubleshooting`    | A guide for diagnosing and resolving common KWDB issues and errors.                                                  |
| Backup and restore   | `backup_restore`     | A comprehensive guide for backing up and restoring KWDB databases, including strategies, tools, and best practices.  |
| DBA templates        | `dba_template`       | Templates and guidelines for MCP Prompts writing.                                                                    |

#### Add MCP Prompts

The MCP Prompts are Markdown files stored in the `pkg/prompts/docs/` directory. These files are embedded into the binary when compiling the KWDB MCP Server using Go's `embed` package. Currently, the KWDB MCP Server provides the following Prompts files:

- `pkg/prompts/docs/ReadExamples.md`: contain read query examples (using the `SELECT` statement).
- `pkg/prompts/docs/WriteExamples.md`: contain write query examples (using the `INSERT`, `UPDATE`, `DELETE`, `CREATE`, `ALTER` statements).
- `pkg/prompts/docs/DBDescription.md`: contain the database description.
- `pkg/prompts/docs/SyntaxGuide.md`: contain the SQL syntax guide.
- `pkg/prompts/docs/ClusterManagementGuide.md`: contain the cluster management guide.
- `pkg/prompts/docs/DataMigrationGuide.md`: contain the data migration guide.
- `pkg/prompts/docs/InstallationGuide.md`: contain the installation guide.
- `pkg/prompts/docs/PerformanceTuningGuide.md`: contain the performance tuning guide.
- `pkg/prompts/docs/TroubleShootingGuide.md`: contain the troubleshooting guide.
- `pkg/prompts/docs/BackupRestoreGuide.md`: contain the backup and restore guide.
- `pkg/prompts/docs/DBATemplate.md`: contain the database administration template.

To add MCP Prompts, follow these steps:

1. Create a Markdown file in the `pkg/prompts/docs/` directory, such as `new_usecase.md`.
2. Add the variable and load codes in the [`pkg/prompts/prompts.go`](https://gitee.com/kwdb/kwdb-mcp-server/blob/v4.0.0/pkg/prompts/prompts.go) file.
3. Create a registration function for the new MCP Prompts.
4. Add the registration function call to `registerUseCasePrompts()` in the [`pkg/prompts/prompts.go`](https://gitee.com/kwdb/kwdb-mcp-server/blob/v4.0.0/pkg/prompts/prompts.go) file.
5. Update the `README` file.

For details about how to add MCP Prompts, see comments in the [`pkg/prompts/prompts.go`](https://gitee.com/kwdb/kwdb-mcp-server/blob/v4.0.0/pkg/prompts/prompts.go) file.

#### Modify MCP Prompts

To modify MCP Prompts, follow these steps:

1. Edit the specific Markdown file(s) in the `pkg/prompts/docs/` directory.
2. Run the `make build` command to rebuild the application. The updated MCP Prompts will be embedded in the binary.
