---
title: Integrate with LLM Agents
id: integrate-llm-agent
---

# Integrate with LLM Agents

The KWDB MCP Server works with any LLM Agent that supports the MCP protocol. For a local agent, use stdio with a fixed database target. For remote or network access, use Streamable HTTP (`/mcp`). Standalone SSE (`/sse`) is deprecated and retained only for legacy clients.

> **Note**
>
> This document uses [Cline](https://cline.bot) as an example. Other MCP-compatible clients follow similar steps, though the configuration field names may differ. For details about MCP clients, see the [MCP Documentation Website](https://modelcontextprotocol.io/clients).

**Security prerequisites (HTTP/SSE)**

- Every HTTP/SSE request must include `Authorization: Bearer <token>`. Supply the token file with `--auth-token-file`, or set `KWDB_MCP_AUTH_TOKEN_FILE` when that flag is omitted.
- The token file must have permissions `0400`, `0600`, `0440`, or `0640` and contain one line of at least 43 printable characters (the base64 encoding of 32 random bytes). Generate one with `(umask 077; set -C; openssl rand -base64 32 > /run/secrets/mcp.token)` and run `chmod 0400 /run/secrets/mcp.token`.
- A non-loopback listener requires `--tls-cert`, `--tls-key`, and `--allowed-hosts`. Plain HTTP is accepted only on loopback addresses (`127.0.0.1`, `::1`). See [Security in the README](../README.md#security).

## Prerequisites

- Install Visual Studio Code.
- Install the Cline extension in Visual Studio Code.
- [Download](https://gitee.com/kwdb/kwdb-mcp-server/releases) and decompress the KWDB MCP Server package.
- Install and start KWDB, configure its authentication method, and create a database. For details, see the [KWDB Documentation Website](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/overview.html).
- Create a user with appropriate privileges on tables and databases. For details, see [Create Users](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/bare-metal/user-config-bare-metal.html).
- Prepare the files for the connection: a one-line PostgreSQL URI DSN file for fixed mode, a Bearer token file for HTTP/SSE, and, for non-loopback deployments, the server TLS certificate and private key.

## Configure KWDB MCP Server in Cline

### StdIO Mode (local, fixed target)

stdio supports only fixed target mode and does not use an HTTP token. Prefer `--dsn-file` instead of placing the connection string on the command line.

1. From the left sidebar of Visual Studio Code, click the Cline icon.
2. On the top navigation bar, click **MCP Servers**, select the **Installed** tab, and click **Configure MCP Servers** at the bottom.
3. Add and save the configuration. Example:

    ```json
    {
      "mcpServers": {
        "kwdb-server": {
          "command": "/absolute/path/to/kwdb-mcp-server",
          "args": [
            "-t",
            "stdio",
            "--dsn-file",
            "/path/to/kwdb.dsn"
          ],
          "disabled": false,
          "autoApprove": []
        }
      }
    }
    ```

    - `command`: path to the `kwdb-mcp-server` executable.
    - `args`: arguments passed to `command`. `--dsn-file` points to a restricted file containing one PostgreSQL URI; `--target-mode=fixed` is the default and may be omitted.
    - If you call `query-metrics`, add `--admin-credentials-file /path/to/admin.json` or explicitly add `--admin-use-db-credentials` (which allows reusing the fixed SQL credentials only for the bound HTTPS admin origin). Add `--admin-base-url` and `--admin-ca-file` as needed. Without either the server starts, but `query-metrics` returns a missing-credentials error and sends no anonymous HTTPS request.
    - A positional connection string is still accepted but exposes secrets on the command line and is not recommended. stdio rejects `--target-mode=request` and network-only options such as `--auth-token-file`, TLS, and Host/Origin settings.

4. Select the **Installed** tab and click **Restart** next to KWDB MCP Server, or click **Restart Server** at the bottom.

> **Note**
>
> stdio cannot use request mode and does not need `X-Database-URI` or `X-Admin-Base-URL`. To select database targets per request, use HTTP request mode below.

### HTTP Mode (recommended for network access)

1. Start the server. The following loopback fixed-mode example uses plain HTTP (allowed only on loopback) with a required Bearer token:

    ```bash
    ./kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    For `query-metrics`, add `--admin-credentials-file /run/secrets/admin.json` or `--admin-use-db-credentials`, plus `--admin-base-url` / `--admin-ca-file` as needed. `query-slow-sql` is SQL-only and needs no admin configuration.

    A non-loopback deployment must configure TLS and exact `--allowed-hosts`, for example:

    ```bash
    ./kwdb-mcp-server -t http --host 0.0.0.0 -p 8443 \
      --tls-cert /etc/kwdb-mcp/server.crt --tls-key /run/secrets/server.key \
      --allowed-hosts mcp.example.com \
      --auth-token-file /run/secrets/mcp.token \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    A non-loopback listener without TLS or without `--allowed-hosts` refuses to start. Clients must use `https://mcp.example.com:8443/mcp` and trust the server certificate.

2. Add the connection in Cline. The client must send the token in an HTTP header, never in the URL or tool arguments:

    ```json
    {
      "mcpServers": {
        "kwdb-server-http": {
          "url": "http://127.0.0.1:8080/mcp",
          "headers": {
            "Authorization": "Bearer <mcp-token>"
          },
          "disabled": false,
          "autoApprove": []
        }
      }
    }
    ```

    - `url`: Streamable HTTP endpoint. For a remote deployment, use the corresponding `https://` URL and trust the server certificate.
    - `headers.Authorization`: `Bearer <token>` loaded from a secret store. Other clients may name this field differently (for example `requestHeaders`); follow your client's documentation. Do not commit the token to source control or include it in model messages.
    - If the client sends an `Origin` header, list that exact origin at startup with `--allowed-origins`, for example `--allowed-origins https://client.example.com`. When `--allowed-origins` is empty, every request carrying `Origin` is rejected; requests without `Origin` must still authenticate.

3. Select the **Installed** tab and click **Restart** next to KWDB MCP Server, or click **Restart Server** at the bottom.

#### Request Mode (per-request database target)

Request mode accepts no startup DSN. It is intended for trusted callers that supply the target in each HTTP request. Start it with the default `allowlist` authorization:

```bash
./kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
  --auth-token-file /run/secrets/mcp.token \
  --allowed-hosts localhost,127.0.0.1 \
  --target-mode request --target-authorization allowlist \
  --allowed-db-hosts db.example.com:26257,ops.example.com:8443
```

- Every SQL tool request must include `Authorization` and `X-Database-URI`; `query-slow-sql` uses only that SQL target and never calls admin.
- `query-metrics` uses that request's `X-Database-URI` and may also use `X-Admin-Base-URL`. If the admin URL is omitted, it is derived as HTTPS port `8080` on the request's SQL host and must still satisfy the target policy. If an HTTPS admin target needs Basic credentials and the request DSN has none, only the metrics call fails; there is no fallback to other credentials.
- Target headers must be set by the trusted client or SDK at the HTTP transport layer, never as tool arguments, `_meta`, URL query parameters, or model-generated values. Missing, duplicate, conflicting, or invalid target headers fail closed.
- `allowlist` authorization requires a non-empty `--allowed-db-hosts`; a missing list does not fall back to another mode. Only a dedicated trusted backend that approves targets itself should explicitly select `--target-authorization=delegated`. It may omit `--allowed-db-hosts`, or use it only to narrow policy. Delegated authorization is not end-user authentication; do not give that token to browsers or ordinary users.
- Cross-host pairing, plaintext exceptions, private CAs, or SQL client-certificate rules require `--target-policy-file`. In request mode, omitting `sslmode` means `verify-full`; `disable` must be explicitly allowed by the matching rule, and `require` / `verify-ca` are rejected. See [Security in the README](../README.md#security).

A generic HTTP request illustrates where the client sends the auth and target headers (the MCP protocol headers are managed by the matching SDK):

```http
Authorization: Bearer <token>
X-Database-URI: postgresql://<user>:<password>@db.example.com:26257/<database>?sslmode=verify-full
X-Admin-Base-URL: https://ops.example.com:8443
```

Fixed mode sends only the first header. Request mode sends the second and third headers as needed for each operation. Never put tokens or connection strings in model conversations.

### SSE Mode (deprecated)

> **Note**
>
> Standalone SSE is deprecated; new integrations should use Streamable HTTP (`/mcp`). SSE remains available for legacy clients but requires a token and the same TLS/Host/Origin protections as HTTP.

1. Start standalone SSE (loopback example):

    ```bash
    ./kwdb-mcp-server -t sse --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    A non-loopback SSE listener requires `--tls-cert`, `--tls-key`, and non-empty `--allowed-hosts`; plaintext non-loopback SSE is rejected.

2. Configure the SSE endpoint and auth header in Cline:

    ```json
    {
      "mcpServers": {
        "kwdb-server-sse": {
          "url": "http://127.0.0.1:8080/sse",
          "headers": {
            "Authorization": "Bearer <mcp-token>"
          },
          "disabled": false,
          "autoApprove": []
        }
      }
    }
    ```

    - The stream endpoint is `/sse`. The message endpoint is advertised as the same-origin relative path `/message` (no `BASE_URL` setting is used). Clients must send `Authorization: Bearer <token>` on the `/sse` GET and on every `/message` POST.
    - In request mode, `X-Database-URI` (and optional `X-Admin-Base-URL` for `query-metrics`) must be sent on each `/message` POST; it is not inherited from the stream GET.
    - Standalone SSE tool calls are rate-limited by direct peer IP. Use HTTP mode for new integrations.

## Verification

The following example uses a synthetic `events` table with a `status` column to verify the tool call. Use only test data and test credentials.

In Cline, enter a question such as: "How many events have status warning or error?" The model generates a read-only SQL statement similar to:

```sql
SELECT COUNT(*) AS abnormal_event_count FROM events WHERE status IN ('warning', 'error') LIMIT 20;
```

On success, Cline displays the result returned by the KWDB MCP Server `read-query` tool and the configured LLM summarizes it. If you receive HTTP `401`, check the `Authorization` header and token file. If you receive HTTP `403`, check the request `Host` against `--allowed-hosts`, `Origin` against `--allowed-origins`, and the target policy. See [Troubleshooting](./troubleshooting_en.md) for more help.
