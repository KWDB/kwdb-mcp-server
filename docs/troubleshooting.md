---
title: 故障排查
id: troubleshooting
---

# 故障排查

## 启动失败或无法监听

- **缺少 Token**：HTTP/SSE 必须配置 `--auth-token-file`，或在未指定该参数时设置 `KWDB_MCP_AUTH_TOKEN_FILE`。显式传入空值或无效文件不会回退到环境变量。
- **Token 文件被拒绝**：确认它是普通文件，内容为一行至少 43 个可打印字符的 Token（32 个随机字节的 base64 编码，例如用 `(umask 077; set -C; openssl rand -base64 32 > /run/secrets/mcp.token)` 生成）。文件权限只允许 `0400`、`0600`、`0440` 或 `0640`，其他权限会被拒绝启动。
- **非回环地址被拒绝**：`--host 0.0.0.0`、`::`、主机名或通配接口都不是可证明的回环地址，必须同时提供 `--tls-cert`、`--tls-key` 和非空 `--allowed-hosts`。只有 `127.0.0.1`/`::1`（`127.0.0.0/8` 或 `::1`）等回环绑定可以使用明文 HTTP。
- **TLS 配置错误**：`--tls-cert` 与 `--tls-key` 必须成对提供 PEM 证书和私钥；只提供一个会拒绝启动。TLS 对 HTTP 和独立 SSE 均生效。
- **选项组合被拒绝**：`stdio` 只支持固定模式，不能使用 `--target-mode=request`，也不能设置 `--auth-token-file`、TLS、Host/Origin 等网络选项。`--target-mode=request` 不能配合启动 DSN、默认 admin 地址或固定模式的 admin 凭据/复用标志。固定模式不能配置 `--target-authorization` 或 `--target-policy-file`。
- **数据库 URI 文件错误**：`--dsn-file` 与位置参数 DSN 只能二选一；DSN 文件必须是单行、非空、普通且受限的文件。推荐用文件而不是命令行传递连接串。

## HTTP 401 / 403 / 400

| 现象 | 排查方向 |
|---|---|
| HTTP `401`，响应头含 `WWW-Authenticate: Bearer` | 缺少或无效的 `Authorization`。每个 `/mcp` 请求、`/sse` 的 GET 以及每个 `/message` POST 都必须携带且只携带一个 `Authorization: Bearer <token>`。Token 不要放在 URL、工具参数或消息中。Token 文件更新后需要重启监听才能生效。 |
| HTTP `403`，Host 被拒绝 | 服务端会校验入站 `Host`。非回环监听必须配置 `--allowed-hosts`，条目与客户端发送的 `Host`（含端口，如适用）精确匹配，不支持通配符或 URL scheme。回环监听未配置 `--allowed-hosts` 时只接受 `localhost` 和回环 IP。 |
| HTTP `403`，Origin 被拒绝 | `--allowed-origins` 是精确的 `scheme://host[:port]` 列表；列表为空时所有携带 `Origin` 的请求都会被拒绝。不要把 Origin 与数据库目标名单或 `--allowed-hosts` 混淆。CORS 预检不会绕过认证，实际请求仍需 Bearer Token。 |
| HTTP `403`，目标被策略拒绝 | 请求模式的目标未通过 `--allowed-db-hosts` 或 `--target-policy-file` 校验。检查 SQL 主机:端口和 admin origin 是否都在批准范围内；跨主机、明文 admin、私有 CA 或客户端证书需要明确策略规则。委托模式下的名单只能进一步收窄，不能放宽已有约束。 |
| HTTP `400`，目标头非法或模式冲突 | 固定模式收到 `X-Database-URI` 或 `X-Admin-Base-URL`（包括空值）会拒绝；请求模式缺少、重复、冲突或非法的目标头也会拒绝。不要在固定模式发送动态目标头，不要混合两套模式；把目标头放在可信 HTTP 客户端配置中，不要作为工具参数或模型输出。 |
| HTTP `413` / `415` / 入口 `429` | 请求体超过 4 MiB、`POST` 不是 `application/json`，或入口并发/请求上限触发。入口 HTTP `429` 与工具限流的 JSON-RPC `4290` 不是同一个错误；按响应的 `Retry-After` 处理并检查客户端请求体。 |

