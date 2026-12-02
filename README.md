# agent-sidecar

面向 **Google Antigravity App**（兼顾 `agy` CLI）的合规 3 状态 Session 监控与悬浮侧栏 / 终端交互工具（灵感来自 T3 Code 侧边栏）。

详细合规边界、架构设计与接口说明见 [CONTEXT.md](./CONTEXT.md)。

## 特性

- **3 状态 Session 模型**：按是否需要人类立刻介入归类为 `待处理 (needs_attention)`、`运行中 (working)`、`空闲 / 未读完成 (idle)`，支持置顶、本地收尾（Settle）、按仓库分组显示。
- **双端界面**：
  - **Antigravity 内嵌 Aux Pane Web UI** + **macOS 原生悬浮小窗 `AgentSessions.app`**（`WKWebView` + SSE 实时推送，支持左屏贴靠、窗口置顶、自动激活 Antigravity 并跳转会话）。
  - **终端鼠标交互 TUI**（Bubble Tea + Lipgloss，支持鼠标点击、滚轮、离线只读降级与内置 `--demo` 体验）。
- **可选中文标题摘要**：在 `config.yaml` 与 `.env` 配置 OpenAI 兼容接口（默认 DeepSeek）后，自动为英文长标题生成简短中文摘要，并记录有上限的滚动请求日志（不记录密钥）。
- **严格合规**：仅使用 Antigravity 官方 Hooks、Sidecar、本机 `ConversationService` 与只读 `transcript.jsonl`，不读取 OAuth 凭据，不修改 `~/.gemini/config/config.json`。

## 目录结构

```text
cmd/agent-sidecar/      # 统一 CLI: hook | serve | tui | probe
internal/config/        # config.yaml + .env 加载
internal/model/         # 3 状态模型与对账逻辑
internal/store/         # 原子文件存储、滚动日志与 transcript.jsonl 只读预览
internal/lsclient/      # 官方 ConversationService (Connect HTTP+JSON) 客户端
internal/ipc/           # 0600 本机 Unix Socket + Loopback Web/SSE 服务端
internal/summarizer/    # 可选中文标题摘要生成
internal/tui/           # Bubble Tea + Lipgloss 鼠标交互终端界面
internal/webui/         # 嵌入式 Web 面板 (HTML/CSS/JS)
macos/                  # 原生 macOS WKWebView 悬浮窗口 (Swift)
plugin/                 # 插件清单与模板（由 make install-plugin 生成本机路径并软链安装）
```

## 环境要求

- **Go 1.24+**（用于编译 `agent-sidecar` 二进制）
- **Google Antigravity App**（提供 Hooks 与 Sidecar 托管环境；终端离线模式与 `--demo` 可独立运行）
- **macOS 13+**（仅 `AgentSessions.app` 原生悬浮小窗需要 Swift / Cocoa / WebKit）

## 快速开始

### 1. 构建二进制

```bash
make build
```

生成 `./bin/agent-sidecar`。

### 2. （可选）配置中文标题摘要

```bash
cp .env.example .env
# 在 .env 中填入 DEEPSEEK_API_KEY=...
```

可在 [`config.yaml`](./config.yaml) 中调整模型、地址或关闭自动摘要（`summary.enabled: false`）；未配置密钥时会自动跳过摘要。

### 3. 安装 Antigravity 插件（Hooks + Sidecar）

```bash
make install-plugin
```

该命令会自动：
1. 构建 `./bin/agent-sidecar`；
2. 根据当前仓库路径从 `plugin/*.template.json` 生成本地 `plugin/hooks.json` 与 `plugin/sidecars/bridge/sidecar.json`（已加入 `.gitignore`）；
3. 将 `./plugin` 软链到 `~/.gemini/config/plugins/agent-sidecar`。

安装后：
1. 在 Antigravity App 的 **Customizations / Plugins** 页面确认 `agent-sidecar` 已启用。
2. 运行探针检查运行状态：
   ```bash
   make probe
   ```
3. 卸载只需移除软链：
   ```bash
   make uninstall-plugin
   ```

### 4. 启动界面

- **macOS 原生悬浮小窗（推荐）**：
  ```bash
  make open-app
  ```
  编译并启动 `bin/AgentSessions.app`，连接本地 `http://127.0.0.1:47891`（可通过 `AGENT_SIDECAR_STANDALONE_ADDR` 或 `config.yaml` 中的 `standalone_addr` 修改端口，设为 `off` 可关闭）。
- **终端鼠标交互 TUI**：
  ```bash
  make demo-tui   # 使用内置模拟数据体验 3 状态交互
  make tui        # 查看本机真实 Antigravity 会话
  ```

## 本地安全说明

- Sidecar 与 CLI 之间的 Unix Domain Socket 权限为 `0600`（仅当前用户可读写）。
- Antigravity Aux Pane Web UI 校验 `ANTIGRAVITY_SIDECAR_UI_TOKEN`；Standalone HTTP 端口仅监听 `127.0.0.1` 并对写请求校验本机 loopback `Origin`。

## TUI 快捷键与交互

- **鼠标左键点击分组标题**：折叠/展开分组
- **鼠标左键点击会话行**：选中会话、清除“未读完成”标记，并在右侧预览最近对话
- **鼠标滚轮**：在左侧列表或右侧预览区上下滚动
- **底部按钮 / 快捷键**：
  - `r`：立即刷新
  - `o`：复制标题并切到 Antigravity App 前台（配合 `Cmd+K` 直达）
  - `p`：置顶 / 取消置顶（需连接到 Sidecar 或 LS）
  - `a`：归档 / 取消归档（需连接到 Sidecar 或 LS）
  - `/`：按标题/路径过滤
  - `q` / `Ctrl+C`：退出

## License

[MIT](./LICENSE)
