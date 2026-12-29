# TARS System Design & Architecture

> **English** | [中文](architecture_zh.md)  
> Last updated: 2026-12-27  
> Target platforms: macOS Apple Silicon (local development & multimodal inference) / Raspberry Pi 5 Ubuntu 24.04 ARM64 (24/7 operation)

---

## 1. Project Positioning & Core Philosophy

**TARS** is a local-first personal AI assistant inspired by the pragmatic tactical robot from *Interstellar* — calm, direct, honest, efficient, with understated dry humor.

Following a minimalist kernel principle, TARS adopts a hybrid **"Pure Go Zero-CGo Single-Binary Core + Isolated Python (`uv`) Workers"** architecture:

1. **Minimalist, Zero-CGo Core**: The Go binary owns message routing, session serialization, memory ledgers, security guardrails, and protocol bridges. It strictly maintains static cross-compilation (`CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/tars`) with zero C dependencies, zero HAP/Matter libraries, and no bloated orchestration frameworks.
2. **Process-Isolated Heavy Capabilities**: Local multimodal models (OCR, TTS, STT, KWS wake-word detection) and smart-home protocol stacks (HomeKit HAP, future Matter / Home Assistant) run as isolated external processes (with Python workers confined to `workers/.venv` via `uv`). They communicate exclusively via **MCP** or a **loopback HTTP contract**, never polluting the Go core or the host OS.
3. **Declarative Extensibility**: New devices, tools, or edge bridges are attached declaratively via `~/.tars/config.json` or `~/.tars/plugins/*/plugin.json` with zero Go core code changes.
4. **Fail-Closed by Default**: Empty tokens refuse to start, empty `allowFrom` lists deny all external messages, high-risk tools are blocked immediately on headless/remote channels, file tools are confined to the workspace via `os.Root`, and logs/databases redact secrets automatically.

---

## 2. High-Level Architecture

```mermaid
flowchart LR
    subgraph Ingress["Local & Remote Ingress Channels"]
        CLI["CLI Terminal<br/>channel/cli.go"]
        VOICE["Local Voice Wake & STT<br/>workers/voice_listener.py"]
        SIRI["iPhone / HomePod Siri<br/>Apple Shortcuts HTTPS"]
        HK["Apple Home / HomeKit<br/>workers/homekit_hap.py"]
        CRON["Cron Scheduler<br/>core/cron.go"]
    end

    subgraph Core["TARS Pure Go Core (CGO_ENABLED=0)"]
        SIRI_HTTP["Siri HTTP(S) Server<br/>channel/siri_http.go<br/>POST /v1/ask"]
        BRIDGE_HTTP["Protocol-Agnostic Bridge<br/>channel/bridge_http.go<br/>127.0.0.1:8788"]
        BUS["MessageBus<br/>Buffered Inbound / Outbound"]
        LOOP["AgentLoop<br/>64-Shard Session Locks<br/>Serial per Session · Concurrent Across"]
        ROUTER["FastPathRouter<br/>Zero-LLM Deterministic Commands"]
        CTX["ContextBuilder<br/>SOUL/USER/MEMORY +<br/>Progressive SKILL.md Summary"]
        RUNNER["AgentRunner<br/>Multi-Step Loop + Malformed JSON Repair"]
        DISPATCH["OutboundDispatcher<br/>Channel-Aware Fan-Out"]
        REG["Tool Registry<br/>Schema Check · Confirm Gate · Audit"]
        MCP_B["MCP Bridge<br/>stdio / Streamable HTTP + Reconnect"]
    end

    subgraph Storage["Dual-Track Persistence (~/.tars)"]
        SQLITE["SQLite WAL + FTS5 (modernc.org/sqlite)<br/>todos · knowledge_docs/chunks · memories · audit_log"]
        WS["Workspace Soft Memory (os.Root)<br/>SOUL.md · USER.md · MEMORY.md<br/>skills/*/SKILL.md · archive/ · sessions/*.json"]
    end

    subgraph Workers["Isolated Out-of-Process Workers / Plugins"]
        W_OCR["ocr_mcp.py (stdio on-demand)<br/>PyMuPDF Tables + RapidOCR + DOCX"]
        W_TTS["tts_mcp.py (stdio persistent)<br/>EN Kokoro + ZH Matcha/Vocos + flock/tts_stop"]
        W_STT["stt_mcp.py (stdio/HTTP)<br/>SenseVoice + Long-Audio Timestamps"]
        W_SHIM["openai_cli_shim.py (optional)<br/>CLI-to-OpenAI Adapter"]
        W_PLG["examples/plugins/* (weather, mock_switch)<br/>Declarative ~/.tars/plugins/*"]
    end

    LLM["OpenAI-Compatible LLM Endpoint<br/>DeepSeek / MLX / Ollama / codex://local"]

    CLI --> BUS
    VOICE --> BUS
    CRON --> BUS
    SIRI -->|LAN/WG TLS + Bearer| SIRI_HTTP --> BUS
    HK -->|Loopback HTTP + Bearer| BRIDGE_HTTP --> BUS
    BRIDGE_HTTP -.->|Async State Sync POST /state| HK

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
    MCP_B --> W_PLG

    LOOP --> BUS --> DISPATCH
    DISPATCH --> SIRI_HTTP
    DISPATCH --> CLI
```

