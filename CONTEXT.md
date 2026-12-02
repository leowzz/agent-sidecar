# agent-sidecar 上下文与可行性设计

本项目旨在为 **Google Antigravity App**（兼顾 `agy` CLI）实现类似 **T3 Code** 的 **3 状态 Session 展示与管理**，并在终端中提供支持鼠标点击交互的轻量 TUI，同时严格遵守 [Google Antigravity Terms of Service](https://antigravity.google/terms/)。

## 1. 合规红线（`https://antigravity.google/terms/`）

基于 2026-12-01 核对的条款原文与官方文档：

### 严禁触碰
1. **禁止提取或复用 Antigravity OAuth 凭据**：条款明确禁止第三方软件直接使用 Antigravity OAuth（原文示例：`using OpenClaw with Antigravity OAuth`），禁止读取 keyring/token 或直连未公开的云端接口（如 `daily-cloudcode-pa.googleapis.com`）。
2. **禁止把官方 Harness 改造成裸模型代理**：禁止修改官方二进制，禁止包装成通用 LLM 代理给外部 agent loop 转发推理。
3. **禁止多号轮询、额度共享或绕过本地权限/配置**：禁止手改 `~/.gemini/config/config.json`，禁止从子进程调用受限的 Language Server 写配置 RPC（如 `JetboxWriteState`、`DeletePlugin`、`InstallCustomization`）。

### 本项目采用的全部官方合法接口
- **Hooks**（`~/.gemini/config/hooks.json` 或 Plugin 内 `hooks.json`）：官方文档标注支持 `Antigravity App`、`Antigravity CLI`、`Antigravity IDE`。
- **Sidecar**（`~/.gemini/config/sidecars/` 或 Plugin 内 `sidecars/<name>/sidecar.json`）：官方文档标注支持 `Antigravity App`，生命周期由 App 托管。
- **Local `ConversationService`**（`http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/*`，带 `Connect-Protocol-Version: 1` 与 `x-antigravity-csrf-token`）：官方 `conversations` skill 公开的本机 HTTP+JSON 接口，仅用于列表查询与用户标注管理（`ListConversations` / `GetConversation` / `CreateConversation` / `UpdateConversation` / `DeleteConversation`）。
- **只读本地日志**：读取 `~/.gemini/antigravity/brain/<id>/.system_generated/logs/transcript.jsonl` 展示最近对话预览（只读，不修改）。
- **安全边界**：本机 Unix Socket 权限严格为 `0600`（仅当前用户可读写）；任何日志、探针和状态文件**绝不记录** `ANTIGRAVITY_CSRF_TOKEN` 或任何凭据值。

## 2. T3 Code 风格的 3 状态 Session 模型

将并行会话按“是否需要人类立刻介入”归并为 3 个状态：

| 状态 | 枚举值 | 含义 | Antigravity App 信号来源 |
| :--- | :--- | :--- | :--- |
| **待处理** | `needs_attention` | 等待用户回答、授权或处理异常 | 1. 精准：`PreToolUse` 命中 `ask_question` / `ask_permission`；`Stop` 的 `terminationReason` 为 `error` / `max_steps_exceeded`<br>2. 推断：可能触发审批的工具（如 `run_command` / 写文件）触发 `PreToolUse` 后超过阈值（默认 5s）未收到 `PostToolUse` 且 `runState == RUN_STATE_RUNNING` |
| **运行中** | `working` | Agent 正在思考或执行工具 | `SessionStart` / `PreInvocation` / `PostToolUse` 或 `ConversationService.state.runState` 为 `RUN_STATE_RUNNING` / `RUN_STATE_CANCELLING` |
| **空闲 / 已完成** | `idle` | 本轮已结束或历史会话 | `Stop` 正常结束，或 `ConversationService.state.runState == RUN_STATE_IDLE`；从 `working` 跃迁到 `idle` 时打上 `unread = true`（“刚完成未读”），在 TUI 中点击查看后清除 |

### 状态对账规则（防卡死）
- `ConversationService.ListConversations` 的 `runState` 作为最终纠偏依据：若远端已为 `RUN_STATE_IDLE`，即使进程异常退出漏掉 `Stop` Hook，也会自动把残留的 `working` / `waiting_approval` 纠偏为 `idle`。
- 若 `PreToolUse` 命中 `ask_question` 且 `runState == RUN_STATE_RUNNING`，优先显示为 `needs_attention`（不误算入 `working`）。

## 3. Antigravity App vs `agy` CLI 能力差异（已实测）

1. **App 没有 CLI 的 `statusLine` JSON**：CLI 的 `statusLine` 会推送 `tool_confirmation_pending: bool`，而 App 只能通过 `Hooks` + `ConversationService` 推导；其中 `PreToolUse` 官方文档确认在权限门禁之前执行（可返回 `decision: ask/auto_approve/deny`），因此能用超时阈值近似发现审批卡住，但长耗时命令（如跑测试）也会触发该提示，UI 上明确标为“耗时/可能待审批”以防误判。
2. **外部终端点击直达具体会话的限制**：`/Applications/Antigravity.app` 注册了 `antigravity://` URL scheme，但官方文档未公开直达单条会话的外部 deep link。当前合规交互为：
   - 终端右侧直接预览 `transcript.jsonl` 最新用户/助手内容；
   - 通过 Sidecar Unix Socket 原地执行置顶、归档、改名等管理操作；
   - 点击“去 App”时复制会话标题到剪贴板并执行 `open -a Antigravity`，用户按 `Cmd+K → Cmd+V → Enter` 快速定位。
3. **跨数据源降级策略（TUI 3 级回退）**：
   - **L1（最佳）**：连接 Sidecar Unix Socket（`~/.cache/agent-sidecar/bridge.sock`），获取 `ConversationService + Hooks` 实时合并视图与写操作能力。
   - **L2（直连）**：当前 shell 含 `ANTIGRAVITY_LS_ADDRESS` + `ANTIGRAVITY_CSRF_TOKEN`（如 Antigravity 内置终端）时直连 `ConversationService` + 本地 Hook 状态。
   - **L3（离线只读）**：无 Sidecar 且在外部普通终端时，只读扫描本地 Hook 状态 + `~/.gemini/antigravity/brain/*/.system_generated/logs/transcript.jsonl`，仍可浏览最近会话与预览。

## 4. 关键验证清单（最小 Demo 要验证的事）

- [x] `ConversationService.ListConversations` 字段结构实测（`id`, `metadata`, `annotations`, `state.runState`, `state.summary`, `state.updateTime`）。
- [x] `transcript.jsonl` 结构实测（`USER_INPUT` / `PLANNER_RESPONSE` / `SYSTEM_MESSAGE` / `GENERIC`）。
- [x] `agent-sidecar hook` 状态机单测与端到端模拟。
- [x] `agent-sidecar serve` Unix Socket (0600) + `ConversationService` 合并对账实测。
- [x] 在 Antigravity App 中启用 `plugin/` 后，通过 `probe.json` 实测确认：**App 自动拉起的 Sidecar 进程完整继承了 `ANTIGRAVITY_LS_ADDRESS`、`ANTIGRAVITY_CSRF_TOKEN`、`ANTIGRAVITY_AGENTAPI_EXE`、`ANTIGRAVITY_PROJECT_ID`、`ANTIGRAVITY_EXECUTABLE_DATA_DIR`、`ANTIGRAVITY_SIDECAR_WEB_PORT`、`ANTIGRAVITY_SIDECAR_UI_TOKEN`**，`ConversationService` 实测 `lsReachable=true`（50 条活跃会话），外部终端通过 `0600` Unix Socket 桥接全链路验证通过。
  - 额外发现：Sidecar 原生注入了 `ANTIGRAVITY_SIDECAR_WEB_PORT` + `ANTIGRAVITY_SIDECAR_UI_TOKEN`，后续同一进程可直接兼做 Antigravity App 右侧 `aux_pane` Web 面板，实现「终端 TUI + App 侧边栏」双端共用同一套 3 状态引擎。
