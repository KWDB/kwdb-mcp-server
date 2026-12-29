# KWDB MCP Server

[English](README.md) · **简体中文** · [下载发行包](https://gitee.com/kwdb/kwdb-mcp-server/releases) · [配置参考](docs/configuration.md)

KWDB MCP Server 让 MCP 客户端查询 KWDB、读取数据库和表结构、执行写入及巡检。本地助手推荐 **stdio**；网络服务推荐 **Streamable HTTP**。支持单一固定库，也支持由受信应用在每次请求中选择数据库。

> **从 v3.x 升级到 v4.0.0？** HTTP 和 SSE 现在必须认证，包括本机连接。先更新启动脚本和客户端，再切换程序。[查看迁移表](#从-v3x-升级)。

## 快速开始

### 1. 下载并解压

从 [Gitee Releases](https://gitee.com/kwdb/kwdb-mcp-server/releases) 选择对应平台。发行包无需安装 Go 或单独安装 PostgreSQL 驱动。

| 平台 | 文件名（省略 `kwdb-mcp-server-v4.0.0-` 前缀） |
|---|---|
| Linux x86-64 / ARM64 | `linux-amd64.tar.gz` / `linux-arm64.tar.gz` |
| macOS Apple Silicon / Intel | `darwin-arm64.tar.gz` / `darwin-amd64.tar.gz` |
| Windows x86-64 | `windows-amd64.zip` |

先将下载文件的 SHA-256 与发行页的 `SHA256SUMS.txt` 对照。以下以 Linux x86-64 为例，macOS 使用 `shasum -a 256` 并替换包名。

```sh
sha256sum kwdb-mcp-server-v4.0.0-linux-amd64.tar.gz
tar -xzf kwdb-mcp-server-v4.0.0-linux-amd64.tar.gz
cd kwdb-mcp-server-v4.0.0-linux-amd64
./kwdb-mcp-server --version
```

Windows PowerShell：

```powershell
Get-FileHash .\kwdb-mcp-server-v4.0.0-windows-amd64.zip -Algorithm SHA256
Expand-Archive .\kwdb-mcp-server-v4.0.0-windows-amd64.zip -DestinationPath .
cd .\kwdb-mcp-server-v4.0.0-windows-amd64
.\kwdb-mcp-server.exe --version
```

预期输出 `KWDB MCP Server v4.0.0`。下文使用解压目录中的程序；源码构建后请改用 `./bin/kwdb-mcp-server`。以下文件权限命令适用于 Linux/macOS；Windows 原生环境的受限文件权限检查尚未实机验证，网络部署建议使用 Linux。

### 2. 配置固定数据库

创建受限目录，使用编辑器或 Secret 管理工具将实际连接 URI 写入 `kwdb.dsn`，仅一行。示例使用专用查询账号；请替换主机、库名及认证信息，特殊字符须按 URI 编码。

```sh
cfg="$HOME/.config/kwdb-mcp"
mkdir -p "$cfg" && chmod 700 "$cfg"
(umask 077; set -C; printf '%s\n' 'postgresql://reader@db.example.com:26257/defaultdb?sslmode=verify-full' > "$cfg/kwdb.dsn")
```

使用私有 CA 或客户端证书时，在固定 URI 中配置 `sslrootcert`、`sslcert` 和 `sslkey`。不要把密码放进模型对话、命令历史或 Git。

### 3. 选择一种接入方式

**本地助手（stdio）**：客户端启动子进程，以下 JSON 中请填写两个实际绝对路径。stdio 等待客户端输入协议消息，不会显示交互式 SQL 提示符。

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

**本机 HTTP 服务**：首次部署时生成独立 Token。下列命令不会覆盖已有文件；已有 Token 请直接复用或安排受控轮换。

```sh
cfg="$HOME/.config/kwdb-mcp"
(umask 077; set -C; openssl rand -base64 32 > "$cfg/mcp.token")
./kwdb-mcp-server -t http --auth-token-file "$cfg/mcp.token" --dsn-file "$cfg/kwdb.dsn"
```

客户端连接 `http://127.0.0.1:8080/mcp`，在客户端的安全配置中为每次业务请求添加 `Authorization: Bearer <令牌文件中的值>`。连接成功后先列出工具，再用 `read-query` 执行 `SELECT 1`。详见[客户端配置](docs/integrate-llm-agent.md)。

## 从 v3.x 升级

| 原有用法 | v4.0.0 调整 |
|---|---|
| stdio 单库 | 保留位置参数 DSN，推荐 `--dsn-file`，不能两者并用。 |
| HTTP / SSE，包括本机 | 服务端配置 `--auth-token-file` 或 `KWDB_MCP_AUTH_TOKEN_FILE` 文件路径；发现、初始化和调用均需认证。 |
| 非回环监听 | 必须配置 `--tls-cert`、`--tls-key`、`--allowed-hosts`。浏览器另需精确的 `--allowed-origins`。 |
| 启动时不指定数据库 | 显式选择 `--target-mode=request` 和下表中的授权策略。固定库模式拒绝动态头，包括空值。 |
| HTTPS 指标巡检 | 配置可信 CA。固定库另需 `--admin-credentials-file` 或显式 `--admin-use-db-credentials`，二选一。 |
| 旧版独立 SSE | `/sse` GET 和每次 `/message` POST 都要认证。消息地址使用相对路径。建议迁移至 `/mcp`。 |

## 部署模式

| 场景 | 启动设置 | 谁选择数据库 |
|---|---|---|
| 本地助手、固定库服务 | `--target-mode=fixed`（默认） | 运维提供一份 DSN |
| 已知目标范围 | `--target-mode=request`，默认 `--target-authorization=allowlist` | 客户端从非空 `--allowed-db-hosts` 中选择 |
| 受信后台动态接入 | `--target-mode=request --target-authorization=delegated` | 后台审批目标和用户权限，可零数据源启动 |

动态模式仅限 HTTP/SSE，不配置启动 DSN 或默认 admin 凭据。例如：

```sh
./kwdb-mcp-server -t http --auth-token-file "$HOME/.config/kwdb-mcp/mcp.token" \
  --target-mode=request --allowed-db-hosts db.example.com:26257,db.example.com:8080
```

发现工具无需数据库头。访问数据库时逐次发送 `X-Database-URI`，查询指标时可指定 `X-Admin-Base-URL`。动态 SQL 默认 `verify-full`，必须写明端口。跨主机配对、明文例外和专用 mTLS 见[目标策略示例](docs/configuration.md#目标策略示例)。

## MCP 能力与兼容性

| 工具 | 用途与边界 |
|---|---|
| `read-query` | 查询 SQL；简单 SELECT 未指定限制时补充 `LIMIT 20`。 |
| `write-query` | 执行 DML 和 DDL，实际权限由数据库账号决定。 |
| `query-slow-sql` | 通过 SQL 统计视图查询慢语句，无需 admin 接口。 |
| `query-metrics` | 查询 32 项预置指标，要求 KaiwuDB 的 `POST /restapi/ts/query`。 |

资源包括 `kwdb://product_info`、`kwdb://db_info/{database_name}` 和 `kwdb://table/{table_name}`。另提供 SQL 语法、部署、迁移和运维等提示词。参见[工具参数、返回示例与提示词](docs/configuration.md)。

| 已验证环境 | SQL、产品信息、慢 SQL | 指标 |
|---|---|---|
| 开源 KWDB，无证书 SQL | 通过 | 仅提供 `/ts/query` 的版本不支持 |
| 企业版 KaiwuDB，SQL mTLS | 通过 | HTTPS + 受信 CA + Admin 认证通过 |

以上为实际测试组合，不是对所有数据库版本的承诺。具体能力还取决于部署设置和账号权限。

## 安全性

- **本版本不强制只读。** 问数场景请使用数据库原生最小权限账号。共享 Token 代表一个服务身份，不提供用户间隔离。`delegated` 仅用于具备独立服务身份、数据源审批和出口控制的受信后台。
- 默认仅监听 `127.0.0.1`。静态 Bearer 不等于 OAuth。Token 文件使用 `0400`、`0440`、`0600` 或 `0640` 权限。明文 HTTP admin 不发送 Basic 凭据，SQL `sslmode=disable` 不发送 SQL 密码。
- 工具限流依据直接对端 `RemoteAddr`，不信任 `X-Forwarded-For`。默认 `--rate-limit-rps 20`、`--rate-limit-burst 40`，工具拒绝码 `4290`。入口繁忙则返回 HTTP 429。

| 内置限制 | 默认值 |
|---|---|
| 请求头 / 请求体 / 入口并发 | 64 KiB / 4 MiB / 64 |
| 目标池 / 每池连接数 | 16 / 4 |
| SQL 执行 / 行数 / 数据预算 | 30 秒 / 10,000 行 / 8 MiB |
| Admin 请求 / 响应体 | 30 秒 / 4 MiB |

## 协议与架构

支持 [MCP 2026-07-28](https://modelcontextprotocol.io/specification/2026-07-28) 和基于 `initialize` 的旧版客户端。现代 `/mcp` 使用每请求 `_meta` 和协议头，无需初始化会话；旧版在同一端点协商版本。

网络请求先校验 Host、Origin 和 Bearer，再解析请求目标。stdio 直接使用固定目标。两者都通过 MCP 分发给工具、资源和提示词；SQL 执行器负责查询与元数据，仅指标工具访问 Admin REST。

## 源码构建与贡献

需要 Go 1.25.5 或更高版本。依赖已包含在 `vendor/`，构建不需要运行中的数据库。仓库根目录执行：

```sh
go build -mod=vendor -trimpath -o bin/kwdb-mcp-server ./cmd/kwdb-mcp-server
./bin/kwdb-mcp-server --version
go test -mod=vendor ./cmd/... ./pkg/...
```

也可使用 `make build`、`make test`。维护者在干净的 Git 提交上执行 `make release`，五个平台的压缩包和 `SHA256SUMS.txt` 输出到 `bin/v4.0.0/`，不自动创建标签或发布。

[故障排查](docs/troubleshooting.md) · [KWDB 文档](https://www.kaiwudb.com/kaiwudb_docs/) · [项目仓库](https://gitee.com/kwdb/kwdb-mcp-server)

欢迎提交普通 Issue 和 PR。疑似安全问题请先私下联系维护团队，勿在公开 Issue 中附上凭据、连接串或复现细节。

本项目采用 [MIT 许可证](LICENSE)。感谢 [mcp-go](https://github.com/mark3labs/mcp-go) 和 [lib/pq](https://github.com/lib/pq)。