---

## 3. Codebase Size & Module Map

### 3.1 Go Core (Zero CGo, 2 Direct Dependencies)

| Module Path | Responsibility |
| :--- | :--- |
| `cmd/tars/main.go` | Entry point, `init` / `plugin` / `backup` / `restore` subcommands, interactive CLI, `--web`, `--daemon`, channel-aware confirmation gate, independent `OutboundDispatcher`, graceful shutdown |
| `internal/config/config.go` | Config loader, env overrides (`TARS_WEB_TOKEN`, `TARS_SIRI_TOKEN`, `TARS_BRIDGE_TOKEN`, `ANTHROPIC_*`), loopback & private-IP validators, `Redact` secret scrubber, minimal `SanitizedEnv` builder |
| `internal/bus/bus.go` | `InboundMessage`, `OutboundMessage`, buffered dual-queue `MessageBus` |
| `internal/core/loop.go` | `AgentLoop` outer loop: 64-shard session mutexes, concurrency semaphore (16), per-turn timeout, SSE streaming, history sanitization, bilingual language matching, `mode: "voice"` formatting |
| `internal/core/runner.go` | `AgentRunner` inner loop: multi-turn tool calls (`max_iterations=8`), streaming deltas, malformed tool JSON self-correction, empty `tool_call.id` backfill, 16,000-rune output truncation |
| `internal/core/router.go` | `FastPathRouter`: zero-LLM command interceptor (`/kb`, `/ingest`, `/briefing`, `/memory`, `/ocr`, `/tts mute`, `/mode`), anti-reentrancy cooldowns, unified mute truth source & Bridge sync |
| `internal/core/context.go` | `ContextBuilder`: assembles `SOUL.md`, `USER.md`, `MEMORY.md` (8,000-char cap), and progressive `SKILL.md` disclosure across workspace and plugin `skills_dir` roots |
| `internal/core/mode.go` & `guardrail.go` | Generic continuous skill mode controller (`进入/退出 <skill> 模式`, dynamic alias exit, natural goodbye) and universal `SKILL.md` guardrail engine (`tools: none`, `isolated_history`, `locked_sessions`, hot-reloading `blocklist_file`) |
| `internal/core/ingest.go` | Unified document/image/audio ingestor with page/timestamp chunking, SHA-256 deduplication, `archive/YYYY-MM/` storage, and inbox watcher |
| `internal/core/cron.go` | Lightweight scheduler injecting synthetic `InboundMessage`s and running periodic Go maintenance tasks (e.g., daily TLS cert expiry check) |
| `internal/provider/openai.go` | OpenAI-compatible HTTP + SSE streaming client (`temperature=0.2`, `reasoning_content` pass-through, tolerant `tool_calls` JSON parser) |
| `internal/provider/codex.go` | Built-in reference `codex://local` CLI provider adapter |
| `internal/store/sqlite.go`, `memory.go`, `knowledge.go` | Pure-Go SQLite WAL + FTS5 (`modernc.org/sqlite`): `todos` (with idempotent `EnsureTodoOnce`), traceable `knowledge_docs` / `doc_chunks` with CJK bigram hybrid search, `memories`, redacted `audit_log` |
| `internal/store/backup.go` | Atomic `VACUUM INTO` online backup (`0600` `.tar.gz` + SHA-256 `manifest.json`) and traversal-safe verified restore |
| `internal/store/session.go` | Sliding-window JSON session store with orphan-`tool` boundary alignment and session listing |
| `internal/tools/registry.go` | `Tool` interface, JSON Schema validation, context-carrying confirmation gate (`SessionKeyFromContext`), timing & audit logging |
| `internal/tools/builtins.go` | `os.Root`-confined `read_file`/`write_file`, `get_current_time`, `todo_*`, `remember_fact`/`recall_memory`/`forget_memory` (auto-synced to `MEMORY.md`), `search_knowledge`/`list_knowledge_docs`/`ingest_note` |
| `internal/web/` | Embedded responsive PWA Web Console (`go:embed`, zero Node runtime): SSE streaming, Stop Generation / Stop Audio, multi-session switcher, inline `<audio>` timestamp jump, doc reindex/delete, backup trigger, live `tars-agent` privacy status & custom PII sync, native TLS 1.2+ |
| `internal/mcp/bridge.go` | Official Go `modelcontextprotocol/go-sdk` client supporting on-demand `stdio`, persistent `stdio`/`Streamable HTTP` with automatic reconnect, and `SanitizedEnv` secret isolation |
| `internal/plugin/plugin.go` | Declarative out-of-process plugin discovery (`~/.tars/plugins/*/plugin.json`), path confinement validation, enable/disable persistence, and `doctor` diagnostics |
| `internal/channel/base.go`, `cli.go`, `voice.go` | Channel contract, fail-closed `allowFrom`, interactive CLI, and half-duplex wake-word voice bridge |
| `internal/channel/bridge_http.go` | Protocol-agnostic loopback smart-home ingress (`POST /internal/bridge/trigger`, `GET /internal/bridge/state`) and async reverse state push |
| `internal/channel/siri_http.go` | Pure stdlib Siri / Apple Shortcuts HTTPS server (`POST /v1/ask`), native TLS 1.2+, 30-day idempotent cert expiry check, 30s sync wait + lossless async fallback, `lang` auto-detection, redacted access logs |

