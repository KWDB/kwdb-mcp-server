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
- **巡检工具**：`query-metrics`(基于 admin `/restapi/ts/query` 端点查询 32 项固定运行时指标)与 `query-slow-sql`(SELECT 集群系统表 `kwdb_internal.node_statement_statistics` 查询 Top-N 慢 SQL 语句),两者均从已有 DB URL 派生凭据,支持 TLS 与 insecure 两种 KaiwuDB 部署。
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

KWDB MCP Server 实现以下安全性能。

- 提供单独的读取和写入操作工具。
- 验证查询结果，确保与预期的操作类型匹配。
- 输出未授权操作的错误消息。

> **无内置认证。** 本服务端不实现登录、API Key 或 Token 校验。认证与授权由前置的已认证反向代理或 API 网关负责。请勿将 `/mcp` 端点直接暴露给不可信客户端：应在网关处终止 TLS、执行认证，并限制访问服务端端口的网络来源。

#### 目标主机白名单（`--allowed-db-hosts`）

- 该参数接受逗号分隔的精确主机名或 `host:port` 条目，例如 `--allowed-db-hosts db.example.com,admin.example.com:8080,[::1]:26257`。主机名比较不区分大小写。仅写主机名表示允许该主机的所有端口；写 `host:port` 表示只允许该端口。IPv6 带端口时必须使用方括号（`[::1]:26257`）；不带端口的裸 IPv6 字面量按“仅主机”条目处理。
- 白名单对所有客户端提供的目标生效：`read-query`、`write-query`、`query-metrics`、`query-slow-sql` 的 `X-Database-URI`，读取数据库 URI 的 HTTP 资源（`kwdb://product_info`、`kwdb://db_info/...`），以及 `X-Admin-Base-URL`。当未设置 `X-Admin-Base-URL` 和 `--admin-base-url`、admin URL 由客户端提供的 DSN 派生时，派生出的 admin 主机（端口 `8080`）同样会接受校验。启用白名单时，客户端 DSN 必须显式包含端口且 IPv6 主机必须加方括号（省略端口或使用未加方括号的 IPv6 DSN 会被拒绝，因为 lib/pq 会应用自己的默认值或 `PGPORT`，或以不同方式解析主机和端口），并拒绝 `host`/`port`/`hostaddr` 查询参数覆盖目标。admin URL 未显式指定端口时按协议默认端口（`http` 为 `80`，`https` 为 `443`）校验。
- 被拒绝或格式错误的客户端目标会在任何数据库或 admin 网络调用之前返回错误。错误消息只包含目标主机和端口，不会回显 DSN 凭据、userinfo 或原始连接串。
- **运维方提供的默认配置始终受信任。** 启动连接串、单库回退 DSN（`DefaultDatabaseURI`）和 `--admin-base-url` 不参与白名单校验；白名单只限制客户端提供、或由客户端 DSN 派生的目标。
- `--allowed-db-hosts` 为空时保持原有的“全部允许”行为，并在启动日志中输出警告。多租户或经网关对外暴露的部署应显式配置该参数。
- 白名单按请求中的字面主机名匹配，不做 DNS 解析，也不限制已允许主机名可解析到的 IP 地址。若允许的主机名解析到内网地址，仍会被放行；因此强租户隔离应结合网络出口控制和网关策略。白名单属于纵深防御措施，不能替代认证。

#### 工具调用限流（`--rate-limit-rps`、`--rate-limit-burst`）

- 仅对 `tools/call` 请求限流；服务发现、资源、提示词及其他 MCP 方法不受这两个参数影响。被拒绝的调用返回 JSON-RPC 错误，且不会执行工具处理器。
- 默认值为 `--rate-limit-rps 20`（每个 key 的持续请求速率，单位：请求/秒）和 `--rate-limit-burst 40`（令牌桶容量）。`--rate-limit-rps 0` 表示关闭限流。RPS 必须为有限非负数；RPS 大于 0 时 burst 必须至少为 1。启动时会校验非法取值并报错退出。
- 限流按 key 分别计数。Streamable HTTP 模式使用连接的直接对端 IP（`RemoteAddr`）作为 key，**不信任** `X-Forwarded-For` 和 `X-Real-IP`。stdio、SSE 或无法获取客户端 IP 的请求共用一个桶。
- **反向代理注意事项：** 部署在网关或反向代理之后时，直接对端通常是代理本身，因此所有客户端会共享代理 IP 对应的桶。建议在网关侧按已认证身份对每个客户端限流，或按需关闭/调高本服务端限流。不要在本服务端内解析可信代理转发头来还原客户端 IP，否则限流 key 可被伪造。
- 被限流的调用返回 JSON-RPC 错误码 **`4290`**，消息为 `rate limit exceeded: too many tool calls`。该应用自定义错误码位于 JSON-RPC 保留范围（`-32768` 至 `-32000`）和 MCP 保留服务端错误范围（`-32020` 至 `-32099`）之外。mcp-go 默认的 `-32029` 位于保留范围内，本服务端显式覆盖 `OnDeny` 以避免输出该错误码。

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

