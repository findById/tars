# TARS 系统方案设计与架构文档

> [English](architecture.md) | **中文**  
> 更新日期：2026-12-27  
> 适用范围：macOS Apple Silicon（本地开发与多模态推理） / Raspberry Pi 5 Ubuntu 24.04 ARM64（24/7 常驻运行）

---

## 1. 项目定位与核心设计哲学

**TARS** 是一套面向个人使用的本地优先（Local-First）AI 助理系统，致敬《星际穿越》中的务实战术机器人（冷静、坦诚、高效、带克制冷幽默）。

架构设计坚持极简内核原则，采用 **“纯 Go 零 CGo 单二进制主核 + Python (`uv`) 独立隔离 Worker”** 混合架构：

1. **轻内核、零 CGo**：Go 主核仅负责总线调度、会话状态、记忆账本、安全护栏与协议适配，严格保持 `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/tars` 静态交叉编译通过，无任何 C 依赖、HAP/Matter 协议库或冗余框架。
2. **重能力进程隔离**：所有本地多模态小模型（OCR、TTS、STT、KWS 唤醒）与智能家居底层协议（HomeKit HAP、未来 Matter / Home Assistant）全部运行在 `workers/` 下的独立 Python 虚拟环境（`uv` 管理）中，通过 **MCP** 或 **回环 HTTP 契约** 与主核通信，绝不污染 Go 主核与宿主机系统环境。
3. **声明式扩展**：新增设备、工具或桥接协议通过 `~/.tars/config.json` 声明式挂载，Go 主核无需改代码即可接入新能力。
4. **Fail-Closed 默认安全**：未配置密钥拒绝启动、白名单为空默认拒绝、高危工具远程/无头模式一律拦截、文件工具由 `os.Root` 强制限制在工作区沙箱内、日志与数据库自动脱敏。

---

## 2. 系统总体架构图

```mermaid
flowchart LR
    subgraph Ingress["外部与本地输入通道"]
        CLI["CLI 终端<br/>channel/cli.go"]
        VOICE["本地语音唤醒与监听<br/>workers/voice_listener.py"]
        SIRI["iPhone / HomePod Siri<br/>Apple Shortcuts HTTPS"]
        HK["Apple Home / HomeKit<br/>workers/homekit_hap.py"]
        CRON["定时任务<br/>core/cron.go"]
    end

    subgraph Core["TARS 纯 Go 主核 (CGO_ENABLED=0)"]
        SIRI_HTTP["Siri HTTP(S) Server<br/>channel/siri_http.go<br/>POST /v1/ask"]
        BRIDGE_HTTP["Protocol-Agnostic Bridge<br/>channel/bridge_http.go<br/>127.0.0.1:8788"]
        BUS["MessageBus<br/>Inbound / Outbound 双队列"]
        LOOP["AgentLoop<br/>按 session_key 加锁<br/>同会话串行 · 跨会话并发"]
        ROUTER["FastPathRouter<br/>零 LLM 确定性快路径"]
        CTX["ContextBuilder<br/>SOUL/USER/MEMORY +<br/>SKILL.md 渐进摘要"]
        RUNNER["AgentRunner<br/>多轮推理 + 畸形 JSON 自纠"]
        DISPATCH["OutboundDispatcher<br/>按 Channel 独立分发"]
        REG["Tool Registry<br/>Schema校验 · 确认门禁 · 审计"]
        MCP_B["MCP Bridge<br/>stdio / Streamable HTTP"]
    end

    subgraph Storage["双轨持久化 (~/.tars)"]
        SQLITE["SQLite (modernc.org/sqlite)<br/>todos · ocr_docs · memories(FTS5) · audit_log"]
        WS["Workspace 软记忆 (os.Root)<br/>SOUL.md · USER.md · MEMORY.md<br/>skills/*/SKILL.md · sessions/*.json"]
    end

    subgraph Workers["隔离 Python (uv) Workers"]
        W_OCR["ocr_mcp.py (stdio 按需)<br/>RapidOCR"]
        W_TTS["tts_mcp.py (stdio 常驻)<br/>英 Kokoro + 中 Matcha/Vocos"]
        W_STT["stt_mcp.py (stdio/HTTP)<br/>SenseVoice + KWS"]
        W_SW["mock_switch_mcp.py (HTTP)<br/>模拟开关 / 未来 ha_mcp.py"]
    end

    LLM["OpenAI 兼容 LLM 端点<br/>DeepSeek / MLX / Ollama / codex://local"]

    CLI --> BUS
    VOICE --> BUS
    CRON --> BUS
    SIRI -->|LAN/WG TLS + Bearer| SIRI_HTTP --> BUS
    HK -->|Loopback HTTP + Bearer| BRIDGE_HTTP --> BUS
    BRIDGE_HTTP -.->|异步状态同步 POST /state| HK

    BUS --> LOOP
    LOOP --> ROUTER
    LOOP --> CTX --> WS
    LOOP --> RUNNER --> LLM
    RUNNER --> REG
    REG --> SQLITE
    REG --> WS
    REG --> MCP_B
    ROUTER --> SQLITE

    MCP_B --> W_OCR
    MCP_B --> W_TTS
    MCP_B --> W_STT
    MCP_B --> W_SW

    LOOP --> BUS --> DISPATCH
    DISPATCH --> SIRI_HTTP
    DISPATCH --> CLI
```