### 3.2 Isolated Python Workers, Example Plugins & User-Space Scripts

| File Path | Responsibility |
| :--- | :--- |
| `workers/ocr_mcp.py` | Table-aware PyMuPDF PDF + RapidOCR scanned fallback + stdlib DOCX MCP server (`stdio` on-demand) |
| `workers/tts_mcp.py` | Dual-engine offline TTS MCP server (`kokoro-onnx` EN + `sherpa-onnx` ZH) with cross-process `flock` single-channel playback lock and `tts_stop` |
| `workers/stt_mcp.py` | `sherpa-onnx` SenseVoice transcription + long-audio `[MM:SS-MM:SS]` timestamped segmentation (`stt_transcribe_long`) |
| `workers/voice_listener.py` | Dual-KWS streaming wake listener (`wenetspeech-3.3M` + `gigaspeech-3.3M`), continuous mode, adaptive energy VAD + 400ms pre-roll |
| `workers/homekit_hap.py` | Reference `HAP-python >= 6.0.1` Bridge worker exposing `TARS Bridge` + 3 fixed-`aid` switches, strong PIN validation, explicit `bind_ip`, and `AsyncZeroconf(interfaces=[bind_ip])` |
| `workers/openai_cli_shim.py` | Zero-dependency OpenAI-compatible HTTP shim wrapping local AI CLIs (`codex`, `claude`, `gemini`, `kiro`, `custom`, `mock`) |
| `workers/download_models.py` | One-command downloader for local ONNX voice weights into `~/.tars/models/` |
| `examples/plugins/weather/` & `examples/plugins/mock_switch/` | Reference declarative MCP plugins (`plugin.json` + Python MCP servers) demonstrating out-of-process extension |
| `scripts/tars-kit.sh` & `scripts/tars-ctl.sh` | Zero-system-pollution user-space lifecycle and ARM64 cross-compile packaging scripts |

---

## 4. Core Execution Flows

### 4.1 Dual-Queue Bus & Headless Daemon (`--daemon`)
- All inputs (CLI, Voice, Siri, Bridge, Cron) publish into `MessageBus.Inbound`.
- An independent `OutboundDispatcher` goroutine consumes `MessageBus.Outbound`:
  - `Channel == "siri"` → routes to `SiriServer.DeliverOutbound` to fulfill the synchronous HTTP waiter (or invoke `AsyncFallbackFunc`).
  - Interactive CLI mode → forwards to `CLIChannel`'s dedicated outbound channel for rendering and optional local TTS playback.
  - `--daemon` headless mode → runs cleanly without a TTY/`stdin`, optionally speaks non-muted Bridge briefings via local TTS, and shuts down all goroutines cleanly on `SIGINT`/`SIGTERM`.

