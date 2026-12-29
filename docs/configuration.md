# 配置与 MCP 能力参考

[返回中文首页](../README_zh.md) · [客户端集成](integrate-llm-agent.md) · [故障排查](troubleshooting.md)

## 安全性

### 认证（`--auth-token-file`）

- HTTP 与 SSE 的每个请求都必须携带 Bearer Token：`/mcp`、`/sse` 和 `/message` 都要求且只接受一个 `Authorization: Bearer <token>` 请求头。stdio 不使用 HTTP Token。缺少或无效 Token 返回 HTTP `401` 和 `WWW-Authenticate: Bearer`。
- 启动 HTTP/SSE 监听时使用 `--auth-token-file <路径>`；仅在未指定该参数时读取环境变量 `KWDB_MCP_AUTH_TOKEN_FILE`。显式指定的 `--auth-token-file` 必须指向可读的有效文件；显式空值或无效文件会被拒绝，不会回退到环境变量，也不会启动匿名服务。
- Token 文件必须是普通文件，内容为不少于 43 个可打印字符的单行字符串——即 32 个随机字节的 base64 编码（例如 `(umask 077; set -C; openssl rand -base64 32 > /run/secrets/mcp.token)`）。末尾换行会被忽略。文件权限只允许 `0400`、`0600`、`0440` 或 `0640`；其他权限拒绝启动。不要在日志或响应中输出 Token，也不要把它放进 URL、工具参数或模型提示词。
- 一个 Token 代表一个服务身份，不是终端用户身份。每个信任边界应使用独立 Token 和隔离实例；互不信任的租户不得共享实例或 Token。轮换时先写入新 Token 文件，再受控重启监听；旧会话随旧监听一起关闭。
- 仍可前置已认证的反向代理或 API 网关：由网关认证终端用户、删除不可信身份头、注入仅供后端使用的 Token；跨主机时网关到服务端同样使用 HTTPS。不能只凭回环地址、`Host`、`Origin`、转发头或会话 ID 放行。

### 监听 TLS、Host 与 Origin

- `--host` 默认 `127.0.0.1`。只有可证明为回环的监听地址（`127.0.0.0/8` 或 `::1`）可以使用明文 HTTP。任何非回环监听——包括 `0.0.0.0`、`::`、主机名或通配接口——必须同时配置 `--tls-cert`、`--tls-key` 和非空 `--allowed-hosts`，否则拒绝启动。TLS 参数对 HTTP 和独立 SSE 均生效，必须成对提供，且不会自动降级到 HTTP。
- `--allowed-hosts`：逗号分隔的精确 `Host` 或 `host:port` 条目（不支持通配符、URL scheme 或路径）。配置后只接受匹配的 `Host`。未配置时，回环监听只接受 `localhost` 和回环 IP 字面量；非回环监听无法启动。通过公网名称或反向代理访问时，列出客户端 `Host` 请求头实际发送的确切主机名（必要时含端口）。被拒绝的 `Host` 返回 HTTP `403`。
- `--allowed-origins`：逗号分隔的精确浏览器 Origin，格式为 `scheme://host[:port]`。携带 `Origin` 的请求必须精确匹配；列表为空时拒绝所有携带 `Origin` 的请求。批准的 Origin 会原样回显并设置 `Vary: Origin`，不会返回 `*`。CORS 预检只校验批准的 Origin、方法和允许的请求头，不执行 MCP，也不能绕过认证。没有 `Origin` 的实际请求仍必须认证。

### 目标模式与授权（`--target-mode`、`--target-authorization`）