KWDB MCP Server 支持执行 `SELECT`、`SHOW`、`EXPLAIN` 和其他只读查询，从数据库中读取数据。用户只需要提供一个 SQL 查询语句作为输入，`read_query` 函数就会返回查询结果，结果以对象数组的形式呈现。此外，KWDB MCP Server 也支持为没有 `LIMIT` 子句的 `SELECT` 查询自动添加 `LIMIT 20`，避免生成大型结果集。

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

KWDB MCP Server 支持通过数据库 admin 端点的 `/ts/query` API 查询历史运行时指标。该工具支持固定 32 项巡检指标(QPS、CPU、内存、延迟、存储、集群、网络),定义见 `docs/design-tls-inspection-tools.md`。每次调用需提供 `metric_names`、`start_ms`、`end_ms` 与 `sample_ms`。Basic Auth 凭据从连接串的 `user:password` 派生。

32 项指标目录覆盖以下类别(全部 `derivative: "none"`):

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

成功响应(上游 `/ts/query` 成功时 `code: 0`):

```json
{
  "status": "success",
  "type": "metrics_inspection",
  "data": {
    "code": 0,
    "desc": ""
  },
  "error": null
}
```

#### 慢 SQL 查询（query-slow-sql）

KWDB MCP Server 通过 SELECT 集群系统表 `kwdb_internal.node_statement_statistics` 查询慢 SQL 语句。该工具接受可选参数 `limit`(默认 10)、`min_latency_ms`(默认 0)、`sort_by`(默认 `service_lat`,可选 `run_lat`/`plan_lat`/`count`)。结果包含查询文本、四个延迟字段(毫秒)、执行次数。

过滤始终基于 `service_latency_ms`,与 `sort_by` 选择无关。默认调用返回按平均服务延迟排序的前 10 条语句。

示例：

```json
{
  "limit": 10,
  "min_latency_ms": 100,
  "sort_by": "service_lat"
}
```

成功响应(节选):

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

`query-metrics` 与 `query-slow-sql` 复用同一份 `X-Database-URI`(或默认连接池),Basic Auth 与 admin 端点 URL 都从该连接串自动派生;TLS 端点跳过证书验证以兼容 KaiwuDB 自签名证书。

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

KWDB MCP Server 支持以下三种传输机制：

- **标准输入/输出模式（stdio）**：使用标准输入/输出进行通信，适用于本地进程。默认情况下，KWDB MCP Server 采用标准输入/输出模式。
- **SSE（Server-Sent Events，服务器发送事件）模式（sse）**：使用 HTTP SSE 协议进行服务器到客户端的消息推送。
- **HTTP（streamable-http）模式（http）**：推荐模式，基于 MCP 官方 streamable-http 协议，支持标准 HTTP 通信。

**运行模式说明**

- **单库兼容模式**：启动时传入可选的 PostgreSQL 连接串（作为第一个参数或通过 Makefile 的 `CONNECTION_STRING`）。服务会初始化默认连接池；调用 `read-query` / `write-query` 时**可以不带** `X-Database-URI` 请求头，将使用该默认池。
- **无状态多租户模式**：启动时**不传**连接串（例如 `./bin/kwdb-mcp-server` 或 `./bin/kwdb-mcp-server -t http -p 8080`）。服务不会预先连接任何数据库。每次调用 `read-query` / `write-query` **必须**在请求中携带请求头 **`X-Database-URI`**（值为完整的 PostgreSQL 连接串），否则工具会返回错误：`missing X-Database-URI header`。
- **Admin 端点自动派生**：巡检工具(`query-metrics`、`query-slow-sql`)的 admin 端点 URL 由连接串的 host 派生(默认端口 8080),Basic Auth 凭据同样从该连接串派生,无需额外配置;admin 端点是否走 `http`/`https` 由连接串的 `sslmode` 与证书路径决定。如需覆盖派生 URL,在请求中携带 `X-Admin-Base-URL` 请求头。

#### 标准输入/输出模式

