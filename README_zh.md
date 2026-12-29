# KWDB MCP Server

## 概述

KWDB MCP Server 是一个基于 [MCP](https://modelcontextprotocol.io/introduction)（Model Context Protocol，模型上下文协议）协议的服务器实现，它通过 MCP 协议提供一套工具和资源，用于与 KWDB 数据库交互和提供商业智能功能。KWDB MCP Server 支持读取、写入、查询、修改数据以及执行 DDL 操作。

### MCP 协议兼容性

本服务端实现 [MCP 2026-07-28 规范](https://modelcontextprotocol.io/specification/2026-07-28)，并保持对基于 `initialize` 握手的旧版客户端（`2025-11-25` 及更早版本）兼容。Streamable HTTP 的 `/mcp` 端点同时服务两代协议：现代客户端使用每请求 `_meta`、`server/discover` 以及 `MCP-Protocol-Version`/`Mcp-Method`/`Mcp-Name` 请求头，无需会话；旧版客户端通过 `initialize` 协商版本。已弃用的 `-t sse` 传输仅为旧版客户端保留，新客户端应使用 Streamable HTTP 或 stdio。

### 架构设计

KWDB MCP Server 的核心流程包括以下几个部分：

- 协议解析：处理 MCP 标准输入或 HTTP SSE 请求。
- 工具路由：根据工具类型（read/write）分发处理请求。
- 查询预处理：自动添加 `LIMIT` 语法检查。
- 结果封装：采用统一 JSON 响应格式。

![](./docs/asset/kwdb_mcp_server_design.png)

### 功能特性

- **读取操作**：支持 `SELECT`、`SHOW`、`EXPLAIN` 和其他只读查询。
- **写入操作**：支持 `INSERT`、`UPDATE`、`DELETE` DML 操作和 `CREATE`、`DROP`、`ALTER` DDL 操作。
- **数据库信息**：获取数据库信息，包括数据库中所有的表及其架构。
- **巡检工具**：`query-metrics`（通过 admin `/restapi/ts/query` 端点查询 32 项固定运行时指标）与 `query-slow-sql`（通过 SELECT 集群系统表 `kwdb_internal.node_statement_statistics` 查询 Top-N 慢 SQL；仅走 SQL，不调用 admin 端点）。固定模式与请求模式使用不同的目标与凭据规则，参见[安全性](#安全性)与 [Admin 端点凭据与信任](#admin-端点凭据与信任)。
- **语法指南**：根据提示，访问 KWDB 支持的综合 SQL 语法指南。
- **标准化 API 响应**：提供一致的错误处理机制。
    - **工具(Tools)错误**：错误信息包装在结果对象中，使用 `isError` 标志。
    ```json
    {
      "content": [{"type": "text", "text": "Query error: 错误详情"}],
      "isError": true
    }
    ```
    - **资源(Resources)错误**：直接返回 JSON-RPC 错误响应。
    ```json
    {
      "jsonrpc": "2.0",
      "id": 1,
      "error": {
        "code": -32602,  // INVALID_PARAMS: 资源不存在
        "message": "handler not found for resource URI 'kwdb://table/nonexistent': resource not found"
      }
    }
    ```
    对于未匹配的资源 URI，MCP 2026-07-28 请求返回 `-32602`；同一端点上的旧版 `initialize` 会话为兼容旧客户端继续返回 `-32002`。已注册 handler 的内部处理失败返回 `-32603`。
    或者内部处理错误：
    ```json
    {
      "jsonrpc": "2.0",
      "id": 1,
      "error": {
        "code": -32603,  // INTERNAL_ERROR: 资源处理内部错误
        "message": "failed to get table schema for 'tablename': database connection error"
      }
    }
    ```
    - **成功响应**：工具返回结果对象，资源返回内容数组。
- **自动 LIMIT**：自动为没有 `LIMIT` 子句的 `SELECT` 查询语句添加 `LIMIT 20` 子句， 防止生成大型结果集。

### 安全性

#### 认证（`--auth-token-file`）

- HTTP 与 SSE 的每个请求都必须携带 Bearer Token：`/mcp`、`/sse` 和 `/message` 都要求且只接受一个 `Authorization: Bearer <token>` 请求头。stdio 不使用 HTTP Token。缺少或无效 Token 返回 HTTP `401` 和 `WWW-Authenticate: Bearer`。
- 启动 HTTP/SSE 监听时使用 `--auth-token-file <路径>`；仅在未指定该参数时读取环境变量 `KWDB_MCP_AUTH_TOKEN_FILE`。显式指定的 `--auth-token-file` 必须指向可读的有效文件；显式空值或无效文件会被拒绝，不会回退到环境变量，也不会启动匿名服务。
- Token 文件必须是普通文件，内容为不少于 43 个可打印字符的单行字符串——即 32 个随机字节的 base64 编码（例如 `head -c 32 /dev/urandom | base64 > /run/secrets/mcp.token`）。末尾换行会被忽略。文件权限只允许 `0400`、`0600`、`0440` 或 `0640`；其他权限拒绝启动。不要在日志或响应中输出 Token，也不要把它放进 URL、工具参数或模型提示词。
- 一个 Token 代表一个服务身份，不是终端用户身份。每个信任边界应使用独立 Token 和隔离实例；互不信任的租户不得共享实例或 Token。轮换时先写入新 Token 文件，再受控重启监听；旧会话随旧监听一起关闭。
- 仍可前置已认证的反向代理或 API 网关：由网关认证终端用户、删除不可信身份头、注入仅供后端使用的 Token；跨主机时网关到服务端同样使用 HTTPS。不能只凭回环地址、`Host`、`Origin`、转发头或会话 ID 放行。

#### 监听 TLS、Host 与 Origin

- `--host` 默认 `127.0.0.1`。只有可证明为回环的监听地址（`127.0.0.0/8` 或 `::1`）可以使用明文 HTTP。任何非回环监听——包括 `0.0.0.0`、`::`、主机名或通配接口——必须同时配置 `--tls-cert`、`--tls-key` 和非空 `--allowed-hosts`，否则拒绝启动。TLS 参数对 HTTP 和独立 SSE 均生效，必须成对提供，且不会自动降级到 HTTP。
- `--allowed-hosts`：逗号分隔的精确 `Host` 或 `host:port` 条目（不支持通配符、URL scheme 或路径）。配置后只接受匹配的 `Host`。未配置时，回环监听只接受 `localhost` 和回环 IP 字面量；非回环监听无法启动。通过公网名称或反向代理访问时，列出客户端 `Host` 请求头实际发送的确切主机名（必要时含端口）。被拒绝的 `Host` 返回 HTTP `403`。
- `--allowed-origins`：逗号分隔的精确浏览器 Origin，格式为 `scheme://host[:port]`。携带 `Origin` 的请求必须精确匹配；列表为空时拒绝所有携带 `Origin` 的请求。批准的 Origin 会原样回显并设置 `Vary: Origin`，不会返回 `*`。CORS 预检只校验批准的 Origin、方法和允许的请求头，不执行 MCP，也不能绕过认证。没有 `Origin` 的实际请求仍必须认证。

#### 目标模式与授权（`--target-mode`、`--target-authorization`）

- `--target-mode=fixed`（默认）需要且只需要一个启动数据库 URI：使用 `--dsn-file <路径>`（推荐；普通、受限文件，内容为一行 PostgreSQL URI），或将该 URI 作为唯一的位置参数。两者互斥。`read-query`、`write-query`、读取数据库的资源/提示词以及 `query-slow-sql` 使用固定 SQL 目标，`query-metrics` 使用固定 admin 目标。**固定模式不要发送 `X-Database-URI` 或 `X-Admin-Base-URL`**：即使发送空值也会被拒绝。
- `--target-mode=request` 不接受启动 DSN、默认 admin 地址、启动 admin 凭据或复用标志，且只能用于 HTTP/SSE（不能用于 stdio）。服务发现只需要认证后的协议头；SQL 工具和需要读库的资源/提示词每次请求都必须携带 `X-Database-URI`；`query-metrics` 使用本次请求的 `X-Database-URI`，可同时携带 `X-Admin-Base-URL`；`query-slow-sql` 只使用 SQL 目标，不调用 admin。两个目标头必须由可信调用程序配置在 HTTP 请求中，不能放进工具参数、模型提示词或 URL。缺失、空值、重复、冲突或非法的目标头一律失败关闭，不回退到启动值或上一次请求的值；目标也不会跨请求或跨 MCP 会话记忆。
- 请求模式授权：`--target-authorization=allowlist` 为默认值，要求非空 `--allowed-db-hosts`，缺少名单拒绝启动。`--target-authorization=delegated` 必须显式选择，仅用于自行完成数据源审批的专用可信后台；它可以在零数据源时启动并省略 `--allowed-db-hosts`。委托授权不是终端用户认证，也不会放宽 TLS、目标配对或网络出口约束；不要把该 Token 发给用户、浏览器、模型或通用连接器。`request` 与 stdio、启动 DSN、默认 admin 地址、默认 admin 凭据或凭据复用任一同时出现都会被拒绝；固定模式显式指定动态授权策略或 `--target-policy-file` 也会被拒绝。
- `--allowed-db-hosts`：逗号分隔的精确 SQL/admin 主机或 `host:port` 条目（例如 `db.example.com:26257,ops.example.com:8443,[::1]:26257`）。请求模式下客户端选择的每个 SQL 与 admin 目标都必须匹配；建议写明端口，IPv6 带端口时必须加方括号。在 `delegated` 模式下它是可选的，若配置只能进一步收窄策略。请求模式下空列表不再表示允许所有主机，`allowlist` 缺少它不能启动。匹配按字面进行，不解析 DNS，也不限制被允许主机名可解析到的 IP 地址；请结合网络出口控制。
- `--target-policy-file`（可选，仅请求模式）：JSON 数组规则。每条规则必填 `sql`（精确 `host:port`）和 `adminOrigins`（精确 admin origin 数组；空数组表示仅 SQL），可选 `sqlCAFile`、`adminCAFile`、`allowInsecureSQL`、`allowPlainAdmin`，以及 P0 的 SQL 客户端证书字段 `sqlCertFile`、`sqlKeyFile`、`sqlUser`（三者必须同时提供）。凭据字段、通配符、重复 `sql` 键、未知字段和非法取值都会被拒绝。配置策略文件后，只接受列出的 SQL 目标及配对 admin origin（若同时设置 `--allowed-db-hosts`，只会进一步收窄）；不能仅因两个主机各自在白名单中就允许跨主机复用凭据。未配置策略文件时，请求模式只允许同一规范化主机的 SQL 与 HTTPS admin（各自获批端口可不同）；跨主机、明文 admin、私有信任根或 SQL 客户端证书必须有明确策略规则。`allowInsecureSQL=true` 只对对应规则允许 `sslmode=disable`，不会允许 `require` 或 `verify-ca`；`allowPlainAdmin=true` 只允许规则中显式列出的 HTTP admin origin。包含 SQL 客户端证书字段的策略必须只有一条规则，绑定一个 SQL 端点/用户，且不能同时设置 `allowInsecureSQL`。
- 请求模式 SQL TLS：省略 `sslmode` 时由服务端要求 `verify-full`；显式 `verify-full` 允许；`require` 与 `verify-ca` 被拒绝；`disable` 仅在对应目标设置 `allowInsecureSQL=true` 时允许。固定模式保留驱动的 `disable`、`require`、`verify-ca`、`verify-full`，推荐 `verify-full`；`allow`、`prefer` 不是支持的取值。不会自动降低 TLS 校验等级。

#### Admin 端点凭据与信任

- `query-metrics` 通过 admin `/restapi/ts/query` 端点查询运行时指标；`query-slow-sql` 只是对 `kwdb_internal.node_statement_statistics` 的 SQL SELECT，不使用 admin 端点或 admin 凭据。
- 固定模式下，`--admin-base-url` 可显式设置最终 admin origin；省略时从固定 SQL 主机推导为 HTTPS 端口 `8080`。明文 HTTP admin 必须通过 `--admin-base-url` 显式指定，且不得配置 admin 凭据。`--admin-ca-file` 是只用于 admin HTTPS 的 PEM 信任包，默认使用系统信任库。不会自动跟随 3xx 重定向，请直接配置最终地址。
- 固定模式 HTTPS admin 需要以下二者之一：`--admin-credentials-file`（独立巡检凭据）或显式 `--admin-use-db-credentials`（仅将固定 SQL 凭据复用于绑定的 HTTPS admin origin）。两者互斥。两者都不配置时服务仍可启动，但 `query-metrics` 返回缺少凭据的错误，不会发送匿名或回退的 HTTPS 请求；SQL 工具和 `query-slow-sql` 不受影响。明文 HTTP admin 与凭据/复用配置同时出现时启动失败。
- Admin 凭据文件为 UTF-8 JSON 对象，必须且只能包含 `username` 和 `password` 两个非空字符串字段；重复键、未知键、错误类型、空值及尾部多余内容都会被拒绝。请限制为只有服务端进程可读。
- 请求模式下，`query-metrics` 只使用当前请求 `X-Database-URI` 中的凭据（当 admin 为 HTTPS），并可携带 `X-Admin-Base-URL`；绝不读取固定 admin 设置、启动凭据或其他请求的目标。若本次 admin 需要 Basic 凭据但请求 DSN 中没有，只有指标调用失败，没有回退。

#### 工具调用限流（`--rate-limit-rps`、`--rate-limit-burst`）

- 仅对 `tools/call` 请求限流；服务发现、资源、提示词及其他 MCP 方法不受这两个参数影响。被拒绝的调用返回 JSON-RPC 错误，且不会执行工具处理器。
- 默认值为 `--rate-limit-rps 20`（每个 key 的持续请求速率，单位：请求/秒）和 `--rate-limit-burst 40`（令牌桶容量）。`--rate-limit-rps 0` 关闭工具调用限流（认证与资源上限仍生效）。RPS 必须为有限非负数；RPS 大于 0 时 burst 必须至少为 1。非法取值在启动时被拒绝。
- 限流按 key 分别计数。Streamable HTTP 模式使用连接的直接对端 IP（`RemoteAddr`）作为 key，**不信任** `X-Forwarded-For` 和 `X-Real-IP`。stdio、SSE 或无法获取客户端 IP 的请求共用一个桶。
- **反向代理注意事项：** 部署在网关或反向代理之后时，直接对端通常是代理本身，因此所有客户端会共享代理 IP 对应的桶。建议在网关侧按已认证身份对每个客户端限流，或按需调整本服务端限流。不要在本服务端内解析可信代理转发头来还原客户端 IP，否则限流 key 可被伪造。
- 被限流的调用返回 JSON-RPC 错误码 **`4290`**，消息为 `rate limit exceeded: too many tool calls`。该应用自定义错误码位于 JSON-RPC 保留范围（`-32768` 至 `-32000`）和 MCP 保留服务端错误范围（`-32020` 至 `-32099`）之外。mcp-go 默认的 `-32029` 位于保留范围内，本服务端显式覆盖 `OnDeny` 以避免输出该错误码。收到 `4290` 后不要自动重试写工具调用。

![](./docs/asset/mcp-server-security.png)

### MCP Resources

MCP Resources 指 KWDB MCP Server 暴露的数据和内容，供 MCP 客户端读取并作为 LLM 上下文。下表列出 KWDB MCP Server 支持的 Resources。

| Resources      | URI 格式                         | 说明                                    | 示例                        |
|----------------|----------------------------------|---------------------------------------|-----------------------------|
| 数据库产品信息 | `kwdb://product_info`            | 数据库产品信息，包括版本和功能。          | `kwdb://product_info/`      |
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

KWDB MCP Server 通过 SELECT 集群系统表 `kwdb_internal.node_statement_statistics` 查询慢 SQL 语句。该工具接受可选参数 `limit`（默认 10）、`min_latency_ms`（默认 0）、`sort_by`（默认 `service_lat`，可选 `run_lat`/`plan_lat`/`count`）。结果包含查询文本、四个延迟字段（毫秒）和执行次数。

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
2. 在 [`pkg/prompts/prompts.go`](./pkg/prompts/prompts.go) 文件中，添加变量和加载代码。
3. 为新 Prompts 创建注册函数。
4. 在 [`pkg/prompts/prompts.go`](./pkg/prompts/prompts.go) 文件中，将注册函数调用添加到 `registerUseCasePrompts()`。
5. 更新 `README` 文档。

有关详细信息，参见 [`pkg/prompts/prompts.go`](./pkg/prompts/prompts.go) 中的注释信息。

#### 修改 MCP Prompts

如需修改 MCP Prompts，遵循以下步骤：

1. 编辑 `pkg/prompts/docs/` 目录中相应的 Markdown 文件。
2. 运行 `make build` 命令，重新构建应用程序。将更新的 MCP Prompts 嵌入到二进制文件中。

## 源码编译

### 前提条件

- 已安装 Go 1.25.5 或更高版本。
- 已下载并安装 PostgreSQL 数据库驱动 `lib/pq`。
- 已安装和运行 KWDB 数据库、配置数据库认证方式、创建数据库。有关详细信息，参见 [KWDB 文档官网](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/overview.html)。
- 已创建具有表级别及以上操作权限的用户。有关详细信息，参见[创建用户](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/deployment/bare-metal/user-config-bare-metal.html)。

### 安装部署

1. 克隆仓库。

    ```shell
    git clone https://gitee.com/kwdb/kwdb-mcp-server
    cd kwdb-mcp-server
    ```

2. 安装依赖。

    ```shell
    make deps
    ```

3. 构建应用。

    ```shell
    make build
    ```

编译和安装成功后的文件清单如下：

```plain
kwdb-mcp-server/
├── bin/
│   └── kwdb-mcp-server      # 二进制可执行文件
├── cmd/
│   └── kwdb-mcp-server/
│       └── main.go           # 主应用入口点
├── pkg/
│   ├── db/
│   │   └── db.go             # 数据库操作
│   ├── prompts/
│   │   ├── prompts.go        # MCP 提示词
│   │   └── docs/             # 提示的 Markdown 文件
│   │       ├── ReadExamples.md     # 读取查询示例
│   │       ├── WriteExamples.md    # 写入查询示例
│   │       ├── DBDescription.md    # 数据库描述
│   │       ├── SyntaxGuide.md      # SQL 语法指南
│   │       ├── ClusterManagementGuide.md # 集群管理指南
│   │       ├── DataMigrationGuide.md    # 数据迁移指南
│   │       ├── InstallationGuide.md      # 安装指南
│   │       ├── PerformanceTuningGuide.md # 性能调优指南
│   │       ├── TroubleShootingGuide.md   # 故障排除指南
│   │       ├── BackupRestoreGuide.md     # 备份和恢复指南
│   │       └── DBATemplate.md            # 数据库管理模板
│   ├── resources/
│   │   └── resources.go      # MCP 资源
│   ├── server/
│   │   └── server.go         # 服务器设置
│   ├── tools/
│   │   └── tools.go          # MCP 工具
│   └── version/
│       └── version.go        # 版本信息
├── Makefile                  # 构建和运行命令
└── README.md                 # 本文件
```

### 启动 KWDB MCP Server

KWDB MCP Server 支持三种传输方式：

- **stdio（默认）**：通过标准输入/输出与本地进程通信。
- **Streamable HTTP（`-t http`，推荐）**：端点为 `/mcp`。
- **SSE（`-t sse`，即将弃用）**：独立 SSE 的流端点为 `/sse`，消息端点为 `/message`；新客户端应使用 HTTP `/mcp`。

HTTP 和 SSE 是网络传输，始终要求 Bearer Token 与目标模式；stdio 只能使用固定模式，且不需要 HTTP Token。Token 文件、TLS/Host/Origin、目标头、admin 凭据和限流规则详见[安全性](#安全性)。

**目标模式**

- **固定模式（`--target-mode=fixed`，默认）**：使用 `--dsn-file /path/to/kwdb.dsn`（推荐）或唯一的位置参数提供一份固定的 PostgreSQL URI，两者互斥。`read-query`、`write-query`、读取数据库的资源/提示词以及 `query-slow-sql` 使用固定 SQL 目标；`query-metrics` 使用固定 admin 目标。客户端不得发送 `X-Database-URI` 或 `X-Admin-Base-URL`。
- **请求模式（`--target-mode=request`）**：不接受启动 DSN 或默认 admin 配置。客户端每次请求都必须发送 `X-Database-URI`（指标工具还可发送 `X-Admin-Base-URL`）；服务发现只需要认证后的协议头。`--target-authorization=allowlist`（默认）要求非空 `--allowed-db-hosts`；`--target-authorization=delegated` 仅适用于自行审批目标的专用可信后台，可省略名单。请求模式不能用于 stdio。
- 固定模式 HTTPS admin 的指标查询需提供 `--admin-credentials-file` 或 `--admin-use-db-credentials`；详见 [Admin 端点凭据与信任](#admin-端点凭据与信任)。

#### 标准输入/输出模式

- 使用固定 DSN 文件运行（推荐）：

    ```shell
    ./bin/kwdb-mcp-server -t stdio --dsn-file /run/secrets/kwdb.dsn
    ```

- 仍兼容位置参数 DSN，但不建议把秘密放在命令行：

    ```shell
    ./bin/kwdb-mcp-server -t stdio "postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=verify-full"
    ```

- 使用 Makefile：`DSN_FILE=/run/secrets/kwdb.dsn make run`

`stdio` 默认为 `fixed` 目标模式，不允许 `--target-mode=request`，不需要 HTTP Token，也不接受仅用于网络的选项（`--auth-token-file`、TLS、Host/Origin 参数）。

参数说明：

- `-t` 或 `--transport`：传输类型，支持 `stdio`、`sse`、`http`，默认 `stdio`。
- `--dsn-file`：固定的 PostgreSQL URI 文件（一行，普通受限文件）；与位置参数 DSN 互斥。
- `--target-mode`：`fixed`（默认）或 `request`（仅 HTTP/SSE）。
- `--allowed-origins`、`--allowed-hosts`、`--auth-token-file`、`--tls-cert`、`--tls-key`：仅 HTTP/SSE；详见[安全性](#安全性)。
- `username`、`password`、`hostname`、`port`、`database_name`：PostgreSQL URI 的组成部分。
- `sslmode`：固定模式支持 `disable`、`require`、`verify-ca`、`verify-full`，推荐 `verify-full`；`allow`、`prefer` 不是支持的取值。请求模式省略 `sslmode` 时使用 `verify-full`，显式 `verify-full` 允许；`disable` 需该目标在 `--target-policy-file` 中设置 `allowInsecureSQL=true`，`require` 与 `verify-ca` 被拒绝。

#### HTTP 模式（推荐）

- 回环地址上的固定模式（只有回环允许明文 HTTP，且仍必须提供 Bearer Token）：

    ```shell
    ./bin/kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

    MCP 端点为 `http://127.0.0.1:8080/mcp`。客户端每次请求都必须携带 `Authorization: Bearer <token>`。

- 非回环地址上的固定模式（必须使用 HTTPS 且配置 `--allowed-hosts`）：

    ```shell
    ./bin/kwdb-mcp-server -t http --host 0.0.0.0 -p 8443 \
      --tls-cert /etc/kwdb-mcp/server.crt --tls-key /run/secrets/server.key \
      --allowed-hosts mcp.example.com \
      --auth-token-file /run/secrets/mcp.token \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn \
      --admin-base-url https://ops.example.com:8443 --admin-ca-file /etc/kwdb-mcp/ops-ca.pem \
      --admin-credentials-file /run/secrets/admin.json
    ```

    MCP 端点为 `https://mcp.example.com:8443/mcp`（客户端必须信任服务端证书）。非回环监听未配置 TLS 或 `--allowed-hosts` 时拒绝启动。

- 使用默认 `allowlist` 授权的请求模式（无启动 DSN；客户端每次请求发送目标头与 Token）：

    ```shell
    ./bin/kwdb-mcp-server -t http --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode request --target-authorization allowlist \
      --allowed-db-hosts db.example.com:26257,ops.example.com:8443
    ```

    跨主机配对、明文例外、私有 CA 或 SQL 客户端证书规则请使用 `--target-policy-file /etc/kwdb-mcp/targets.json`，详见[安全性](#安全性)。若是自行审批目标的专用可信后台，显式选择 `--target-authorization=delegated`；此时可省略 `--allowed-db-hosts`，或用它进一步收窄策略。

- 若浏览器请求会携带 `Origin`，需要通过 `--allowed-origins` 配置精确来源，例如 `--allowed-origins https://client.example.com`。默认为空，会拒绝所有携带 `Origin` 的请求；不带 `Origin` 的请求仍必须认证。
- 省略 `--admin-base-url` 时，admin origin 从 SQL 主机推导为 HTTPS 端口 `8080`。不同端口/主机或显式批准的明文 HTTP admin 端点请用 `--admin-base-url` 指定。`query-slow-sql` 只走 SQL，不需要 admin 配置。

HTTP/SSE 参数说明：

- `-t` 或 `--transport`：传输类型，支持 `stdio`、`sse`、`http`，默认 `stdio`。
- `-p` 或 `--port`：监听端口，默认 `8080`。
- `--host`：HTTP/SSE 监听地址，默认 `127.0.0.1`。非回环监听必须同时提供 `--tls-cert`、`--tls-key` 和非空 `--allowed-hosts`。
- `--auth-token-file`：Bearer Token 文件路径（省略时读取 `KWDB_MCP_AUTH_TOKEN_FILE`）。HTTP/SSE 必填；内容至少 43 个可打印字符（32 字节随机数的 base64），文件权限只允许 `0400`、`0600`、`0440` 或 `0640`。
- `--allowed-hosts`：逗号分隔的精确 `Host` 或 `host:port` 条目。非回环监听必须非空；回环监听未配置时接受 `localhost` 与回环 IP。不支持通配符。
- `--allowed-origins`：逗号分隔的精确浏览器 Origin（`scheme://host[:port]`）；为空时拒绝所有携带 `Origin` 的请求。
- `--tls-cert` / `--tls-key`：HTTPS 的 PEM 证书与私钥，必须成对提供；非回环 HTTP/SSE 必须配置。
- `--target-mode`：`fixed`（默认）或 `request`。
- `--dsn-file`：固定 PostgreSQL URI 文件（一行，普通受限文件），仅固定模式；与位置参数 DSN 互斥。
- `--target-authorization`：仅请求模式；`allowlist`（默认）或 `delegated`。
- `--allowed-db-hosts`：逗号分隔的精确 SQL/admin 主机或 `host:port`；请求模式 + `allowlist` 必须非空，`delegated` 下为可选收窄项。
- `--target-policy-file`：可选的请求模式 JSON 策略文件，用于 SQL/admin 配对与 TLS 规则。
- `--admin-base-url`、`--admin-ca-file`、`--admin-credentials-file`、`--admin-use-db-credentials`：固定模式的 admin 目标、CA 和凭据；详见 [Admin 端点凭据与信任](#admin-端点凭据与信任)。`--admin-credentials-file` 与 `--admin-use-db-credentials` 互斥。
- `--rate-limit-rps`：每个客户端 key 的 `tools/call` 持续限流速率（请求/秒），默认 `20`；`0` 关闭工具调用限流（认证仍必须）。
- `--rate-limit-burst`：每个客户端 key 的 `tools/call` 最大突发量，默认 `40`；`--rate-limit-rps` 大于 `0` 时必须至少为 `1`。
- `--allowed-db-hosts`、`--target-policy-file` 和请求头都不是工具参数：目标只能来自可信调用程序的 HTTP 配置，不得由提示词或模型提供的值决定。

#### SSE 模式（即将弃用）

> **说明**
>
> 独立 SSE 已弃用，新集成请使用 Streamable HTTP（`/mcp`）。它仍为旧客户端保留，但必须满足与 HTTP 相同的网络安全要求。

- 使用 Token、Host 和固定/请求目标设置启动独立 SSE：

    ```shell
    ./bin/kwdb-mcp-server -t sse --host 127.0.0.1 -p 8080 \
      --auth-token-file /run/secrets/mcp.token \
      --allowed-hosts localhost,127.0.0.1 \
      --target-mode fixed --dsn-file /run/secrets/kwdb.dsn
    ```

- SSE 流端点为 `/sse`；消息端点以相对路径 `/message` 宣告（与流端点使用相同的 scheme、host 和 port，不再使用 `BASE_URL` 设置）。客户端必须同时在 `/sse` 的 GET 和**每个** `/message` 的 POST 上发送 `Authorization: Bearer <token>`。请求模式的目标头必须放在每个 `/message` POST 上，不会从建立流的 GET 继承。
- 非回环 SSE 监听必须像 HTTP 一样配置 `--tls-cert`、`--tls-key` 和非空 `--allowed-hosts`；非回环明文 SSE 会被拒绝。
- SSE 已弃用，请勿用于新集成。由于独立 SSE 路径没有每客户端 HTTP key，其工具调用共用一个限流桶。
- 参数：`-t`/`--transport`、`-p`/`--port`、`--host`、`--auth-token-file`、`--allowed-hosts`、`--allowed-origins`、`--tls-cert`、`--tls-key`、`--target-mode`、`--dsn-file`、`--target-authorization`、`--allowed-db-hosts`、`--target-policy-file`、`--admin-base-url`、`--admin-ca-file`、`--admin-credentials-file`、`--admin-use-db-credentials`、`--rate-limit-rps`、`--rate-limit-burst` 与 HTTP 模式含义相同。`username`、`password`、`hostname`、`port`、`database_name`、`sslmode` 指固定 PostgreSQL URI 的组成部分。

## 集成 LLM Agent

有关 KWDB MCP Server 如何集成 LLM Agent 的详细信息，参见[集成 LLM Agent](./docs/integrate-llm-agent.md)。

## 故障排查

有关如何排查 KWDB MCP Server 故障的详细信息，参见[故障排查](./docs/troubleshooting.md)。

## 文档

有关 KWDB MCP Server 的相关文档，参见 [KWDB 文档官网](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/development/connect-kaiwudb/kwdb-mcp-server/connect-kwdb-mcp-server.html)。

## 未来增强

- [ ] **查询历史**：实现查询历史功能
- [x] **远程模式**：支持连接到远程 KWDB MCP Server
- [x] **改进的优化建议**：增强查询优化建议
- [ ] **指标资源**：添加数据库指标信息

## 贡献

欢迎贡献！请随时提交 Issue 和 PR。

## 许可证

本项目根据 MIT 许可证授权。

## 致谢

- [mark3labs/mcp-go](https://github.com/mark3labs/mcp-go) - MCP Go 服务器框架
- [lib/pq](https://github.com/lib/pq) - PostgreSQL Go 驱动程序