## 数据库连接失败或目标错误

- 检查数据库地址、端口、用户名、密码、数据库名和网络可达性，并确认数据库用户具有足够权限。
- **固定模式**：`read-query`、`write-query`、读取数据库的资源/提示词和 `query-slow-sql` 使用固定 SQL 目标；`query-metrics` 使用固定 admin 目标。不要在固定模式发送 `X-Database-URI`；若客户端仍携带该头，固定模式会按模式冲突拒绝请求。
- **请求模式**：每次 SQL 调用都必须由可信客户端发送 `X-Database-URI`（完整 PostgreSQL URI）；资源/提示词若需要查库也使用同一请求的 DSN。`query-slow-sql` 只需要该 SQL 目标，不访问 admin。`query-metrics` 使用本次请求的 DSN，可另带 `X-Admin-Base-URL`。
- 请求模式下，`--target-authorization=allowlist`（默认）要求非空 `--allowed-db-hosts`，且 SQL 与 admin 目标都必须匹配。名单按字面主机/端口匹配，不解析 DNS；请同时用网络出口策略限制实际可达地址。
- 请求模式的动态 DSN 需要显式端口；IPv6 带端口时使用方括号。省略 `sslmode` 时服务端要求 `verify-full`；`require`、`verify-ca` 和重复/未知参数会被拒绝。`disable` 只有对应 `--target-policy-file` 规则设置 `allowInsecureSQL=true` 时才允许，不能通过关闭 TLS 校验规避。
- 固定模式 DSN 支持 `disable`、`require`、`verify-ca`、`verify-full`；`allow`、`prefer` 不是驱动支持的值。生产环境优先使用 `verify-full` 并部署相应信任根。
- 目标被拒绝时错误信息只应包含必要的目标信息，不会回显数据库密码或完整连接串；检查服务端日志时也不要记录原始 DSN。
- 检查是否有其他进程占用监听端口，或客户端配置中的服务地址是否指向了正确的协议/端口。

## 指标查询（query-metrics）与 admin 端点

- **已知兼容性限制（本次升级前已存在）**：`query-metrics` 依赖企业版 KaiwuDB 的 `POST /restapi/ts/query`。仅提供 `POST /ts/query` 的开源 KWDB 暂不支持此工具。MCP 不会自动切换路径，修改 `--admin-base-url` 也不能替换路径。普通 SQL 和慢 SQL 不受此限制。
- **SQL 可用但指标返回 `admin authentication failed`**：先确认数据库版本是否提供上述 REST 接口。HTTP 200 携带业务码 `-1` 可能来自通用 REST 认证处理，不能据此认定指标接口存在或密码错误。这不同于 MCP 入口的 401。仅当接口存在且要求认证时才配置可信 HTTPS 和对应凭据；明文 HTTP 不发送凭据。
- `query-metrics` 调用 admin `/restapi/ts/query`；`query-slow-sql` 只是对 `kwdb_internal.node_statement_statistics` 的 SQL SELECT，**不使用 admin 端点或 admin 凭据**，因此 admin 配置错误不会影响慢 SQL 查询。
- **固定模式 HTTPS admin 缺少凭据**：需要 `--admin-credentials-file` 或显式 `--admin-use-db-credentials` 之一；两者互斥。都不配置时服务仍可启动，但 `query-metrics` 会返回缺少凭据错误，不会发送匿名或回退的 HTTPS 请求。SQL 与慢 SQL 不受影响。
- **固定模式凭据文件格式错误**：文件必须是 UTF-8 JSON 对象，且只包含非空字符串字段 `username` 和 `password`；重复键、未知键、错误类型、空值或尾部内容都会被拒绝。错误信息不会回显文件内容。
- **固定模式 admin 地址/CA**：省略 `--admin-base-url` 时从固定 SQL 主机推导为 HTTPS 端口 `8080`；其他端口/主机必须显式配置 `--admin-base-url`。私有 CA 使用 `--admin-ca-file`（PEM 信任包，仅用于 admin HTTPS）；默认使用系统根证书。服务端不自动跟随 3xx 重定向，请直接配置最终地址。
- **固定模式明文 HTTP admin**：必须用 `--admin-base-url http://...` 显式指定最终地址，且不能同时配置 admin 凭据或 `--admin-use-db-credentials`；否则启动失败。不要对明文 admin 发送凭据。
- **请求模式 admin**：只使用当前请求 `X-Database-URI` 中的凭据（HTTPS admin）和可选的 `X-Admin-Base-URL`；绝不使用固定 admin 设置、启动凭据或其他请求的凭据。若本次 admin 需要 Basic 凭据但 DSN 没有，只有指标调用失败；如果 admin URL 是推导的，默认 HTTPS 端口 `8080` 仍必须通过目标策略。
- **admin 证书校验失败**：检查 admin URL 的主机名是否与证书匹配、证书是否过期，以及 `--admin-ca-file` 或策略中的 `adminCAFile` 是否为正确的 PEM 信任包。服务端不会跳过证书验证，也不会因失败而回退到其他 CA 或明文。
- **config 策略文件错误**：`--target-policy-file` 只用于请求模式；顶层必须是数组，每项必填精确 `sql`（`host:port`）与 `adminOrigins` 数组，未知字段/重复 `sql`/凭据字段会被拒绝。`sqlCertFile`、`sqlKeyFile`、`sqlUser` 必须同时出现；含客户端证书的策略只能有一条规则。启用 `allowPlainAdmin` 只允许规则列出的 HTTP origin；启用 `allowInsecureSQL` 只允许对应规则的 `sslmode=disable`。