---

## 3. 代码规模与模块地图

### 3.1 Go 主核（生产代码 21 文件，约 4,853 行；零 CGo）

| 模块路径 | 行数 | 职责说明 |
| :--- | ---: | :--- |
| `cmd/tars/main.go` | 318 | 入口、CLI 与 `--daemon` 无头模式切换、通道感知确认门禁、独立 `OutboundDispatcher`、优雅退出 |
| `internal/config/config.go` | 365 | 配置加载、环境变量覆盖（`TARS_SIRI_TOKEN` / `TARS_BRIDGE_TOKEN` / `ANTHROPIC_*`）、回环与内网 IP 安全校验、密钥脱敏 `Redact` |
| `internal/bus/bus.go` | 64 | `InboundMessage` / `OutboundMessage` / 带缓冲异步双队列 `MessageBus` |
| `internal/core/loop.go` | 251 | `AgentLoop` 外循环：按 `session_key` 分片互斥锁、会话历史清洗、中英文双向语言对齐、`mode: "voice"` 口语约束、元数据透传 |
| `internal/core/runner.go` | 112 | `AgentRunner` 内循环：单轮多步推理（默认 `max_iterations=8`）、畸形 tool JSON 转 `tool error` 自纠 |
| `internal/core/router.go` | 521 | `FastPathRouter`：零 LLM 确定性命令拦截、防重入节流冷却、统一静音真相源与 Bridge 异步推送、增强 `/briefing` 与 `/memory` |
| `internal/core/context.go` | 145 | `ContextBuilder`：拼装 `SOUL.md` / `USER.md` / `MEMORY.md`（8,000 字符上限）与 `SKILL.md` 渐进式披露 |
| `internal/core/cron.go` | 93 | 轻量定时调度：支持 Cron 表达式向 `Inbound` 投递合成消息，以及每日周期任务（如 TLS 证书过期检测） |
| `internal/provider/openai.go` | 191 | OpenAI 兼容 HTTP 客户端（默认 `temperature=0.2`、`reasoning_content` 兼容、畸形 `tool_calls` 容错解析） |
| `internal/provider/codex.go` | 178 | 本地 `codex://local` CLI Provider 适配 |
| `internal/store/sqlite.go` | 450 | 纯 Go SQLite（`modernc.org/sqlite`）：`todos`（含 `EnsureTodoOnce` 幂等写入）、`ocr_docs`、`memories` + FTS5/中文子串检索、`audit_log` 脱敏审计 |
| `internal/store/session.go` | 85 | JSON 会话滑动窗口持久化，自动对齐截断点避免产生孤立 `role: "tool"` 消息 |
| `internal/tools/registry.go` | 201 | `Tool` 接口、JSON Schema 基础校验、携带 `sessionKey` 上下文的确认门禁、耗时与审计记录 |
| `internal/tools/builtins.go` | 430 | `os.Root` 沙箱 `read_file`/`write_file`、`todo_*`、`save_ocr_doc`、`remember_fact`/`recall_memory`/`forget_memory`（自动同步 `MEMORY.md`）、时间与天气 |
| `internal/tools/weather.go` | 194 | 本地实时时钟与轻量免 Key 天气查询 |
| `internal/mcp/bridge.go` | 195 | Go 官方 `modelcontextprotocol/go-sdk` 客户端：支持 `stdio`（按需启停）与 `Streamable HTTP`（常驻）挂载进 `tools.Registry` |
| `internal/channel/base.go` | 41 | 通用外部通道接口与 fail-closed `allowFrom` 白名单校验 |
| `internal/channel/cli.go` | 185 | 终端交互通道、单 reader 避免确认死锁、可切换自动语音播报 |
| `internal/channel/voice.go` | 130 | 本地语音监听子进程管理与半双工暂停/恢复（播报时防回声自唤醒） |
| `internal/channel/bridge_http.go` | 344 | 协议无关智能家居回环桥接通道（`POST /internal/bridge/trigger`、`GET /internal/bridge/state`、异步反向推送） |
| `internal/channel/siri_http.go` | 460 | Siri / Apple Shortcuts HTTPS 通道（`POST /v1/ask`、TLS 1.2+、证书 30 天过期检测、30s 同步+无损转后台、`lang` 自动识别、脱敏访问日志） |