- `--target-mode=fixed`（默认）需要且只需要一个启动数据库 URI：使用 `--dsn-file <路径>`（推荐；普通、受限文件，内容为一行 PostgreSQL URI），或将该 URI 作为唯一的位置参数。两者互斥。`read-query`、`write-query`、读取数据库的资源/提示词以及 `query-slow-sql` 使用固定 SQL 目标，`query-metrics` 使用固定 admin 目标。**固定模式不要发送 `X-Database-URI` 或 `X-Admin-Base-URL`**：即使发送空值也会被拒绝。
- `--target-mode=request` 不接受启动 DSN、默认 admin 地址、启动 admin 凭据或复用标志，且只能用于 HTTP/SSE（不能用于 stdio）。服务发现只需要认证后的协议头；SQL 工具和需要读库的资源/提示词每次请求都必须携带 `X-Database-URI`；`query-metrics` 使用本次请求的 `X-Database-URI`，可同时携带 `X-Admin-Base-URL`；`query-slow-sql` 只使用 SQL 目标，不调用 admin。两个目标头必须由可信调用程序配置在 HTTP 请求中，不能放进工具参数、模型提示词或 URL。缺失、空值、重复、冲突或非法的目标头一律失败关闭，不回退到启动值或上一次请求的值；目标也不会跨请求或跨 MCP 会话记忆。
- 请求模式授权：`--target-authorization=allowlist` 为默认值，要求非空 `--allowed-db-hosts`，缺少名单拒绝启动。`--target-authorization=delegated` 必须显式选择，仅用于自行完成数据源审批的专用可信后台；它可以在零数据源时启动并省略 `--allowed-db-hosts`。委托授权不是终端用户认证，也不会放宽 TLS、目标配对或网络出口约束；不要把该 Token 发给用户、浏览器、模型或通用连接器。`request` 与 stdio、启动 DSN、默认 admin 地址、默认 admin 凭据或凭据复用任一同时出现都会被拒绝；固定模式显式指定动态授权策略或 `--target-policy-file` 也会被拒绝。
- `--allowed-db-hosts`：逗号分隔的精确 SQL/admin 主机或 `host:port` 条目（例如 `db.example.com:26257,ops.example.com:8443,[::1]:26257`）。请求模式下客户端选择的每个 SQL 与 admin 目标都必须匹配；建议写明端口，IPv6 带端口时必须加方括号。在 `delegated` 模式下它是可选的，若配置只能进一步收窄策略。请求模式下空列表不再表示允许所有主机，`allowlist` 缺少它不能启动。匹配按字面进行，不解析 DNS，也不限制被允许主机名可解析到的 IP 地址；请结合网络出口控制。
- `--target-policy-file`（可选，仅请求模式）：JSON 数组规则。每条规则必填 `sql`（精确 `host:port`）和 `adminOrigins`（精确 admin origin 数组；空数组表示仅 SQL），可选 `sqlCAFile`、`adminCAFile`、`allowInsecureSQL`、`allowPlainAdmin`，以及 SQL 客户端证书字段 `sqlCertFile`、`sqlKeyFile`、`sqlUser`（三者必须同时提供）。凭据字段、通配符、重复 `sql` 键、未知字段和非法取值都会被拒绝。配置策略文件后，只接受列出的 SQL 目标及配对 admin origin（若同时设置 `--allowed-db-hosts`，只会进一步收窄）；不能仅因两个主机各自在白名单中就允许跨主机复用凭据。未配置策略文件时，请求模式只允许同一规范化主机的 SQL 与 HTTPS admin（各自获批端口可不同）；跨主机、明文 admin、目标专用信任根或 SQL 客户端证书必须有明确策略规则。`allowInsecureSQL=true` 只对对应规则允许 `sslmode=disable`，不会允许 `require` 或 `verify-ca`；`allowPlainAdmin=true` 只允许规则中显式列出的 HTTP admin origin。包含 SQL 客户端证书字段的策略必须只有一条规则，绑定一个 SQL 端点/用户，且不能同时设置 `allowInsecureSQL`。
- 请求模式 SQL TLS：省略 `sslmode` 时由服务端要求 `verify-full`；显式 `verify-full` 允许；`require` 与 `verify-ca` 被拒绝；`disable` 仅在对应目标设置 `allowInsecureSQL=true` 时允许。固定模式保留驱动的 `disable`、`require`、`verify-ca`、`verify-full`，推荐 `verify-full`；`allow`、`prefer` 不是支持的取值。不会自动降低 TLS 校验等级。

### Admin 端点凭据与信任

- `query-metrics` 通过 admin `/restapi/ts/query` 端点查询运行时指标；`query-slow-sql` 只是对 `kwdb_internal.node_statement_statistics` 的 SQL SELECT，不使用 admin 端点或 admin 凭据。
- 固定模式下，`--admin-base-url` 可显式设置最终 admin origin；省略时从固定 SQL 主机推导为 HTTPS 端口 `8080`。明文 HTTP admin 必须通过 `--admin-base-url` 显式指定，且不得配置 admin 凭据。`--admin-ca-file` 是只用于 admin HTTPS 的 PEM 信任包，默认使用系统信任库。不会自动跟随 3xx 重定向，请直接配置最终地址。
- 固定模式 HTTPS admin 需要以下二者之一：`--admin-credentials-file`（独立巡检凭据）或显式 `--admin-use-db-credentials`（仅将固定 SQL 凭据复用于绑定的 HTTPS admin origin）。两者互斥。两者都不配置时服务仍可启动，但 `query-metrics` 返回缺少凭据的错误，不会发送匿名或回退的 HTTPS 请求；SQL 工具和 `query-slow-sql` 不受影响。明文 HTTP admin 与凭据/复用配置同时出现时启动失败。
- Admin 凭据文件为 UTF-8 JSON 对象，必须且只能包含 `username` 和 `password` 两个非空字符串字段；重复键、未知键、错误类型、空值及尾部多余内容都会被拒绝。请限制为只有服务端进程可读。
- 请求模式下，`query-metrics` 只使用当前请求 `X-Database-URI` 中的凭据（当 admin 为 HTTPS），并可携带 `X-Admin-Base-URL`；绝不读取固定 admin 设置、启动凭据或其他请求的目标。若本次 admin 需要 Basic 凭据但请求 DSN 中没有，只有指标调用失败，没有回退。