### 4.2 Deterministic Fast-Path Router
Intercepts high-frequency deterministic commands before invoking the LLM (zero tokens, sub-millisecond local response):
- `/help`, `/status`, `/quit`
- `/briefing`: throttled against rapid re-triggers; aggregates local time, mute state, pending todos, latest 5 memories, and latest 3 OCR docs
- `/todo list`, `/todo add <text>`, `/todo done <id>`
- `/memory [query]`: zero-LLM personal memory search
- `/ocr <workspace-path>`, `/ocr inbox` (workspace-confined + raw-file SHA-256 dedup)
- `/say <text>`, `/voice [on|off]`, `/tts mute [on|off]` (maintains `~/.tars/runtime/tts_muted.flag` and asynchronously broadcasts mute state to Bridges)

### 4.3 Dual-Track Memory & Progressive Skill Disclosure
- **Hard State (SQLite)**:
  - `todos`: task ledger with `EnsureTodoOnce(dedupKey, content)` for idempotent system reminders (such as TLS expiry warnings).
  - `ocr_docs`: deduplicated by `doc_hash`.
  - `memories` + `memories_fts` (FTS5 virtual table with sync triggers): managed via `remember_fact`, `recall_memory`, and `forget_memory`; search combines FTS5 BM25 with Chinese substring `LIKE` matching.
  - `audit_log`: records every tool call's timestamp, session, tool name, redacted argument summary, status, and duration.
- **Soft Memory & Skills (`~/.tars/workspace`)**:
  - `SOUL.md`, `USER.md`, and `memory/MEMORY.md` are assembled into the system prompt. `remember_fact` / `forget_memory` automatically project recent facts into `<!-- tars:auto-memories:start/end -->` markers inside `MEMORY.md`, preserving manual notes while staying under the 8,000-character budget.
  - `skills/*/SKILL.md` injects full content only when `always: true`; all other skills appear as a single-line path + description summary so the model calls sandboxed `read_file` only when needed.

---

## 5. External Protocol & Isolation Contracts

### 5.1 Protocol-Agnostic Smart-Home Bridge (`internal/channel/bridge_http.go`)
The Go core has zero knowledge of HAP, Matter, or Home Assistant. It implements a loopback-only JSON HTTP contract (`64 KiB` body cap, `ConstantTimeCompare` Bearer auth):
- **`POST /internal/bridge/trigger`** (Worker → Go): accepts only allowlisted `source` values (`bridge.allowed_sources`) and static semantic `action` IDs (`briefing`, `ocr_inbox`, `mute_on`, `mute_off`) — never arbitrary text. Returns `202` when accepted, `200 + throttled: true` during cooldown, `401`/`403` on auth/allowlist failure, and `503` if the inbound queue is full.
- **`GET /internal/bridge/state`** (Worker → Go): returns `{"ok": true, "states": {"muted": bool}, "updated_at": "..."}` for startup/reconnect alignment.
- **`POST <sync_target.url>`** (Go → Worker): asynchronously broadcasts state changes, skipping targets whose `name == origin` to prevent feedback loops, bounded by `sync_timeout_ms` (default `1500ms`).
- **Evolution Path**: Replacing `workers/homekit_hap.py` with `matter.js` or integrating Home Assistant requires editing only `config.json` (`bridge.allowed_sources` and `bridge.sync_targets`) — **zero Go code changes**.

### 5.2 Siri / Apple Shortcuts Interface (`internal/channel/siri_http.go`)
- **`POST /v1/ask`** (`1 MiB` body cap, constant-time Bearer auth):
  - Request: `{"text": "...", "session": "siri:iphone", "mode": "voice"}` (deduplicates `siri:` session prefix automatically).
  - Response: `{"ok": true, "async": false, "request_id": "...", "lang": "zh", "reply": "..."}` (`lang` reports `"zh"` or `"en"` for automatic bilingual TTS voice selection in Shortcuts).
  - Sync/Async Handoff: waits synchronously up to `30s`; on timeout or early client disconnect, atomically removes the `cap=1` `pending` slot without canceling the background `AgentLoop` turn, delivering late results to `AsyncFallbackFunc`.
  - Certificate Guard: native Go TLS 1.2+ with `CheckCertExpiry` at startup and every 24 hours, idempotently inserting a `[TLS提醒]` todo when <= 30 days remain or expired.

---

## 6. Out-of-Process Plugin Specification

