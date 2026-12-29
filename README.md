# KWDB MCP Server

**English** · [简体中文](README_zh.md) · [Releases](https://gitee.com/kwdb/kwdb-mcp-server/releases) · [Configuration](docs/configuration_en.md)

Use an MCP client to query KWDB, inspect databases and tables, write data, or monitor a cluster. Choose **stdio** for a local assistant or **Streamable HTTP** for a service. Connect to one database or let a trusted application select a database per request.

> **Upgrading from v3.x?** v4.0.0 requires authentication for HTTP and SSE, even on localhost. Update both your startup command and client before switching binaries. [Migration checklist](#upgrading-from-v3x).

## Quick start

### 1. Download and extract

Choose a package from [Gitee Releases](https://gitee.com/kwdb/kwdb-mcp-server/releases). You do not need Go or a separate PostgreSQL driver to run a release binary.

| Platform | Filename after `kwdb-mcp-server-v4.0.0-` |
|---|---|
| Linux x86-64 / ARM64 | `linux-amd64.tar.gz` / `linux-arm64.tar.gz` |
| macOS Apple Silicon / Intel | `darwin-arm64.tar.gz` / `darwin-amd64.tar.gz` |
| Windows x86-64 | `windows-amd64.zip` |

Compare the archive digest with `SHA256SUMS.txt` on the release page before extracting. For Linux x86-64 use the following commands. On macOS substitute `shasum -a 256` and the matching archive name.

```sh
sha256sum kwdb-mcp-server-v4.0.0-linux-amd64.tar.gz
tar -xzf kwdb-mcp-server-v4.0.0-linux-amd64.tar.gz
cd kwdb-mcp-server-v4.0.0-linux-amd64
./kwdb-mcp-server --version
```

Windows PowerShell:

```powershell
Get-FileHash .\kwdb-mcp-server-v4.0.0-windows-amd64.zip -Algorithm SHA256
Expand-Archive .\kwdb-mcp-server-v4.0.0-windows-amd64.zip -DestinationPath .
cd .\kwdb-mcp-server-v4.0.0-windows-amd64
.\kwdb-mcp-server.exe --version
```

Expected: `KWDB MCP Server v4.0.0`. The examples run from the extracted directory. For a source build, use `./bin/kwdb-mcp-server` instead. File permissions below assume Linux or macOS. Restricted file checks have not been verified on native Windows; use Linux for network deployments.

### 2. Configure a fixed database

Create a private directory and a one-line `kwdb.dsn` file. Edit the example URI with your host, database and authentication details using an editor or secret manager. Percent-encode special characters in URI components.

```sh
cfg="$HOME/.config/kwdb-mcp"
mkdir -p "$cfg" && chmod 700 "$cfg"
(umask 077; set -C; printf '%s\n' 'postgresql://reader@db.example.com:26257/defaultdb?sslmode=verify-full' > "$cfg/kwdb.dsn")
```

For private CAs or client certificates, set `sslrootcert`, `sslcert` and `sslkey` in the fixed URI as needed. Keep passwords out of prompts, command history and Git.

### 3. Choose a transport

**Local assistant (stdio)**: the MCP client starts a subprocess. Replace both absolute paths in this example. The server waits for protocol messages, not interactive SQL.

```json
{
  "mcpServers": {
    "kwdb": {
      "command": "/absolute/path/to/kwdb-mcp-server",
      "args": ["-t", "stdio", "--dsn-file", "/absolute/path/to/kwdb.dsn"]
    }
  }
}
```

**Local HTTP service**: generate a separate token on first use. The command refuses to overwrite an existing file; reuse the existing token or coordinate rotation.

```sh
cfg="$HOME/.config/kwdb-mcp"
(umask 077; set -C; openssl rand -base64 32 > "$cfg/mcp.token")
./kwdb-mcp-server -t http --auth-token-file "$cfg/mcp.token" --dsn-file "$cfg/kwdb.dsn"
```

Connect to `http://127.0.0.1:8080/mcp`. Configure `Authorization: Bearer <token file contents>` in the client's secret settings for every MCP request. List tools, then run `SELECT 1` with `read-query`. See [client setup](docs/integrate-llm-agent_en.md).

## Upgrading from v3.x

| Existing use | Change for v4.0.0 |
|---|---|
| Single database over stdio | Keep the positional DSN or switch to `--dsn-file`, not both. |
| HTTP / SSE, including localhost | Set `--auth-token-file` or the `KWDB_MCP_AUTH_TOKEN_FILE` path. Authenticate discovery, initialization and calls. |
| Non-loopback listener | Set `--tls-cert`, `--tls-key` and `--allowed-hosts`. List exact browser origins with `--allowed-origins`. |
| No database at startup | Select `--target-mode=request` and an authorization policy below. Fixed mode rejects target headers, including empty ones. |
| HTTPS metrics | Configure CA trust. Fixed mode also needs either `--admin-credentials-file` or explicit `--admin-use-db-credentials`. |
| Legacy standalone SSE | Authenticate both GET `/sse` and every POST `/message`. Message URLs are relative. Prefer `/mcp`. |

## Deployment modes

| Use case | Startup settings | Who selects the database? |
|---|---|---|
| Local assistant or fixed service | `--target-mode=fixed` (default) | Operator supplies one DSN |
| Known set of hosts | `--target-mode=request`, default `--target-authorization=allowlist` | Client selects from nonempty `--allowed-db-hosts` |
| Trusted backend managing data sources | `--target-mode=request --target-authorization=delegated` | Backend approves users and destinations; no initial inventory required |

Request mode is HTTP/SSE only. Do not configure a startup DSN or default admin credentials. Example:

```sh
./kwdb-mcp-server -t http --auth-token-file "$HOME/.config/kwdb-mcp/mcp.token" \
  --target-mode=request --allowed-db-hosts db.example.com:26257,db.example.com:8080
```

Discovery requires no database headers. Send `X-Database-URI` on each database operation and optionally `X-Admin-Base-URL` for metrics. Dynamic SQL defaults to `verify-full` and requires an explicit port. See [target policy examples](docs/configuration_en.md#target-policy-examples) for cross-host pairing, plaintext exceptions and dedicated mTLS.

## MCP capabilities and compatibility

| Tool | Purpose and limits |
|---|---|
| `read-query` | Run SQL queries. Simple SELECT statements without a limit get `LIMIT 20`. |
| `write-query` | Execute DML and DDL within the database account's privileges. |
| `query-slow-sql` | Read SQL statistics without the admin API. |
| `query-metrics` | Query 32 predefined metrics using KaiwuDB `POST /restapi/ts/query`. |

Resources include `kwdb://product_info`, `kwdb://db_info/{database_name}` and `kwdb://table/{table_name}`. Prompts cover syntax, deployment, migration and operations. See [tool arguments, responses and prompts](docs/configuration_en.md).

| Tested deployment | SQL, product information and slow SQL | Metrics |
|---|---|---|
| Open-source KWDB without SQL certificates | Passed | Not supported on builds offering only `/ts/query` |
| KaiwuDB Enterprise with SQL mTLS | Passed | Passed with HTTPS, CA verification and admin authentication |

These are tested combinations, not guarantees for every release. Features depend on the database version, configuration and account privileges.

## Security

- **This release does not enforce read-only access.** Give reporting clients a least-privilege database account. A shared token is one service identity, not tenant isolation. Use `delegated` only with a dedicated backend identity, data source approval and network egress controls.
- Listens on `127.0.0.1` by default. Static Bearer authentication is not OAuth. Token file modes: `0400`, `0440`, `0600` or `0640`. Plain HTTP admin calls never send Basic credentials. SQL `sslmode=disable` sends no SQL password.
- Tool limits use the direct peer's `RemoteAddr`, not `X-Forwarded-For`. Defaults: `--rate-limit-rps 20`, `--rate-limit-burst 40`. Tool denial code: `4290`; entry concurrency limit: HTTP 429.

| Built-in limit | Default |
|---|---|
| Headers / request body / concurrent requests | 64 KiB / 4 MiB / 64 |
| Target pools / connections per pool | 16 / 4 |
| SQL execution / rows / data budget | 30 seconds / 10,000 rows / 8 MiB |
| Admin request / response | 30 seconds / 4 MiB |

## Protocol and architecture

Supports [MCP 2026-07-28](https://modelcontextprotocol.io/specification/2026-07-28) and legacy `initialize` clients. Modern `/mcp` requests carry `_meta` and protocol headers without a session. Older clients negotiate the protocol on the same endpoint.

Network traffic passes Host, Origin and Bearer checks before target resolution. Stdio uses a fixed target. Both dispatch to tools, resources and prompts. SQL handles queries and metadata; only metrics use the admin REST API.

## Building and contributing

Use Go 1.25.5 or later. Dependencies are vendored. No live database is needed to compile. From the repository root:

```sh
go build -mod=vendor -trimpath -o bin/kwdb-mcp-server ./cmd/kwdb-mcp-server
./bin/kwdb-mcp-server --version
go test -mod=vendor ./cmd/... ./pkg/...
```

Alternatively use `make build` and `make test`. Maintainers can run `make release` from a clean Git commit to produce five archives and `SHA256SUMS.txt` under `bin/v4.0.0/`. This does not create a tag or publish anything.

[Troubleshooting](docs/troubleshooting_en.md) · [KWDB documentation](https://www.kaiwudb.com/kaiwudb_docs/) · [Repository](https://gitee.com/kwdb/kwdb-mcp-server)

Issues and pull requests are welcome. Report suspected security issues privately to the maintainers first. Do not post credentials, connection strings or reproduction details in public issues.

Licensed under the [MIT License](LICENSE). Thanks to [mcp-go](https://github.com/mark3labs/mcp-go) and [lib/pq](https://github.com/lib/pq).