### 工具调用限流（`--rate-limit-rps`、`--rate-limit-burst`）

- 仅对 `tools/call` 请求限流；服务发现、资源、提示词及其他 MCP 方法不受这两个参数影响。被拒绝的调用返回 JSON-RPC 错误，且不会执行工具处理器。
- 默认值为 `--rate-limit-rps 20`（每个 key 的持续请求速率，单位：请求/秒）和 `--rate-limit-burst 40`（令牌桶容量）。`--rate-limit-rps 0` 关闭工具调用限流（认证与资源上限仍生效）。RPS 必须为有限非负数；RPS 大于 0 时 burst 必须至少为 1。非法取值在启动时被拒绝。
- 限流按 key 分别计数。Streamable HTTP 与独立 SSE 使用连接的直接对端 IP（`RemoteAddr`）作为 key，**不信任** `X-Forwarded-For` 和 `X-Real-IP`。stdio 或无法获取客户端 IP 的请求共用一个桶。
- **反向代理注意事项：** 部署在网关或反向代理之后时，直接对端通常是代理本身，因此所有客户端会共享代理 IP 对应的桶。建议在网关侧按已认证身份对每个客户端限流，或按需调整本服务端限流。不要在本服务端内解析可信代理转发头来还原客户端 IP，否则限流 key 可被伪造。
- 被限流的调用返回 JSON-RPC 错误码 **`4290`**，消息为 `rate limit exceeded: too many tool calls`。该应用自定义错误码位于 JSON-RPC 保留范围（`-32768` 至 `-32000`）和 MCP 保留服务端错误范围（`-32020` 至 `-32099`）之外。mcp-go 默认的 `-32029` 位于保留范围内，本服务端显式覆盖 `OnDeny` 以避免输出该错误码。收到 `4290` 后不要自动重试写工具调用。

## 目标策略示例

将以下 JSON 保存为策略文件，通过 `--target-policy-file` 指定。将域名、端口和证书路径替换为实际值。使用 `allowlist` 时，SQL 和 admin 的每个地址也要列入 `--allowed-db-hosts`。未指定 admin 请求头时只尝试同主机 HTTPS 8080，不会自动选择其他来源。

**跨主机 HTTPS**：调用指标时传入已配对的 `X-Admin-Base-URL: https://ops.example.com:8443`。实例级 `--admin-ca-file` 在两种模式均可用；规则中的 `adminCAFile` 优先。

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

**隔离测试环境**：只批准一个无密码 SQL 目标，不授予 admin 访问权。`sslmode=disable` 不发送 SQL 密码。

```json
[{"sql":"test.example.com:26257","adminOrigins":[],"allowInsecureSQL":true}]
```

**专用 SQL mTLS 实例**：限一条规则。请求中的用户和端点必须匹配，使用 `verify-full`，客户端不传本地文件路径。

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

## 工具与资源

工具业务错误查看 `isError`，不能只看 HTTP 状态码。未匹配的资源 URI 在现代协议中返回 `-32602`，旧会话返回 `-32002`。

### MCP Resources

MCP Resources 指 KWDB MCP Server 暴露的数据和内容，供 MCP 客户端读取并作为 LLM 上下文。下表列出 KWDB MCP Server 支持的 Resources。

| Resources      | URI 格式                         | 说明                                    | 示例                        |
|----------------|----------------------------------|---------------------------------------|-----------------------------|
| 数据库产品信息 | `kwdb://product_info`            | 数据库产品信息，包括版本和功能。          | `kwdb://product_info`      |
| 数据库元信息   | `kwdb://db_info/{database_name}` | 目标数据库的信息，包括引擎类型、注释和表。 | `kwdb://db_info/db_shig`    |
| 表结构信息     | `kwdb://table/{table_name}`      | 目标表的架构，包括列和示例查询。          | `kwdb://table/user_profile` |