## 工具调用被限流（4290）

- JSON-RPC 错误码 **`4290`**（消息 `rate limit exceeded: too many tool calls`）表示 `tools/call` 超过工具调用速率限制，不代表认证失败。缺 Token/无效 Token 会先返回 HTTP `401`，不会到达工具限流。
- 默认 `--rate-limit-rps 20`、`--rate-limit-burst 40`；只有 `tools/call` 受限，发现、资源、提示词等不受影响。`--rate-limit-rps 0` 只关闭工具调用限流，不会关闭认证和入口资源上限。
- Streamable HTTP 以直接对端 IP（`RemoteAddr`）为 key，**不信任** `X-Forwarded-For`、`X-Real-IP`。放在反向代理后，所有客户端共享代理的桶；应在网关按认证身份限流或调整服务端额度，不要在服务端内解析转发头。
- 独立 SSE 与 Streamable HTTP 都按直接对端 IP 限流。`stdio` 或无法获得客户端 IP 的调用共用一个桶。
- 收到 `4290` 不要自动重试写操作；根据业务降低调用频率、调高 `--rate-limit-rps`/`--rate-limit-burst`，或在网关侧按客户端身份限流。

## SSE 模式相关问题

| 问题 | 处理策略 |
|---|---|
| 连接被拒绝 | 确保 KWDB MCP Server 正常运行并监听指定地址；确认客户端使用正确的 scheme（非回环使用 HTTPS，回环明文为 `http`）、主机和端口。 |
| 客户端不知道消息地址或仍拼接 `BASE_URL` | 独立 SSE 的消息端点现在以相对路径 `/message` 宣告，与 `/sse` 同源；不要设置或依赖 `BASE_URL`。客户端应按服务端返回的相对路径向同一 origin 提交消息。 |
| 收到 `401` | `/sse` 的 GET 和**每个** `/message` POST 都需要 `Authorization: Bearer <token>`；请求模式下 `X-Database-URI` / `X-Admin-Base-URL` 也必须放在每个 `/message` POST 上，不能只在建立流的 GET 上发送。 |
| 非回环 SSE 启动失败 | 配置 `--tls-cert`、`--tls-key` 与非空 `--allowed-hosts`；明文非回环 SSE 会被拒绝。 |
| 浏览器 CORS/Origin 失败 | 精确配置 `--allowed-origins`，不要使用通配符；确认浏览器实际发送的 Origin 包含正确的 scheme、主机和端口。 |
| 频繁触发 `4290` | 同一代理后的请求共享直接对端 IP 的限额；降低并发、调整限额或迁移到 `/mcp`。 |

> SSE 已弃用。新集成请使用 Streamable HTTP `/mcp`；旧客户端若只能使用 SSE，请先确认它支持在 GET 与每个 POST 上自定义认证头及目标头。