### 3.2 隔离 Python Workers 与运维脚本（约 2,130 行）

| 文件路径 | 行数 | 职责说明 |
| :--- | ---: | :--- |
| `workers/ocr_mcp.py` | 114 | RapidOCR MCP v2 Server（`stdio` 按需拉起，支持无权重诊断/dry-run） |
| `workers/tts_mcp.py` | 284 | 双引擎离线 TTS MCP Server：英文 `kokoro-onnx`（`af_heart`）、中文 `sherpa-onnx`（`matcha-icefall-zh-en` + `vocos-16khz-univ`），支持本机播放 |
| `workers/stt_mcp.py` | 274 | `sherpa-onnx` SenseVoice 转写 + `wake_words` KWS MCP Server |
| `workers/voice_listener.py` | 444 | 双语流式唤醒监听（中文 `wenetspeech-3.3M` + 英文 `gigaspeech-3.3M` 严格匹配 `hey + (tars\|tarz\|trs\|ts\|t)`）、自适应能量 VAD + 400ms 预录 |
| `workers/mock_switch_mcp.py` | 159 | 模拟智能开关 MCP Server（`switch_list` / `switch_get` / `switch_set`，持久化 `~/.tars/runtime/mock_switches.json`），支持 `stdio` 与 `streamable-http` |
| `workers/homekit_hap.py` | 474 | `HAP-python >= 6.0.1` 参考桥接 Worker：暴露 `TARS Bridge` + 3 个固定 `aid` 开关，严格强 PIN 校验、显式 `bind_ip` 与 `AsyncZeroconf(interfaces=[bind_ip])` |
| `workers/download_models.py` | 116 | 本地 ONNX 语音模型一键下载至 `~/.tars/models/` |
| `scripts/tars-ctl.sh` | 265 | 零系统污染的用户态全栈启停脚本（`up` / `down` / `restart` / `status` / `logs`） |

---

## 4. 核心执行链路设计

### 4.1 异步总线与无头常驻（`--daemon`）
- 所有输入源（CLI、Voice、Siri、Bridge、Cron）统一写入 `MessageBus.Inbound`（带缓冲 channel）。
- `OutboundDispatcher` 作为独立协程消费 `MessageBus.Outbound`：
  - `Channel == "siri"` → 投递至 `SiriServer.DeliverOutbound` 唤醒同步 HTTP 等待者（或走 `AsyncFallbackFunc`）。
  - 交互模式 → 投递至 `CLIChannel` 专用出站 channel 渲染并按需触发本地 TTS。
  - `--daemon` 无头模式 → 无需 TTY/`stdin`，优雅响应 `SIGINT`/`SIGTERM` 按序关闭所有服务。

### 4.2 前置 Fast-Path 确定性路由
在进入 LLM 推理前拦截高频确定性指令（零 Token 消耗、毫秒级响应）：
- `/help`、`/status`、`/quit`
- `/briefing`：带防重入冷却窗口，汇总本地时间、静音状态、未完成待办、最近 5 条长期记忆、最近 3 条 OCR 归档摘要
- `/todo list`、`/todo add <text>`、`/todo done <id>`
- `/memory [query]`：零 LLM 检索个人长期记忆
- `/ocr <path>`、`/ocr inbox`（带防重入冷却与内容哈希幂等去重）
- `/say <text>`、`/voice [on|off]`、`/tts mute [on|off]`（维护 `~/.tars/runtime/tts_muted.flag` 真相源并异步向 Bridge 推送状态变更）