### MCP Tools

MCP Tools 指 KWDB MCP Server 暴露的可执行功能，供 LLM 调用以与外部系统交互。KWDB MCP Server 提供以下 Tools。

#### 读查询（read-query）

`read-query` 支持 `SELECT`、`SHOW`、`EXPLAIN` 等查询，以对象数组返回结果。对于没有指定行数限制的简单 `SELECT`，服务端会补充 `LIMIT 20`。**工具名称和 SQL 分类不能强制数据库只读。** 本版本还会注册 `write-query`。问数和报表实例应使用专用的最小权限数据库账号，不应持有写入凭据。

示例：

```sql
-- 查看表数据。
SELECT * FROM users LIMIT 10;
-- 查看数据库中已创建的表。
SHOW TABLES;
-- 执行 SQL 查询，生成包含查询详细信息的文件。
EXPLAIN ANALYZE SELECT * FROM orders WHERE user_id = 1;
```

#### 写查询（write-query）

KWDB MCP Server 支持执行数据修改查询，包括 DML 和 DDL 操作。

示例：

```sql
-- 插入数据。
INSERT INTO users (name, email) VALUES ('John Doe', 'john@example.com');
-- 更新数据。
UPDATE users SET email = 'new-email@example.com' WHERE id = 1;
-- 删除数据。
DELETE FROM users WHERE id = 1;
-- 创建表。
CREATE TABLE products (id SERIAL PRIMARY KEY, name TEXT, price DECIMAL);
-- 修改表。
ALTER TABLE products ADD COLUMN description TEXT;
-- 删除表
DROP TABLE products;
```

#### 指标查询（query-metrics）

KWDB MCP Server 支持通过数据库 admin 端点的 `/restapi/ts/query` API 查询历史运行时指标。该工具支持固定 32 项巡检指标（QPS、CPU、内存、延迟、存储、集群、网络）。每次调用需提供 `metric_names`、`start_ms`、`end_ms` 与 `sample_ms`。

Admin 目标及凭据随目标模式而不同：

- `fixed` 模式：admin origin 来自 `--admin-base-url`，省略时从固定 SQL 主机推导为 HTTPS 端口 `8080`。固定模式 HTTPS admin 需要 `--admin-credentials-file` 或 `--admin-use-db-credentials` 之一；两者都不配置时，调用返回缺少凭据的错误，不会发送 HTTPS admin 请求。`--admin-ca-file` 提供可选 PEM 信任包，HTTPS 证书始终校验。
- `request` 模式：`query-metrics` 只使用当前请求 `X-Database-URI` 的凭据；`X-Admin-Base-URL` 为可选项。不会读取固定 admin 设置、启动凭据或其他请求的目标。HTTPS admin 目标需要 Basic 凭据；明文 HTTP admin 只有在策略明确允许时才能使用。

32 项指标目录覆盖以下类别（全部 `derivative: "none"`）：

| 类别 | 示例 |
|------|------|
| 基础 | `cr.node.liveness.livenodes`、`cr.node.sys.uptime` |
| 系统 | `cr.node.sys.cpu.user.percent`、`cr.store.capacity`、`cr.node.sys.rss` |
| SQL 工作负载 | `cr.node.sql.query.count`、`cr.node.exec.latency-p99` |
| 存储 | `cr.store.totalbytes`、`cr.store.livebytes` |
| 集群 | `cr.store.replicas`、`cr.store.ranges.unavailable` |
| 网络 | `cr.node.clock-offset.meannanos` |

示例：

```json
{
  "metric_names": ["cr.node.sql.query.count", "cr.node.sys.cpu.user.percent"],
  "start_ms": 1775035140000,
  "end_ms": 1775035740000,
  "sample_ms": 60000
}
```

该工具依赖企业版 KaiwuDB 的 `/restapi/ts/query` 接口，暂不支持仅提供 `/ts/query` 的开源 KWDB。成功响应示例（仅展示一个序列的一个采样点）：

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

#### 慢 SQL 查询（query-slow-sql）

KWDB MCP Server 通过 SELECT 集群系统表 `kwdb_internal.node_statement_statistics` 查询慢 SQL 语句。该工具接受可选参数 `limit`（默认 10）、`min_latency_ms`（默认 0）、`sort_by`（默认 `service_lat`，可选 `run_lat`/`plan_lat`/`count`）。结果包含查询文本、延迟字段（毫秒）和执行次数。

过滤始终基于 `service_latency_ms`，与 `sort_by` 选择无关。默认调用返回按平均服务延迟排序的前 10 条语句。

