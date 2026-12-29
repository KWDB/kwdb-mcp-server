# KWDB MCP Server

[中文版](README_zh.md)

## Overview

The KWDB MCP Server is a server implementation based on the [MCP](https://modelcontextprotocol.io/introduction) (Model Context Protocol) protocol, which provides a set of tools and resources for interacting with the KWDB database and providing business intelligence functionality through the MCP protocol. The KWDB MCP Server supports reading, writing, querying, modifying data, and performing DDL operations.

### MCP Protocol Compatibility

The server implements the [MCP 2026-07-28 specification](https://modelcontextprotocol.io/specification/2026-07-28) and remains compatible with legacy `initialize`-based clients (`2025-11-25` and earlier). The Streamable HTTP `/mcp` endpoint serves both eras: modern clients use per-request `_meta`, `server/discover`, and `MCP-Protocol-Version`/`Mcp-Method`/`Mcp-Name` headers without sessions, while legacy clients negotiate a version through `initialize`. The deprecated `-t sse` transport remains available for legacy clients; new clients should use Streamable HTTP or stdio.

### Architecture

The core process of the KWDB MCP Server consists of the following components:

- Parse MCP protocol: deal with MCP StdIO or HTTP SSE requests.
- Schedule MCP Tools: distribute API requests based on the types of MCP Tools.
- Prepare queries: automatically add the `LIMIT 20` clause for SQL queries without a `LIMIT` clause.
- Format query results: adopt a consistent JSON format for all API responses.

![](./docs/asset/kwdb_mcp_server_design_en.png)

### Features

- **Read Operations**: execute `SELECT`, `SHOW`, `EXPLAIN`, and other read-only queries.
- **Write Operations**: execute `INSERT`, `UPDATE`, `DELETE`, and `CREATE`, `DROP`, `ALTER` DDL operations.
- **Database Information**: get information about the database, including tables and their schemas.
- **Inspection Tools**: `query-metrics` (fixed catalog of 32 runtime metrics against the admin `/restapi/ts/query` endpoint) and `query-slow-sql` (top-N slow SQL statements via a SELECT against `kwdb_internal.node_statement_statistics`; SQL only, no admin endpoint). Fixed and request modes use different target and credential rules; see [Security](#security) and [Admin endpoint credentials and trust](#admin-endpoint-credentials-and-trust).
- **Syntax Guide**: access a comprehensive syntax guide for KWDB through Prompts.
- **Standard API Response**: provide consistent error handling mechanisms.
    - **Tools Error**: error information is wrapped in result objects with `isError` flag.
    ```json
    {
      "content": [{"type": "text", "text": "Query error: error details"}],
      "isError": true
    }
    ```
    - **Resources Error**: return standard JSON-RPC error responses directly.
    ```json
    {
      "jsonrpc": "2.0",
      "id": 1,
      "error": {
        "code": -32602,  // INVALID_PARAMS: resource does not exist
        "message": "handler not found for resource URI 'kwdb://table/nonexistent': resource not found"
      }
    }
    ```
    For an unmatched resource URI, MCP 2026-07-28 requests return `-32602`; legacy `initialize` sessions on the same endpoint keep `-32002` for backwards compatibility. Registered handlers that fail internally return `-32603`.
    Or internal processing errors:
    ```json
    {
      "jsonrpc": "2.0",
      "id": 1,
      "error": {
        "code": -32603,  // INTERNAL_ERROR: internal resource processing error
        "message": "failed to get table schema for 'tablename': database connection error"
      }
    }
    ```
    - **Success Response**: tools return result objects, resources return content arrays.
- **Automatic LIMIT**: prevent large result sets by automatically adding the `LIMIT 20` clause to `SELECT` queries without a `LIMIT` clause.

### Security

#### Authentication (`--auth-token-file`)

- HTTP and SSE require a Bearer token on every request: `/mcp`, `/sse`, and `/message` all require exactly one `Authorization: Bearer <token>` header. stdio does not use an HTTP token. A missing or invalid token returns HTTP `401` with `WWW-Authenticate: Bearer`.
- Start an HTTP or SSE listener with `--auth-token-file <path>`, or set `KWDB_MCP_AUTH_TOKEN_FILE` when the flag is omitted. An explicit `--auth-token-file` value must name a valid readable token file; an empty or invalid explicit value is rejected and does not fall back to the environment variable or anonymous access.
- The token file must be a regular file containing one line of at least 43 printable characters — the base64 encoding of 32 random bytes (for example `head -c 32 /dev/urandom | base64 > /run/secrets/mcp.token`). A trailing newline is ignored. Only permissions `0400`, `0600`, `0440`, or `0640` are accepted; any other mode rejects startup. Never log or echo the token, and do not put it in a URL, tool argument, or model prompt.
- One token represents one service identity, not an end user. Use a dedicated token and isolated instance per trust boundary; untrusted tenants must not share an instance or token. Rotate by preparing a new token file and restarting the listener; old sessions are closed with the old listener.
- An authenticated reverse proxy or API gateway can still be used: have it authenticate end users, remove untrusted identity headers, inject a backend-only token, and protect the proxy-to-server hop with HTTPS when they are on different hosts. Do not rely only on loopback, `Host`, `Origin`, forwarding headers, or a session ID for access control.

#### Listener TLS, Host, and Origin

- `--host` defaults to `127.0.0.1`. Plain HTTP is accepted only on a provably loopback bind (`127.0.0.0/8` or `::1`). Any non-loopback bind — including `0.0.0.0`, `::`, hostnames, or wildcard interfaces — must configure both `--tls-cert` and `--tls-key` and a non-empty `--allowed-hosts`; otherwise startup fails. The TLS flags apply to HTTP and standalone SSE, must be supplied together, and never downgrade to HTTP.
- `--allowed-hosts`: comma-separated exact `Host` names or `host:port` entries (no wildcards, schemes, or paths). When set, only matching `Host` values are accepted. Without it, a loopback listener accepts only `localhost` and loopback IP literals; a non-loopback listener cannot start. For a public name or reverse proxy, list the exact host names (and ports if applicable) that clients send in `Host`. Rejected `Host` values return HTTP `403`.
- `--allowed-origins`: comma-separated exact browser origins of the form `scheme://host[:port]`. A request with an `Origin` header is accepted only if it matches exactly; an empty list rejects every request carrying `Origin`. Approved origins are echoed exactly with `Vary: Origin`; `*` is never returned. CORS preflight only validates the approved origin, method, and allowed headers and does not execute MCP or bypass authentication. A request without `Origin` must still authenticate.

#### Target modes and authorization (`--target-mode`, `--target-authorization`)

- `--target-mode=fixed` (default) needs one startup database URI: pass `--dsn-file <path>` (recommended; a regular restricted file containing one PostgreSQL URI) or put the URI as the only positional argument. The two are mutually exclusive. `read-query`, `write-query`, database resources/prompts, and `query-slow-sql` use the fixed SQL target; `query-metrics` uses the fixed admin target. Do not send `X-Database-URI` or `X-Admin-Base-URL` in fixed mode: their presence, even empty, is rejected.
- `--target-mode=request` accepts no startup DSN, no default admin URL, and no startup admin credentials or reuse flag. It is allowed on HTTP and SSE only. Discovery needs no target header; SQL tools and database-reading resources/dynamic prompts must receive `X-Database-URI` on every request; `query-metrics` uses that request's `X-Database-URI` and may also use `X-Admin-Base-URL`; `query-slow-sql` uses only the SQL target and never calls admin. Put both target headers in the trusted client's HTTP configuration, never in tool arguments, model prompts, or URLs. Missing, empty, duplicate, conflicting, or invalid target headers fail closed: there is no fallback to a startup or previous request target, and targets never carry over between requests or sessions.
- Request-mode authorization: `--target-authorization=allowlist` is the default and requires a non-empty `--allowed-db-hosts` list; a missing list rejects startup. `--target-authorization=delegated` must be selected explicitly. It is for a dedicated trusted backend that approves data-source targets itself; it may start with no data sources and omit `--allowed-db-hosts`. Delegated authorization does not authenticate end users and does not loosen TLS, target pairing, or egress limits; do not give this token to users, browsers, models, or generic connectors. `request` with `stdio`, a startup DSN, a default admin URL, default admin credentials, or a credential reuse flag is rejected. Fixed mode with a dynamic authorization mode or `--target-policy-file` is rejected.
- `--allowed-db-hosts`: comma-separated exact SQL/admin hosts or `host:port` entries (for example `db.example.com:26257,ops.example.com:8443,[::1]:26257`). In request mode every client-selected SQL and admin target must match; list explicit ports and bracket IPv6 literals that carry a port. In `delegated` mode it is optional and, when present, can only narrow policy. An empty list does not mean allow-all in request mode; `allowlist` cannot start without it. Matching is literal, does not resolve DNS, and does not restrict the IP addresses a permitted hostname may resolve to; combine it with network egress controls.
- `--target-policy-file` (optional, request mode): a JSON array of rules. Each rule requires `sql` (an exact `host:port`) and `adminOrigins` (an array of exact admin origins; an empty array means SQL only), plus optional `sqlCAFile`, `adminCAFile`, `allowInsecureSQL`, `allowPlainAdmin`, and the mTLS trio `sqlCertFile`, `sqlKeyFile`, `sqlUser` (all three together). Credential fields, wildcards, duplicate `sql` keys, unknown fields, and malformed values are rejected. When configured, only listed SQL targets and paired admin origins are accepted (and `--allowed-db-hosts`, if also set, only narrows them); do not rely on two independently allowlisted hosts to justify cross-host credentials. Without a policy file, request mode allows only the same normalized host for SQL and HTTPS admin (different approved ports are allowed); cross-host use, plaintext admin, private CA, or SQL client-certificate use requires explicit policy rules. `allowInsecureSQL=true` allows `sslmode=disable` only for that rule; it never permits `require` or `verify-ca` in request mode. `allowPlainAdmin=true` permits only the explicitly listed HTTP admin origins. A rule with SQL client-certificate fields must be the only rule, bind one SQL endpoint/user, and cannot set `allowInsecureSQL`.
- SQL TLS in request mode: omitting `sslmode` makes the server require `verify-full`; `verify-full` is accepted; `require` and `verify-ca` are rejected; `disable` is accepted only with `allowInsecureSQL=true` for that target. Fixed mode keeps the driver's `disable`, `require`, `verify-ca`, and `verify-full`; `verify-full` is recommended, and `allow`/`prefer` are not supported values. TLS trust is never downgraded automatically.

#### Admin endpoint credentials and trust

- `query-metrics` uses the admin `/restapi/ts/query` endpoint; `query-slow-sql` is a SQL `SELECT` over `kwdb_internal.node_statement_statistics` and does not use the admin endpoint or admin credentials.
- In fixed mode, `--admin-base-url` optionally sets the final admin origin; when omitted, the admin origin is derived from the fixed SQL host as HTTPS port `8080`. A plain HTTP admin endpoint must be set explicitly with `--admin-base-url`; it must not be given admin credentials. `--admin-ca-file` is a PEM trust bundle used only for admin HTTPS; the default is the system trust store. Redirects are not followed automatically; configure the final URL.
- Fixed-mode HTTPS admin requires credentials from either `--admin-credentials-file` or `--admin-use-db-credentials` (the latter explicitly allows reusing the fixed SQL credentials for the bound HTTPS admin origin). The two are mutually exclusive. Without either, the server still starts, but `query-metrics` returns a missing-credentials error and sends no anonymous or fallback HTTPS request; SQL tools and `query-slow-sql` are unaffected. Supplying credentials together with a plain HTTP admin target is rejected at startup.
- The credentials file is a UTF-8 JSON object with exactly two non-empty string fields, `username` and `password`; duplicate keys, unknown keys, wrong types, empty values, and trailing content are rejected. Keep it readable only by the server process.
- In request mode, `query-metrics` uses only the current request's `X-Database-URI` credentials (when the admin target is HTTPS) and optionally `X-Admin-Base-URL`; it never reads fixed admin settings, startup credentials, or another request's target. If the request's admin target needs Basic credentials and the request DSN has none, only the metrics call fails; there is no fallback.

#### Tool-call rate limiting (`--rate-limit-rps`, `--rate-limit-burst`)

- Only `tools/call` requests are limited; discovery, resources, prompts, and other MCP methods are not affected by these flags. A denied call is rejected with a JSON-RPC error and the tool handler does not run.
- Defaults are `--rate-limit-rps 20` (sustained requests per second per key) and `--rate-limit-burst 40` (bucket size). `--rate-limit-rps 0` disables tool-call rate limiting (authentication and resource limits remain active). RPS must be a finite non-negative number; when RPS is greater than 0, burst must be at least 1. Invalid values are rejected at startup.
- The limiter is per key. For Streamable HTTP, the key is the direct peer IP from the connection (`RemoteAddr`); `X-Forwarded-For` and `X-Real-IP` are deliberately **not** trusted. For stdio, SSE, or any request without a usable client IP, all calls share one bucket.
- **Reverse-proxy caveat:** behind a gateway or reverse proxy, the direct peer is normally the proxy, so all clients share the proxy's IP bucket. Use per-client rate limiting at the gateway (for example by authenticated identity) or adjust this server-side limit as appropriate. Do not add trusted-proxy header parsing inside this server as a way to recover client IPs; it would make the limiter spoofable.
- Denied calls return JSON-RPC error code **`4290`** with message `rate limit exceeded: too many tool calls`. This application-defined code is outside the JSON-RPC reserved range (`-32768` to `-32000`) and the MCP reserved server-error range (`-32020` to `-32099`). The mcp-go default `-32029` is intentionally overridden because it lies in that reserved range. Do not automatically retry write tool calls after a `4290`.

![](./docs/asset/mcp-server-security_en.png)

### MCP Resources

MCP Resources allow the KWDB MCP Server to expose data and content that can be read by MCP clients and used as context for LLM interactions. The KWDB MCP Server provides the following MCP Resources:

| Resources           | URI Format                       | Description                                                                            | Example                     |
|---------------------|----------------------------------|----------------------------------------------------------------------------------------|-----------------------------|
| Product information | `kwdb://product_info`            | Product information, including the version and supported features                      | `kwdb://product_info/`      |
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

The KWDB MCP Server can query slow SQL statements by running a SELECT against the cluster-side system table `kwdb_internal.node_statement_statistics`. The tool accepts optional `limit` (default 10), `min_latency_ms` (default 0), and `sort_by` (default `service_lat`; supports `run_lat`, `plan_lat`, `count`). Results include query text, four latency fields (in milliseconds), and execution count.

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
      "service_latency_ms": 3.805022,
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
| Performance tunning  | `performance_tuning` | A guide for optimizing KWDB performance, including query optimization, indexing strategies, and system-level tuning. |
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
2. Add the variable and load codes in the [`pkg/prompts/prompts.go`](./pkg/prompts/prompts.go) file.
3. Create a registration function for the new MCP Prompts.
4. Add the registration function call to `registerUseCasePrompts()` in the [`pkg/prompts/prompts.go`](./pkg/prompts/prompts.go) file.
5. Update the `README` file.

For details about how to add MCP Prompts, see comments in the [`pkg/prompts/prompts.go`](./pkg/prompts/prompts.go) file.

#### Modify MCP Prompts

To modify MCP Prompts, follow these steps:

1. Edit the specific Markdown file(s) in the `pkg/prompts/docs/` directory.
2. Run the `make build` command to rebuild the application. The updated MCP Prompts will be embedded in the binary.

## Build From Source Code

### Prerequisites

- Install Go 1.25.5 or higher.
- Download and install PostgreSQL Driver `lib/pq`.
- Install and start KWDB, configure the authentication method, and create a database. For details, see the [KWDB Documentation Website](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/overview.html).
- Create a user with appropriate privileges on tables and databases. For details, see [Create Users](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/bare-metal/user-config-bare-metal.html).

### Steps

1. Clone the repository.

    ```shell
    git clone https://gitee.com/kwdb/kwdb-mcp-server
    cd kwdb-mcp-server
    ```

2. Install dependencies.

    ```shell
    make deps
    ```

3. Build the application.

    ```shell
    make build
    ```

If you succeed, the application adopts the following structure.

```plain
kwdb-mcp-server/
├── bin/
│   └── kwdb-mcp-server      # Binary executable file
├── cmd/
│   └── kwdb-mcp-server/
│       └── main.go           # The main application
├── pkg/
│   ├── db/
│   │   └── db.go             # Database operations
│   ├── prompts/
│   │   ├── prompts.go        # MCP Prompts
│   │   └── docs/             # MCP Prompts files
│   │       ├── ReadExamples.md     # Read query examples
│   │       ├── WriteExamples.md    # Write query examples
│   │       ├── DBDescription.md    # Database descriptions
│   │       ├── SyntaxGuide.md      # SQL Syntax guide
│   │       ├── ClusterManagementGuide.md # Cluster management guide
│   │       ├── DataMigrationGuide.md    # Data migration guide
│   │       ├── InstallationGuide.md      # Installation guide
│   │       ├── PerformanceTuningGuide.md # Performance tunning
│   │       ├── TroubleShootingGuide.md   # Troubleshooting guide
│   │       ├── BackupRestoreGuide.md     # Backup and restore guide
│   │       └── DBATemplate.md            # DBA templates
│   ├── resources/
│   │   └── resources.go      # MCP Resources
│   ├── server/
│   │   └── server.go         # KWDB MCP Server configurations
│   ├── tools/
│   │   └── tools.go          # MCP Tools
│   └── version/
│       └── version.go        # Version information
├── Makefile                  # Commands for building and running the KWDB MCP Server
└── README.md                 # README file
```

### Start KWDB MCP Server

The server supports three transports:

- **stdio** (default): local process over standard input/output.
- **Streamable HTTP** (`-t http`, recommended): `/mcp`.
- **SSE** (`-t sse`, deprecated): standalone SSE `/sse` plus `/message`; new clients should use HTTP `/mcp`.

HTTP and SSE are network transports and always require a Bearer token and a target mode. `stdio` uses fixed mode only and does not require an HTTP token. See [Security](#security) for token files, TLS/Host/Origin requirements, target headers, admin credentials, and rate limiting.

**Target modes**

- **Fixed (`--target-mode=fixed`, default)**: supply one fixed PostgreSQL URI with `--dsn-file /path/to/kwdb.dsn` (recommended) or as the only positional argument. The URI and `--dsn-file` are mutually exclusive. `read-query`, `write-query`, database resources/prompts, and `query-slow-sql` use this fixed SQL target; `query-metrics` uses the fixed admin target. Clients must not send `X-Database-URI` or `X-Admin-Base-URL`.
- **Request (`--target-mode=request`)**: no startup DSN or admin defaults. Clients must send `X-Database-URI` (and for metrics optionally `X-Admin-Base-URL`) on each request; discovery uses authentication only. `--target-authorization=allowlist` (default) requires non-empty `--allowed-db-hosts`; `--target-authorization=delegated` is only for a dedicated trusted backend that approves targets and may omit the list. Request mode is not available on stdio.
- For fixed HTTPS admin metrics, provide `--admin-credentials-file` or `--admin-use-db-credentials`; see [Admin endpoint credentials and trust](#admin-endpoint-credentials-and-trust).

#### StdIO Mode

- Run with a fixed DSN file (recommended):

    ```shell
    ./bin/kwdb-mcp-server -t stdio --dsn-file /run/secrets/kwdb.dsn
    ```

- Positional DSN is still accepted for compatibility, but passing secrets on the command line is not recommended:

    ```shell
    ./bin/kwdb-mcp-server -t stdio "postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=verify-full"
    ```

- Using the Makefile: `DSN_FILE=/run/secrets/kwdb.dsn make run`

`stdio` defaults to `fixed` target mode, must not use `--target-mode=request`, and does not require an HTTP token or accept network-only options (`--auth-token-file`, TLS, Host/Origin flags).

Parameters:

- `-t` or `--transport`: Transport type, supports `stdio`, `sse`, `http`; default `stdio`.
- `--dsn-file`: Fixed PostgreSQL URI file (one line, regular restricted file). Mutually exclusive with a positional DSN.
- `--target-mode`: `fixed` (default) or `request` (HTTP/SSE only).
- `--allowed-origins`, `--allowed-hosts`, `--auth-token-file`, `--tls-cert`, `--tls-key`: HTTP/SSE only; see [Security](#security).
- `username`, `password`, `hostname`, `port`, `database_name`: components of the PostgreSQL URI.
- `sslmode`: Fixed mode supports `disable`, `require`, `verify-ca`, and `verify-full`; `verify-full` is recommended. `allow` and `prefer` are not supported values. In request mode, omit `sslmode` to use `verify-full`, or use `verify-full`; `disable` requires `allowInsecureSQL=true` in `--target-policy-file` for that target, while `require` and `verify-ca` are rejected.

#### HTTP Mode (Recommended)

- Fixed mode on loopback (plain HTTP is allowed only on loopback; a Bearer token is still required):

    ```shell
    ./bin/kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    The MCP endpoint is `http://127.0.0.1:8080/mcp`. Every client request must include `Authorization: Bearer <token>`.

- Fixed mode on a non-loopback address (HTTPS and `--allowed-hosts` are mandatory):

    ```shell
    ./bin/kwdb-mcp-server -t http --host 0.0.0.0 -p 8443 \
      --tls-cert /etc/kwdb-mcp/server.crt --tls-key /run/secrets/server.key \
      --allowed-hosts mcp.example.com \
      --auth-token-file /run/secrets/mcp.token \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn \
      --admin-base-url https://ops.example.com:8443 --admin-ca-file /etc/kwdb-mcp/ops-ca.pem \
      --admin-credentials-file /run/secrets/admin.json
    ```

    The MCP endpoint is `https://mcp.example.com:8443/mcp` (the client must trust the server certificate). A non-loopback listener without TLS or without `--allowed-hosts` refuses to start.

- Request mode with the default `allowlist` authorization (no startup DSN; clients send the targets and token on every request):

    ```shell
    ./bin/kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode request --target-authorization allowlist \
      --allowed-db-hosts db.example.com:26257,ops.example.com:8443
    ```

    Use `--target-policy-file /etc/kwdb-mcp/targets.json` for cross-host pairing, plaintext exceptions, private CA, or SQL client-certificate rules; see [Security](#security). For a dedicated trusted backend that approves targets itself, select `--target-authorization=delegated` explicitly; `--allowed-db-hosts` may then be omitted or used only to narrow policy.

- `--allowed-origins` is required to allow browser requests that send an `Origin`; pass exact origins, for example `--allowed-origins https://client.example.com`. Empty (default) rejects any request carrying `Origin`. Requests without `Origin` still need the Bearer token.
- The server derives the admin origin as HTTPS port `8080` on the SQL host when `--admin-base-url` is omitted. Use `--admin-base-url` for a different port/host or an explicitly approved plain HTTP admin endpoint. `query-slow-sql` is SQL-only and needs no admin configuration.

Parameters for HTTP/SSE:

- `-t` or `--transport`: Transport type, supports `stdio`, `sse`, `http`; default `stdio`.
- `-p` or `--port`: Listening port, default `8080`.
- `--host`: Bind address for HTTP/SSE, default `127.0.0.1`. Non-loopback binds require `--tls-cert`, `--tls-key`, and non-empty `--allowed-hosts`.
- `--auth-token-file`: Path to the Bearer token file (or `KWDB_MCP_AUTH_TOKEN_FILE` when omitted). Required for HTTP/SSE; the file needs at least 43 printable characters from a base64 32-byte token and permissions `0400`, `0600`, `0440`, or `0640`.
- `--allowed-hosts`: Comma-separated exact `Host` names or `host:port` entries accepted by the listener. Required (non-empty) for non-loopback listeners; loopback without it accepts `localhost` and loopback IPs. No wildcards.
- `--allowed-origins`: Comma-separated exact browser origins (`scheme://host[:port]`); empty rejects every request carrying `Origin`.
- `--tls-cert` / `--tls-key`: PEM certificate and private key for HTTPS; both must be supplied together. Required for non-loopback HTTP/SSE.
- `--target-mode`: `fixed` (default) or `request`.
- `--dsn-file`: Fixed PostgreSQL URI file (one line, regular restricted file), fixed mode only; mutually exclusive with a positional DSN.
- `--target-authorization`: Request mode only; `allowlist` (default) or `delegated`.
- `--allowed-db-hosts`: Comma-separated exact SQL/admin hosts or `host:port` entries; required non-empty for request + `allowlist`, optional/narrowing for `delegated`.
- `--target-policy-file`: Optional request-mode JSON policy file for SQL/admin pairing and TLS rules.
- `--admin-base-url`, `--admin-ca-file`, `--admin-credentials-file`, `--admin-use-db-credentials`: Fixed-mode admin target, CA, and credentials; see [Admin endpoint credentials and trust](#admin-endpoint-credentials-and-trust). `--admin-credentials-file` and `--admin-use-db-credentials` are mutually exclusive.
- `--rate-limit-rps`: Sustained `tools/call` rate limit per client key in requests per second, default `20`; `0` disables tool-call rate limiting (authentication remains required).
- `--rate-limit-burst`: Maximum `tools/call` burst per client key, default `40`; must be at least `1` when `--rate-limit-rps` is greater than `0`.
- `--allowed-db-hosts`, `--target-policy-file`, and request headers are not tool arguments: set targets only in trusted HTTP client configuration, never in prompts or model-supplied values.

#### SSE Mode (Deprecated)

> **Note**
>
> Standalone SSE is deprecated; use Streamable HTTP (`/mcp`) for new integrations. It remains available for legacy clients but uses the same network security requirements as HTTP.

- Start standalone SSE with Token, Host, and fixed or request target settings:

    ```shell
    ./bin/kwdb-mcp-server -t sse --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

- The SSE stream endpoint is `/sse`; the message endpoint is advertised as the relative path `/message` on the same scheme, host, and port (no `BASE_URL` setting is used). Clients must send `Authorization: Bearer <token>` on both the `/sse` GET and **every** `/message` POST. Target headers in request mode go on each `/message` POST; they are not inherited from the stream GET.
- For a non-loopback SSE listener, configure `--tls-cert` and `--tls-key` plus non-empty `--allowed-hosts` as for HTTP; plaintext non-loopback SSE is rejected.
- SSE is deprecated; do not build new integrations on it. Its tool calls share one rate-limit bucket because the standalone SSE path has no per-client HTTP key.
- Parameters: `-t` or `--transport`, `-p` or `--port`, `--host`, `--auth-token-file`, `--allowed-hosts`, `--allowed-origins`, `--tls-cert`, `--tls-key`, `--target-mode`, `--dsn-file`, `--target-authorization`, `--allowed-db-hosts`, `--target-policy-file`, `--admin-base-url`, `--admin-ca-file`, `--admin-credentials-file`, `--admin-use-db-credentials`, `--rate-limit-rps`, `--rate-limit-burst` have the same meaning as in HTTP mode. `username`, `password`, `hostname`, `port`, `database_name`, and `sslmode` refer to the fixed PostgreSQL URI.

---

## Integrate with LLM Agents

For details about how the KWDB MCP Server integerates with LLM Agents, see [Integrate with LLM Agents](./docs/integrate-llm-agent_en.md).

## Troubleshooting

For details about how to troubleshoot the KWDB MCP Server, see [Troubleshooting](./docs/troubleshooting_en.md).

## Documentation

For documentation about the KWDB MCP Server, see the [KWDB Documentation Website](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/development/connect-kaiwudb/kwdb-mcp-server/connect-kwdb-mcp-server.html).

## Future Enhancements

- [ ] **Query history**: implement query history functionality.
- [x] **Remote mode**: support connecting to the remote KWDB MCP Server.
- [x] **Improved optimization suggestions**: enhance query optimization recommendations.
- [ ] **Metrics resource**: aAdd database metrics.

## Contribution

Contributions are welcome! Please feel free to submit issues and pull requests.

## License

This project is licensed under the MIT License.

## Acknowledgements

- [mark3labs/mcp-go](https://github.com/mark3labs/mcp-go) - MCP Go server framework
- [lib/pq](https://github.com/lib/pq) - PostgreSQL Go driver

## Other

kwdb-mcp-server is indexed and certified by [MCP Review](https://mcphub.com/mcp-servers/kwdb/kwdb-mcp-server)
