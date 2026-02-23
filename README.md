# Fast Context MCP (Go)

Fast Context MCP 是一个本地 MCP 服务，用于把自然语言查询转换为结构化代码上下文检索。

## Features

- 纯 Go MCP 服务（`github.com/modelcontextprotocol/go-sdk`）
- 标准 `stdio`（NDJSON）传输，兼容 Claude Code / VSCode 等 MCP 客户端
- `fast_context_search`：Windsurf Devstral 驱动的语义检索
- `extract_windsurf_key`：从本地 Windsurf 数据库提取 API key
- 自动发现 `Windsurf - Next` / `Windsurf` 数据库（优先最近更新）

## Prerequisites

- Go >= 1.26
- `rg` (ripgrep) 可执行文件在 `PATH` 中
- Windsurf 账号与可用权限

## Quick Start

```bash
git clone https://github.com/SammySnake-d/fast-context-mcp.git
cd fast-context-mcp
make build
./bin/fast-context-mcp
```

推荐在 MCP 客户端中使用编译后的二进制，启动更快、运行更稳定。

## MCP Client Config

### Claude Code (`~/.claude.json`)

```json
{
  "mcpServers": {
    "fast-context": {
      "command": "/absolute/path/to/fast-context-mcp/bin/fast-context-mcp"
    }
  }
}
```

### Claude Desktop (`claude_desktop_config.json`)

```json
{
  "mcpServers": {
    "fast-context": {
      "command": "/absolute/path/to/fast-context-mcp/bin/fast-context-mcp"
    }
  }
}
```

每次代码更新后，重新执行一次 `make build` 即可刷新二进制。

## Environment Variables

| Variable              | Default                            | Description                                           |
| --------------------- | ---------------------------------- | ----------------------------------------------------- |
| `WINDSURF_API_KEY`    | *(auto-discover)*                  | Windsurf API key；为空时从本地 `state.vscdb` 自动发现 |
| `WINDSURF_JWT`        | *(empty)*                          | 可选 JWT，设置后跳过 `GetUserJwt`                     |
| `FC_PROJECT_ROOT`     | *(auto-detect)*                    | 服务默认检索根目录                                    |
| `FC_MAX_TURNS`        | `3`                                | 查询轮数（1-5）                                       |
| `FC_MAX_COMMANDS`     | `8`                                | 每轮最多工具命令数（1-20）                            |
| `FC_TIMEOUT_MS`       | `30000`                            | 上游请求超时（毫秒）                                  |
| `FC_RESULT_MAX_LINES` | `50`                               | 每条命令输出最大行数                                  |
| `FC_LINE_MAX_CHARS`   | `250`                              | 单行最大字符数                                        |
| `FC_RG_PATH`          | *(empty)*                          | 指定 ripgrep 二进制路径                               |
| `WS_MODEL`            | `MODEL_SWE_1_6_FAST`               | Windsurf 模型名                                       |
| `WS_APP_VER`          | *(auto-detect, fallback `1.48.2`)* | 协议 metadata 的 app 版本                             |
| `WS_LS_VER`           | `1.9544.35`                        | 协议 metadata 的 language server 版本                 |
| `WS_LOCALE`           | `zh-cn`                            | 协议 metadata 的 locale                               |
| `FC_DEBUG`            | *(empty)*                          | `1/true/yes` 时输出调试日志                           |

## Tools

### `fast_context_search`

参数：

- `query` (string, required)
- `project_path` (string, optional)
- `tree_depth` (int, optional, 1-6, default 3)
- `max_turns` (int, optional, 1-5)
- `max_results` (int, optional, 1-30)

返回：

- 相关文件与行号范围
- 检索过程中收集的 `rg` 关键词
- 运行配置诊断信息

### `extract_windsurf_key`

无参数；返回本地提取结果与 key 来源路径。

## Troubleshooting

- `Error: ripgrep binary not found`
  - 安装 `rg`，或设置 `FC_RG_PATH` 指向二进制。

- `GetUserJwt failed: HTTP 403 ... subscription is not active`
  - 表示上游权限/订阅状态不满足。
  - 可在 Windsurf 客户端重新登录、检查订阅，或使用有效 `WINDSURF_JWT`。

## Development

```bash
make test
make vet
make build
```

开发调试可使用：

```bash
make dev
```

## Project Structure

```text
fast-context-mcp/
├── cmd/
│   └── fast-context-mcp/main.go
├── internal/
│   ├── search/
│   ├── server/
│   ├── transport/
│   └── windsurf/
├── docs/
├── README.md
└── LICENSE
```

## License

MIT
