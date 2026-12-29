---
title: 集成 LLM Agent
id: integrate-llm-agent
---

# 集成 LLM Agent

KWDB MCP Server 可与任何支持 MCP 协议的 LLM Agent 配合使用。本地 Agent 建议通过 stdio 连接固定数据库；远程或网络访问建议使用 Streamable HTTP（`/mcp`）。独立 SSE（`/sse`）已弃用，仅用于旧客户端。

> **说明**
>
> 本节以 [Cline](https://cline.bot) 为例，其他兼容 MCP 的 LLM Agent 步骤类似。不同客户端的配置字段名称可能不同。有关支持 MCP 协议的客户端，参见 [MCP 官方文档](https://modelcontextprotocol.io/clients)。

**安全前提（HTTP/SSE）**

- HTTP/SSE 的每个请求都必须携带 `Authorization: Bearer <token>`；Token 文件使用 `--auth-token-file` 指定，或通过环境变量 `KWDB_MCP_AUTH_TOKEN_FILE` 提供。
- Token 文件只允许 `0400`、`0600`、`0440` 或 `0640` 权限，内容为至少 43 个可打印字符的单行值（32 个随机字节的 base64 编码）。可用 `(umask 077; set -C; openssl rand -base64 32 > /run/secrets/mcp.token)` 生成，再执行 `chmod 0400 /run/secrets/mcp.token`。
- 非回环监听必须配置 `--tls-cert`、`--tls-key` 和 `--allowed-hosts`；只有回环地址（`127.0.0.1`、`::1`）可以使用明文 HTTP。详情见 [README 的安全性章节](../README_zh.md#安全性)。

## 前提条件

- 已安装 Visual Studio Code。
- 已在 Visual Studio Code 中安装 Cline 插件。
- 已[下载](https://gitee.com/kwdb/kwdb-mcp-server/releases)并解压缩 KWDB MCP Server 安装包。
- 已安装并运行 KWDB 数据库、配置数据库认证方式并创建数据库。有关详细信息，参见 [KWDB 文档官网](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/overview.html)。
- 已创建具有表级别及以上操作权限的用户。有关详细信息，参见[创建用户](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/bare-metal/user-config-bare-metal.html)。
- 已准备连接所需的文件：固定模式需要一行 PostgreSQL URI 的 DSN 文件；HTTP/SSE 还需要 Bearer Token 文件；非回环部署还需要服务端 TLS 证书和私钥。

## 配置 Cline 连接 KWDB MCP Server

### 标准 I/O 模式（本地，固定目标）

stdio 只能使用固定目标模式，不需要 HTTP Token。推荐使用 `--dsn-file` 代替把连接串放在命令行参数中。

1. 在 Visual Studio Code 右侧边栏单击 Cline 图标。
2. 在 Cline 顶部导航栏单击 **MCP Servers** 图标，选择 **Installed** 页签，然后单击页面底部的 **Configure MCP Servers**。
3. 在打开的文件中添加并保存配置。示例：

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

    - `command`：`kwdb-mcp-server` 可执行文件路径。
    - `args`：传给 `command` 的参数。`--dsn-file` 指向一行 PostgreSQL URI 的受限文件；`--target-mode=fixed` 是默认值，可以省略。
    - 如需调用 `query-metrics`，在固定模式下追加 `--admin-credentials-file /path/to/admin.json`，或显式追加 `--admin-use-db-credentials`（仅允许固定 SQL 凭据复用于绑定的 HTTPS admin）。按需追加 `--admin-base-url`、`--admin-ca-file`。两者都不配置时，服务可启动，但 `query-metrics` 会返回缺少凭据错误，不会发送匿名 HTTPS 请求。
    - 位置参数仍可传入连接串，但会暴露在进程命令行中，不推荐。stdio 不接受 `--target-mode=request`，也不接受 `--auth-token-file`、TLS、Host/Origin 等网络选项。

4. 选择 **Installed** 页签，单击 KWDB MCP Server 旁边的重启按钮，或单击页面底部的 **Restart Server**。

> **说明**
>
> stdio 不能使用请求模式，也不需要 `X-Database-URI` / `X-Admin-Base-URL`。如果希望由客户端按请求选择数据库目标，请使用 HTTP 模式的请求模式（见下文）。

### HTTP 模式（推荐，网络访问）

1. 启动服务端。下面是回环地址上的固定模式示例（只有回环地址允许明文 HTTP，且仍必须配置 Token）：

    ```bash
    ./kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    需要 `query-metrics` 时，追加 `--admin-credentials-file /run/secrets/admin.json` 或 `--admin-use-db-credentials`；需要非默认 admin 地址或私有 CA 时追加 `--admin-base-url`、`--admin-ca-file`。`query-slow-sql` 只走 SQL，不需要 admin 配置。

    非回环部署必须同时提供 TLS 与精确的 `--allowed-hosts`，例如：

    ```bash
    ./kwdb-mcp-server -t http --host 0.0.0.0 -p 8443 \
      --tls-cert /etc/kwdb-mcp/server.crt --tls-key /run/secrets/server.key \
      --allowed-hosts mcp.example.com \
      --auth-token-file /run/secrets/mcp.token \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    非回环监听缺少 TLS 或 `--allowed-hosts` 会拒绝启动。客户端应使用 `https://mcp.example.com:8443/mcp` 并信任服务端证书。

2. 在 Cline 中添加连接配置。客户端必须把 Token 放在 HTTP 请求头中，不要放进 URL 或工具参数：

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

    - `url`：Streamable HTTP 端点；远程部署改为对应的 `https://` 地址。客户端必须信任服务端证书。
    - `headers.Authorization`：从密钥存储读取的 `Bearer <token>`。不同客户端字段名可能是 `headers`、`requestHeaders` 等，请按客户端文档配置；不要把 Token 提交到版本库或消息内容中。
    - 若客户端发送 `Origin` 请求头，启动服务端时必须用 `--allowed-origins` 精确列出该来源（例如 `--allowed-origins https://client.example.com`）。`--allowed-origins` 为空时，所有携带 `Origin` 的请求都会被拒绝；不带 `Origin` 的请求仍必须认证。

3. 选择 **Installed** 页签，单击 KWDB MCP Server 旁边的重启按钮，或单击页面底部的 **Restart Server**。

#### 请求模式（按请求选择数据库目标）

请求模式不接受启动 DSN，适用于可信调用程序在每次 HTTP 请求中提供目标的场景。启动示例（默认 `allowlist` 授权）：

```bash
./kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
  --auth-token-file /run/secrets/mcp.token \
  --allowed-hosts localhost,127.0.0.1 \
  --target-mode request --target-authorization allowlist \
  --allowed-db-hosts db.example.com:26257,ops.example.com:8443
```

- 每个 SQL 工具请求都要携带 `Authorization` 和 `X-Database-URI`；`query-slow-sql` 只使用该 SQL 目标，不调用 admin。
- `query-metrics` 使用本次请求的 `X-Database-URI`，可另带 `X-Admin-Base-URL`；省略时按本次 SQL 主机推导 HTTPS 端口 `8080`，推导结果同样要满足目标策略。若本次 admin 为 HTTPS 但请求 DSN 中没有账号密码，只有指标调用失败，不会回退到其他凭据。
- 目标头必须由可信客户端或 SDK 在 HTTP 发送层设置，不能作为工具参数、`_meta`、URL 查询参数，也不能由模型生成。缺失、重复、冲突或非法的目标头会失败关闭。
- `allowlist` 授权要求非空 `--allowed-db-hosts`，无法启动时不会自动切换到其他模式。只有自行审批目标的专用可信后台才显式选择 `--target-authorization=delegated`；此时可省略 `--allowed-db-hosts`，或仅用它进一步收窄策略。委托授权不是终端用户认证，不要把 Token 发给浏览器或普通用户。
- 跨主机配对、明文例外、私有 CA 或 SQL 客户端证书规则需配置 `--target-policy-file`；动态模式 `sslmode` 省略时为 `verify-full`，`disable` 必须由对应规则显式允许，`require` 与 `verify-ca` 被拒绝。详见 [README 的安全性章节](../README_zh.md#安全性)。

下面的通用 HTTP 请求示意了客户端应如何在发送层设置认证头和目标头（MCP 协议头由对应 SDK 负责）：

```http
Authorization: Bearer <token>
X-Database-URI: postgresql://<user>:<password>@db.example.com:26257/<database>?sslmode=verify-full
X-Admin-Base-URL: https://ops.example.com:8443
```

固定模式只发送第一行；请求模式按操作需要发送第二、三行。不要把 Token 或连接串写进模型对话。

### SSE 模式（即将弃用）

> **注意**
>
> 独立 SSE 已弃用，新集成请使用 Streamable HTTP 的 `/mcp`。SSE 仍为旧客户端保留，但必须使用 Token，并满足与 HTTP 相同的 TLS/Host/Origin 要求。

1. 启动独立 SSE（回环地址示例）：

    ```bash
    ./kwdb-mcp-server -t sse --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    非回环 SSE 必须配置 `--tls-cert`、`--tls-key` 与非空 `--allowed-hosts`；明文非回环监听会被拒绝。

2. 在 Cline 中配置 SSE 端点与认证头：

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

    - 流端点为 `/sse`，消息端点为同源的相对路径 `/message`（不再使用 `BASE_URL` 配置）。客户端必须在 `/sse` 的 GET 和每个 `/message` POST 上发送 `Authorization: Bearer <token>`。
    - 请求模式下，`X-Database-URI`（以及 `query-metrics` 可选的 `X-Admin-Base-URL`）必须放在每个 `/message` POST 上，不能依赖从建立流的 GET 继承。
    - SSE 工具调用按直接对端 IP 限流；新项目请改用 HTTP 模式。

## 验证

以下示例使用一个合成的 `events` 表（含 `status` 列）来验证工具调用。请只使用测试数据和测试凭据。

在 Cline 中输入问题：“有多少条状态为 warning 或 error 的事件？”模型会生成类似下面的只读 SQL：

```sql
SELECT COUNT(*) AS abnormal_event_count FROM events WHERE status IN ('warning', 'error') LIMIT 20;
```

调用成功后，Cline 会显示 KWDB MCP Server 的 `read-query` 返回结果，并由已配置的 LLM 汇总答案。若收到 HTTP `401`，检查 `Authorization` 头和 Token 文件；若收到 HTTP `403`，检查请求的 `Host`（与 `--allowed-hosts` 匹配）、`Origin`（与 `--allowed-origins` 匹配）及目标策略。更多排障见[故障排查](./troubleshooting.md)。