示例：

```json
{
  "limit": 10,
  "min_latency_ms": 100,
  "sort_by": "service_lat"
}
```

成功响应（节选）:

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

`query-slow-sql` 只走 SQL：`fixed` 模式使用固定 SQL 目标，`request` 模式使用当前请求的 `X-Database-URI`。它不调用 admin 端点，也不需要 `X-Admin-Base-URL`、`--admin-base-url` 或 admin 凭据。

### MCP Prompts

MCP Prompts 指 KWDB MCP Server 定义的可复用提示模板，引导 LLM 交互。下表列出 KWDB MCP Server 支持的 Prompts。

| 类别       | Prompts              | 描述                                                              |
|----------|----------------------|-----------------------------------------------------------------|
| 数据库描述 | `db_description`     | KWDB 数据库的综合描述，包括其功能、特性和用例。                      |
| 语法指南   | `syntax_guide`       | KWDB 的综合语法指南，包括常见查询示例和最佳实践。                   |
| 集群管理   | `cluster_management` | KWDB 集群管理的综合指南，包括节点管理、负载均衡和监控。              |
| 数据迁移   | `data_migration`     | 数据迁移到 KWDB 和从 KWDB 迁移的指南，包括导入/导出方法和最佳实践。 |
| 安装部署   | `installation`       | 在各种环境中安装和部署 KWDB 的分步指南。                           |
| 性能调优   | `performance_tuning` | 优化 KWDB 性能的指南，包括查询优化、索引策略和系统级调优。           |
| 故障排查   | `troubleshooting`    | 诊断和解决常见 KWDB 问题和错误的指南。                             |
| 备份与恢复 | `backup_restore`     | 备份和恢复 KWDB 数据库的综合指南，包括策略、工具和最佳实践。         |
| DBA 模板   | `dba_template`       | 提示词编写模板。                                                   |

#### 新增 MCP Prompts

MCP Prompts 以 Markdown 文件的形式存储在 `pkg/prompts/docs/` 目录。编译 KWDB MCP Server 时，可以使用 Go 的 `embed` 包将这些 Markdown 文件嵌入到二进制文件中。目前，KWDB MCP Server 提供以下 MCP Prompts 文件：

- `pkg/prompts/docs/ReadExamples.md`：包含读取查询示例（`SELECT` 语句）。
- `pkg/prompts/docs/WriteExamples.md`：包含写入查询示例（`INSERT`、`UPDATE`、`DELETE`、`CREATE`、`ALTER`）。
- `pkg/prompts/docs/DBDescription.md`：包含数据库描述。
- `pkg/prompts/docs/SyntaxGuide.md`：包含 SQL 语法指南。
- `pkg/prompts/docs/ClusterManagementGuide.md`：包含集群管理指南。
- `pkg/prompts/docs/DataMigrationGuide.md`：包含数据迁移指南。
- `pkg/prompts/docs/InstallationGuide.md`：包含安装指南。
- `pkg/prompts/docs/PerformanceTuningGuide.md`：包含性能调优指南。
- `pkg/prompts/docs/TroubleShootingGuide.md`：包含故障排除指南。
- `pkg/prompts/docs/BackupRestoreGuide.md`：包含备份和恢复指南。
- `pkg/prompts/docs/DBATemplate.md`：包含数据库管理模板。

如需新增 MCP Prompts，遵循以下步骤：

1. 在 `pkg/prompts/docs/` 目录中创建一个新的 Markdown 文件，例如 `NewUseCase.md`。
2. 在 [`pkg/prompts/prompts.go`](https://gitee.com/kwdb/kwdb-mcp-server/blob/v4.0.0/pkg/prompts/prompts.go) 文件中，添加变量和加载代码。
3. 为新 Prompts 创建注册函数。
4. 在 [`pkg/prompts/prompts.go`](https://gitee.com/kwdb/kwdb-mcp-server/blob/v4.0.0/pkg/prompts/prompts.go) 文件中，将注册函数调用添加到 `registerUseCasePrompts()`。
5. 更新 `README` 文档。

有关详细信息，参见 [`pkg/prompts/prompts.go`](https://gitee.com/kwdb/kwdb-mcp-server/blob/v4.0.0/pkg/prompts/prompts.go) 中的注释信息。

#### 修改 MCP Prompts

如需修改 MCP Prompts，遵循以下步骤：

1. 编辑 `pkg/prompts/docs/` 目录中相应的 Markdown 文件。
2. 运行 `make build` 命令，重新构建应用程序。将更新的 MCP Prompts 嵌入到二进制文件中。