### 4.3 双轨记忆与渐进式 Skill 披露
- **硬状态（SQLite）**：
  - `todos`：待办列表，支持 `EnsureTodoOnce(dedupKey, content)` 幂等插入（如 TLS 到期提醒防刷屏）。
  - `ocr_docs`：以 `doc_hash` 为唯一键幂等存储解析摘要。
  - `memories` + `memories_fts`（FTS5 虚拟表 + 同步触发器）：通过 `remember_fact` / `recall_memory` / `forget_memory` 管理个人长期事实；检索融合 FTS5 BM25 与中文子串 `LIKE` 匹配。
  - `audit_log`：每次工具调用自动记录会话、工具名、脱敏参数摘要、状态与耗时。
- **软记忆与技能披露（`~/.tars/workspace`）**：
  - `SOUL.md`、`USER.md`、`memory/MEMORY.md` 拼入 System Prompt；`remember_fact`/`forget_memory` 自动把最新记忆同步到 `MEMORY.md` 的 `<!-- tars:auto-memories:start/end -->` 标记块中，保留人工编写内容且总长严格控制在 8,000 字符上限内。
  - `skills/*/SKILL.md` 仅 `always: true` 注入正文，其余技能仅输出单行摘要与相对路径，由模型按需调用沙箱 `read_file` 读取。

---

## 5. 外部协议与隔离接口契约

### 5.1 协议无关智能家居 Bridge（`internal/channel/bridge_http.go`）
Go 主核完全不感知 HAP、Matter 或 Home Assistant，仅实现回环 HTTP 契约（请求体上限 `64 KiB`、`ConstantTimeCompare` Bearer 鉴权）：
- **`POST /internal/bridge/trigger`**（Worker → Go）：仅接收 `source`（需命中 `bridge.allowed_sources`）与语义 `action` 白名单（`briefing` / `ocr_inbox` / `mute_on` / `mute_off`），绝不透传自由文本；冷却期内返回 `200 + throttled: true`，队列满返回 `503` 非阻塞。
- **`GET /internal/bridge/state`**（Worker → Go）：返回当前统一状态 `{"ok": true, "states": {"muted": bool}, "updated_at": "..."}`。
- **`POST <sync_target.url>`**（Go → Worker）：静音状态实际变更时异步广播，跳过同 `origin` 目标防回环，单目标超时 `sync_timeout_ms`（默认 `1500ms`），失败降级不阻塞主循环。
- **演进路径**：未来替换 `workers/homekit_hap.py` 为 `matter.js` 或接入 Home Assistant，仅修改 `config.json` 的 `bridge.allowed_sources` 与 `bridge.sync_targets`，Go 主核零代码改动。

### 5.2 Siri / Apple Shortcuts 接口（`internal/channel/siri_http.go`）
- **`POST /v1/ask`**（请求体上限 `1 MiB`、Bearer Token 常量时间校验）：
  - 入参：`{"text": "...", "session": "siri:iphone", "mode": "voice"}`（自动对 `siri:` 会话前缀去重）。
  - 响应：`{"ok": true, "async": false, "request_id": "...", "lang": "zh", "reply": "..."}`（`lang` 由回复文本自动识别 `"zh" | "en"`，供 iPhone 快捷指令自动切换中英文朗读音色）。
  - 同步与异步切换：默认同步等待 `30s`；超时或客户端提前断开时，原子清理 `pending`（容量为 1 的缓冲 channel，杜绝泄漏与发送阻塞），**不取消后台 `AgentLoop`**，完成后通过 `AsyncFallbackFunc` 记录审计并预留异步通知通道挂载点。
  - 证书守护：支持 Go 原生 TLS 1.2+，并在启动时与每 24 小时执行 `CheckCertExpiry`，剩余 ≤ 30 天或已过期时幂等插入 `[TLS提醒]` 待办。

---

## 6. 插件化扩展规范（Out-of-Process Plugin Spec）

为了在保持 **Go 主核零 CGo、单二进制、ARM64 静态交叉编译** 的同时支持任意语言扩展能力，TARS 采用**进程外插件模型**（严禁使用 Go `.so` 动态插件）。

### 6.1 三类标准插件形态
1. **Skill 插件（零代码）**：放置于 `~/.tars/workspace/skills/<name>/SKILL.md`（或插件包内 `skills/`），通过 `ContextBuilder` 渐进披露。
2. **MCP 工具插件（任意语言）**：遵循 MCP 协议（`stdio` 按需启停 或 `Streamable HTTP` 常驻），可使用 Python、Node.js/TypeScript、Go、Rust 等任意语言实现。
3. **Bridge 事件插件（任意语言）**：常驻边缘适配器，通过 5.1 节的回环 HTTP 契约（`/internal/bridge/trigger`、`/internal/bridge/state`、`/state`）与主核双向通信。