To support multi-language extensions while preserving a zero-CGo static Go core, TARS uses **out-of-process plugins** (Go `.so` plugins are explicitly avoided).

### 6.1 Three Standard Plugin Kinds
1. **Skill Plugin (zero-code)**: `SKILL.md` files placed under `~/.tars/workspace/skills/` or a plugin's `skills_dir`, progressively disclosed by `ContextBuilder`.
2. **MCP Tool Plugin (any language)**: exposes tools over MCP (`stdio` on-demand or `Streamable HTTP` persistent) written in Python, Node.js/TypeScript, Go, Rust, or Shell.
3. **Bridge Event Plugin (any language)**: persistent edge adapter speaking the Section 5.1 loopback HTTP contract.

### 6.2 Plugin Directory & Manifest (`~/.tars/plugins/<name>/plugin.json`)
Each plugin is a self-contained folder (drop in to install, delete folder to uninstall — zero host pollution):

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

### 6.3 Plugin Security & CLI Management
- **Minimal Environment Allowlist (`env_allowlist`)**: Subprocesses never inherit core environment secrets; only minimal OS variables (`PATH`, `HOME`, `LANG`, `LC_*`, `TMPDIR`, etc.) plus explicitly allowlisted keys are passed via `config.SanitizedEnv`.
- **Centralized Security Enforcement**: Every plugin tool still passes through `tools.Registry` schema checks, channel-aware `RequiresConfirm()` gates, and redacted `audit_log`.
- **Lightweight Local CLI**: `tars plugin list | enable <name> | disable <name> | doctor` (local directory inspection only — no remote auto-downloading marketplace).

---

## 7. Security Invariants (Fail-Closed Checklist)

1. **Strict Network Binding**:
   - `bridge.listen_addr` and `bridge.sync_targets[].url` must validate as loopback addresses (anti-SSRF).
   - `siri.listen_addr` rejects wildcards (`:port`, `0.0.0.0`, `::`) and public IPs, allowing only explicit private LAN / WireGuard CGNAT / loopback IPs; non-loopback plaintext HTTP is rejected unless `allow_insecure_http: true` is explicitly set.
2. **Fail-Closed Auth & Allowlists**: Empty tokens disable endpoints; empty `BaseChannel.allowFrom` denies all external messages; Bridge ingress accepts only static semantic actions (zero prompt injection).
3. **Filesystem Confinement**: `read_file` / `write_file` use kernel-enforced `os.Root`; `/ocr` enforces `filepath.EvalSymlinks` + `filepath.Rel` workspace confinement.
4. **Channel-Aware Confirmation Gate**: Destructive tools declaring `RequiresConfirm() == true` (`write_file`, `forget_memory`) fail closed immediately in `--daemon` mode or on any non-`cli:` remote session.
5. **Subprocess Secret Isolation & Redaction**: Core secrets never leak into worker environments (`SanitizedEnv`), error messages, access logs, SQLite `audit_log`, or `memories` (`config.Redact`). HomeKit PINs print only once on initial setup.
6. **No Arbitrary Shell Tool**: No built-in `exec` tool is exposed to the LLM.
7. **Zero Host Pollution**: Python deps live strictly in `workers/.venv` (`uv`), runtime state/logs live in `~/.tars/runtime/` (`0700`), and `systemd` units are strictly optional.

---

## 8. Operations & Deployment

### 8.1 User-Space One-Command Control (Recommended, Zero Host Pollution)
```bash
cd /path/to/tars
make up        # Start mock_switch -> tars --daemon -> homekit in order
make status    # Show running status, PIDs, endpoints, and log paths
make logs      # Follow core logs (or ./scripts/tars-ctl.sh logs homekit)
make restart   # Graceful restart
make down      # Reverse-order SIGTERM shutdown
```

### 8.2 Raspberry Pi 5 (ARM64) Static Build & Optional `systemd`
```bash
make build-arm64   # Produces bin/tars-linux-arm64 (CGO_ENABLED=0 GOOS=linux GOARCH=arm64)
```
- Optional hardened templates are provided under `deploy/systemd/` (`tars.service`, `tars-homekit.service`, `tars-switch-mcp.service`) for 24/7 Linux servers.
- Restrict Raspberry Pi `ufw` rules strictly to your home LAN CIDR (`UDP 5353` for mDNS, `TCP 51826` for HAP, `TCP 8787` for Siri HTTPS); never expose loopback ports `127.0.0.1:8788/8789`.