- 使用 PostgreSQL 连接字符串运行 KWDB MCP Server（单库模式）：

    ```shell
    ./bin/kwdb-mcp-server "postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=disable"
    ```

- 或以无连接串方式启动(无状态多租户模式),此时每次 `read-query` / `write-query` 调用需在请求中携带 `X-Database-URI` 请求头。巡检工具(`query-metrics`、`query-slow-sql`)会自动从同一连接串派生 admin 端点 URL 与 Basic Auth;如需覆盖,携带 `X-Admin-Base-URL` 请求头。

    ```shell
    ./bin/kwdb-mcp-server
    ```

- 使用 Makefile 运行 KWDB MCP Server：

    ```shell
    CONNECTION_STRING="postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=disable" make run
    ```
参数说明：
- `username`：连接 KWDB 数据库的用户名。
- `password`：身份验证时使用的密码。
- `hostname`：KWDB 数据库的 IP 地址。
- `port`：KWDB 数据库的连接端口。
- `database_name`：需要访问的 KWDB 数据库名称。
- `sslmode`：SSL 模式。支持的取值包括 `disable`、`allow`、`prefer`、`require`、`verify-ca` 和 `verify-full`。有关 SSL 模式相关的详细信息，参见 [SSL 模式参数]
(https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/development/connect-kaiwudb/java/connect-jdbc.html#%E8%BF%9E%E6%8E%A5%E5%8F%82%E6%95%B0)。

#### HTTP 模式（推荐）

- 使用 HTTP 模式运行 KWDB MCP Server（监听 8080 端口）：

    ```shell
    ./bin/kwdb-mcp-server -t http -p 8080 "postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=disable"
    ```

- 使用 Makefile 运行 HTTP 模式：

    ```shell
    CONNECTION_STRING="postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=disable" PORT=8080 make run-http
    ```

- HTTP 服务默认监听 `127.0.0.1:<port>`，MCP 端点为 `http://<host>:<port>/mcp`。如需从其他机器访问，必须显式传入 `--host 0.0.0.0`。若以无连接串方式启动（无状态多租户模式），客户端在每次 `read-query` / `write-query` 调用时需携带 `X-Database-URI` 请求头。
- Streamable HTTP 端点会校验 `Origin` 请求头。未携带 `Origin` 的请求可以通过；携带 `Origin` 的请求必须与 `--allowed-origins` 配置的某个来源完全匹配，否则返回 HTTP 403。`--allowed-origins` 为空时，所有携带 `Origin` 的请求都会被拒绝。示例：`--allowed-origins http://localhost:3000,https://client.example.com`。
- 巡检工具(`query-metrics`、`query-slow-sql`)的 Basic Auth 与 admin 端点 URL 从 `X-Database-URI` 连接串自动派生;如需覆盖派生 URL,携带 `X-Admin-Base-URL` 请求头。
- 多租户或对外暴露的部署应使用 `--allowed-db-hosts` 限制客户端提供的目标主机（例如 `--allowed-db-hosts db.example.com,admin.example.com:8080,[::1]:26257`），并通过 `--rate-limit-rps` / `--rate-limit-burst` 调整工具调用限流。服务端没有内置认证，必须部署在已认证的网关之后。白名单、限流、直接对端 IP 作为 key 及反向代理注意事项详见[安全性](#安全性)。

- **HTTPS（TLS）** 为可选：同时传入 `--tls-cert` 与 `--tls-key`（PEM 证书与私钥路径）即启用 TLS，端点为 `https://<host>:<port>/mcp`。只传其中一个会直接报错退出。TLS 由 [mcp-go](https://github.com/mark3labs/mcp-go) 的 `WithTLSCert` 提供（需 mcp-go v0.39+）。

    ```shell
    ./bin/kwdb-mcp-server -t http -p 8443 --tls-cert /path/to/cert.pem --tls-key /path/to/key.pem "postgresql://..."
    ```

参数说明：

- `-t` 或 `--transport`：传输类型，支持 `stdio`、`sse`、`http`。
  - `stdio`：标准输入/输出模式
  - `sse`：SSE 模式（即将弃用）
  - `http`：HTTP 模式（推荐）
- `-p` 或 `--port`：KWDB MCP Server 的监听端口，默认为 `8080`。
- `--host`：HTTP/SSE 模式的监听地址，默认为 `127.0.0.1`；仅在确需远程访问时使用 `0.0.0.0`。
- `--allowed-origins`：可选，逗号分隔的精确 `Origin` 允许列表（如 `http://localhost:3000,https://client.example.com`），仅对 HTTP 模式生效；为空时拒绝所有携带 `Origin` 的请求。
- `--allowed-db-hosts`：可选，逗号分隔的精确目标主机或 `host:port` 允许列表，用于校验客户端提供的 `X-Database-URI` / `X-Admin-Base-URL` 以及由客户端 DSN 派生的 admin URL（如 `db.example.com,admin.example.com:8080,[::1]:26257`）。仅写主机名允许该主机任意端口；IPv6 带端口时必须使用方括号。为空时允许所有主机并在启动时输出警告。运维方提供的 DSN 与 `--admin-base-url` 受信任，不参与校验。
- `--rate-limit-rps`：每个客户端 key 的 `tools/call` 持续限流速率（请求/秒），默认 `20`；`0` 表示关闭限流。对所有传输生效；HTTP 模式按直接对端 IP 作为 key。
- `--rate-limit-burst`：每个客户端 key 的 `tools/call` 最大突发量，默认 `40`；`--rate-limit-rps` 大于 `0` 时必须至少为 `1`。
- `--tls-cert` / `--tls-key`：可选。HTTP 模式下的 PEM 证书与私钥，须同时指定；仅在与 `-t http` 一起使用时生效。
- `username`：连接 KWDB 数据库的用户名。
- `password`：身份验证时使用的密码。
- `hostname`：KWDB 数据库的 IP 地址。
- `port`：KWDB 数据库的连接端口。
- `database_name`：需要访问的 KWDB 数据库名称。
- `sslmode`：SSL 模式。支持的取值包括 `disable`、`allow`、`prefer`、`require`、`verify-ca` 和 `verify-full`。有关 SSL 模式相关的详细信息，参见 [SSL 模式参数](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/development/connect-kaiwudb/java/connect-jdbc.html#%E8%BF%9E%E6%8E%A5%E5%8F%82%E6%95%B0)。

#### SSE 模式（即将弃用）

> **说明**
>
> SSE 模式将在未来版本中移除，建议尽快切换到 http 模式。

- 使用 SSE 模式运行 KWDB MCP Server（监听 8080 端口）：

    ```shell
    ./bin/kwdb-mcp-server -t sse -p 8080 "postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=disable"
    ```

- 使用 Makefile 运行 SSE 模式（也可不传 `CONNECTION_STRING` 以使用无状态模式，此时客户端需在每次工具调用时发送 `X-Database-URI`）：

    ```shell
    CONNECTION_STRING="postgresql://<username>:<password>@<hostname>:<port>/<database_name>?sslmode=disable" PORT=8080 make run-sse
    ```

- SSE 服务默认监听 `127.0.0.1:<port>`，SSE 端点为 `http://<host>:<port>/sse`；如需远程访问需显式传入 `--host 0.0.0.0`。

参数说明：

- `-t` 或 `--transport`：传输类型，支持 `stdio`、`sse`、`http`。
  - `stdio`：标准输入/输出模式
  - `sse`：SSE 模式（即将弃用）
  - `http`：HTTP 模式（推荐）
- `-p` 或 `--port`：KWDB MCP Server 的监听端口，默认为 `8080`。
- `--host`：HTTP/SSE 模式的监听地址，默认为 `127.0.0.1`（SSE 模式即将弃用）。
- `--allowed-db-hosts`：可选，逗号分隔的精确目标主机 / `host:port` 允许列表，用于校验客户端提供的 `X-Database-URI` 与 `X-Admin-Base-URL` 目标；为空时允许所有主机（启动时输出警告）。详见[安全性](#安全性)。
- `--rate-limit-rps` / `--rate-limit-burst`：每个客户端 key 的 `tools/call` 限流，默认分别为 `20` 和 `40`；RPS 为 `0` 时关闭。SSE 没有每客户端的 HTTP key，因此所有 SSE 调用共用一个桶。详见[安全性](#安全性)。
- `username`：连接 KWDB 数据库的用户名。
- `password`：身份验证时使用的密码。
- `hostname`：KWDB 数据库的 IP 地址。
- `port`：KWDB 数据库的连接端口。
- `database_name`：需要访问的 KWDB 数据库名称。
- `sslmode`：SSL 模式。支持的取值包括 `disable`、`allow`、`prefer`、`require`、`verify-ca` 和 `verify-full`。有关 SSL 模式相关的详细信息，参见 [SSL 模式参数](https://www.kaiwudb.com/kaiwudb_docs/#/oss_dev/development/connect-kaiwudb/java/connect-jdbc.html#%E8%BF%9E%E6%8E%A5%E5%8F%82%E6%95%B0)。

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