### 6.2 标准插件目录与清单（`~/.tars/plugins/<name>/plugin.json`）
单个插件为自包含目录（放入即安装、删目录即卸载，零系统污染）：

```json
{
  "name": "home-assistant",
  "version": "0.1.0",
  "enabled": true,
  "kind": "mcp",
  "transport": "stdio",
  "command": "./run.sh",
  "args": [],
  "on_demand": false,
  "requires_confirm": false,
  "env_allowlist": ["HA_URL", "HA_TOKEN"],
  "skills_dir": "./skills"
}
```

### 6.3 插件安全与管理约束
- **最小环境变量白名单（`env_allowlist`）**：拉起插件子进程时清空默认继承环境，仅保留必要系统变量（`PATH`、`HOME`、`LANG`、`TMPDIR`）与清单显式声明的变量，杜绝插件窃取主核 LLM API Key / Siri Token / Bridge Token。
- **统一安全裁决**：所有插件工具必须经过主核 `tools.Registry` 的 Schema 校验、通道感知 `RequiresConfirm()` 确认门禁与 SQLite `audit_log` 脱敏审计。
- **轻量本地管理 CLI（规划中）**：提供 `tars plugin list / enable / disable / doctor` 扫描本地插件目录并校验契约，不引入远程自动下载执行的插件市场。

---

## 7. 安全不变量（Fail-Closed 清单）

1. **监听边界校验**：
   - `bridge.listen_addr` 与 `bridge.sync_targets[].url` 强制校验为回环地址（防 SSRF / 局域网暴露）。
   - `siri.listen_addr` 拒绝 `:port` / `0.0.0.0` / `::` 与公网 IP，仅允许私有内网 / CGNAT WireGuard / 回环静态 IP；非回环未配 TLS 时默认拒绝启动（除非显式 `allow_insecure_http: true`）。
2. **Fail-Closed 鉴权与白名单**：Token 为空即拒绝启用接口；`BaseChannel` 的 `allowFrom` 为空默认拒绝全部外部消息；Bridge 接口仅允许静态动作白名单，彻底阻断 Prompt 注入。
3. **沙箱文件隔离**：`read_file` / `write_file` 基于 Go `os.Root` 实现内核级目录约束，阻止 `..` 路径穿越与软链接逃逸。
4. **通道感知确认门禁**：所有声明 `RequiresConfirm() == true` 的高危工具（`write_file`、`todo_done`、`forget_memory`），在 `--daemon` 模式或任意非 `cli:` 远程通道下立即 fail-closed 拒绝，杜绝远程越权与 `stdin` 挂死。
5. **敏感信息零落盘/零日志**：LLM API Key、Bridge Token、Siri Token 通过 `config.Redact` 在错误、访问日志与 SQLite `audit_log`/`memories` 中统一脱敏；HomeKit 配对 PIN 仅在无状态文件首次启动时打印一次。
6. **无任意 Shell 执行工具**：默认不提供 `exec` 工具。
7. **宿主机零污染**：所有 Python 依赖隔离在 `workers/.venv/`（`uv`），运行期状态与日志集中在 `~/.tars/runtime/`（`0700`），不强依赖系统级 `systemd` 或全局包。

---

## 8. 运行与部署方式

### 8.1 用户态一键启停（推荐，零系统污染）
```bash
cd /path/to/tars
make up        # 按序拉起 mock_switch -> tars --daemon -> homekit
make status    # 查看运行状态与监听地址
make logs      # 跟踪主核日志（或 ./scripts/tars-ctl.sh logs homekit）
make restart   # 优雅重启全栈
make down      # 逆序 SIGTERM 停止全栈
```

### 8.2 树莓派 5（ARM64）静态交叉编译与可选 systemd
```bash
make build-arm64   # 产出 bin/tars-linux-arm64 (CGO_ENABLED=0 GOOS=linux GOARCH=arm64)
```
- 仓库 `deploy/systemd/` 提供可选模板（`tars.service`、`tars-homekit.service`、`tars-switch-mcp.service`），仅在树莓派需要开机自启时按需选用。
- 树莓派防火墙仅放行家庭内网 `UDP 5353`（mDNS）与 `TCP 51826`（HAP），禁止暴露 `127.0.0.1:8788/8789`。
