# agent-sidecar Agent 协作约定

- 修改前先读 [CONTEXT.md](./CONTEXT.md)，严格遵守 `https://antigravity.google/terms/` 合规红线。
- 严禁读取或打印任何 OAuth token、`ANTIGRAVITY_CSRF_TOKEN` 值或其他凭据；探针只允许记录环境变量**名称**（是否存在），不得记录值。
- 严禁直接修改 `~/.gemini/config/config.json`；插件启用/禁用通过软链 `plugin/` 目录并在 Antigravity Customizations UI 中操作。
- `agent-sidecar hook` 运行在每次工具调用路径上，必须保持无网络阻塞、低延迟（<20ms）且所有内部异常吞掉返回退出码 `0`，避免影响宿主 Agent 正常执行。
- 改动后运行 `go test ./...` 与 `go build ./cmd/agent-sidecar` 验证。
