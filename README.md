# TARS

> Calm, honest, efficient local tactical AI assistant & privacy vault with understated dry humor.

**Architecture**: Pure Go zero-CGo single binary core (`tars`, 2 direct dependencies: `modernc.org/sqlite` + `modelcontextprotocol/go-sdk`) + isolated Python (`uv`) MCP multimodal workers (`workers/`). Designed for local inference on Apple Silicon (macOS ARM64) and 24/7 operation on Raspberry Pi 5 (Ubuntu 24.04 ARM64).

**Docs**:
- Installation, Usage & Deployment Guide: [`docs/guide.md`](docs/guide.md) ([中文](docs/guide_zh.md))
- System Design & Architecture: [`docs/architecture.md`](docs/architecture.md) ([中文](docs/architecture_zh.md))

---

## Core Capabilities

- **Traceable Local Knowledge Vault (SQLite WAL + FTS5 + CJK Bigram Hybrid Search)**:
  - Drop `.txt`, `.md`, `.docx`, `.pdf` (table-aware PyMuPDF + RapidOCR scanned fallback), images, or long audio recordings (`.m4a`/`.mp3`/`.wav`/`.webm` -> offline SenseVoice `[MM:SS-MM:SS]` timestamps) into `workspace/inbox/` or upload via Web UI.
  - Files are automatically indexed with exact page/section/timestamp locators, archived under `workspace/archive/YYYY-MM/`, and deduplicated by SHA-256.
- **Embedded Responsive Web Console (PWA, Zero Node Runtime)**:
  - Compiled directly into `bin/tars` via `go:embed` (`./bin/tars --web`).
  - SSE token streaming with live tool-call traces, **Stop Generation** & **Stop Audio Playback**, persistent multi-session switcher, XSS-safe Markdown table/code rendering, **inline `<audio>` player with clickable `[MM:SS]` timestamp jump**, document preview/reindex/delete/download, native TLS 1.2+ (unlocking mobile LAN/WireGuard mic recording), and live `tars-agent` privacy-gateway integration.
- **Generic `SKILL.md` Guardrail Engine & Declarative Plugins**:
  - Progressive disclosure for user-defined `workspace/skills/*/SKILL.md` (zero vertical prompts compiled into the Go binary).
  - Any `SKILL.md` can declare universal safety policies in YAML frontmatter: `tools: none`, `isolated_history: true`, `locked_sessions`, and hot-reloading `blocklist_file` (editable live via `/api/blocklists`).
  - Out-of-process declarative plugins under `~/.tars/plugins/*/plugin.json` (`tars plugin list|enable|disable|doctor`; see reference plugins in [`examples/plugins/`](examples/plugins/)).
- **Atomic Online Backup & Verified Restore**:
  - `tars backup` uses SQLite `VACUUM INTO` hot snapshots + full SHA-256 `manifest.json` (`0600` `.tar.gz`, excluding API keys).
  - `tars restore <backup.tar.gz>` verifies every checksum and blocks tar path traversal / symlinks before committing.
- **Multimodal & Smart-Home Channels**:
  - Local microphone wake-word (`hey tars` / `塔斯`) + continuous voice skill switching + dual-engine bilingual TTS (`Kokoro af_heart` + `Matcha-Vocos`) with cross-process `flock` single-channel playback lock and `tts_stop`.
  - Protocol-agnostic loopback HomeKit/Matter Bridge (`internal/channel/bridge_http.go`) and native HTTPS Siri / Apple Shortcuts endpoint (`POST /v1/ask`).

---

## Quick Start

```bash
# 1. Build Go core
make build

# 2. Initialize ~/.tars/config.json and ~/.tars/workspace
./bin/tars init

# 3. Run interactive CLI + embedded Web Console (http://127.0.0.1:8790)
./bin/tars --web
```

### Zero-API-Key Local Testing Options

1. **Built-in Codex CLI provider** (zero extra processes):
   ```bash
   TARS_LLM_BASE_URL=codex://local ./bin/tars --web
   ```
2. **External OpenAI-compatible CLI Shim** (zero third-party Python packages; supports `mock`, `codex`, `claude`, `gemini`, `kiro`, or `--backend custom`):
   ```bash
   # Terminal 1: start loopback shim on config.example.json's default 127.0.0.1:8080/v1
   python3 workers/openai_cli_shim.py --backend mock    # or claude / gemini / kiro / codex

   # Terminal 2: launch TARS
   ./bin/tars --web
   ```

Override config or credentials via flags or environment variables:
- `TARS_CONFIG`, `TARS_WORKSPACE`, `TARS_DB_PATH`, `TARS_DEFAULT_SKILL` (`--skill <name>`)
- `TARS_LLM_BASE_URL`, `TARS_LLM_MODEL`, `TARS_LLM_API_KEY` (or `OPENAI_API_KEY`)
- `TARS_WEB_TOKEN`, `TARS_SIRI_TOKEN`, `TARS_BRIDGE_TOKEN`

---

## Fast-Path Commands (Zero LLM Calls)

- `/help` — Show command list
- `/status` — Show LLM endpoint, workspace, mounted MCP tool count, and `SOUL.md` parameters
- `/briefing` — Quick local briefing (time + pending todos + recent memories + archived docs)
- `/kb [query]` — Search traceable local knowledge vault with exact file + page/timestamp citations
- `/ingest <path>` — Extract, archive (`workspace/archive/YYYY-MM/`), and index a workspace file
- `/todo list` | `/todo add <text>` | `/todo done <id>` — SQLite todo ledger
- `/memory [query]` — Search saved personal long-term memories
- `/mode enter <skill>` | `/mode exit` | `/mode status` — Switch continuous voice/text skill mode
- `/ocr <path>` | `/ocr inbox` — Run mounted OCR MCP worker
- `/say <text>` | `/tts mute [on|off]` | `/voice [on|off]` — Local TTS playback & mute controls

---

## Backup, Restore & Developer Hardware Kit (Raspberry Pi 5)

```bash
# Online atomic backup & verified restore
./bin/tars backup
./bin/tars restore ~/.tars/backups/tars-vault-YYYYMMDD-HHMMSS.tar.gz

# User-space daemon manager (macOS & Raspberry Pi 5, zero sudo)
./scripts/tars-kit.sh start
./scripts/tars-kit.sh status
./scripts/tars-kit.sh stop

# Package self-contained ARM64 Linux kit -> dist/tars-kit-linux-arm64.tar.gz (~9 MB)
./scripts/tars-kit.sh package-arm64
```

---

## Multimodal Python MCP Workers

Workers stay process-isolated under `workers/` using Python `mcp` SDK v2 (`from mcp.server import MCPServer`):

```bash
# Sync worker dependencies into isolated workers/.venv
uv sync --project workers --python 3.12 --all-extras

# Download local ONNX weights into ~/.tars/models/
uv run --project workers python workers/download_models.py
```

---

## Testing & Cross-Compilation

```bash
make test         # Unit + integration tests
make race         # Full Go race detector suite
make build-arm64  # Static zero-CGo linux/arm64 binary -> bin/tars-linux-arm64
cd workers && .venv/bin/python -m pytest -q
```

---

## Smart-Home Bridge & Siri HTTPS

- **Smart-Home Bridge (`internal/channel/bridge_http.go`)**: Loopback-only (`127.0.0.1`), `TARS_BRIDGE_TOKEN` Bearer auth, semantic action allowlist (`briefing`, `ocr_inbox`, `mute_on`, `mute_off`), reverse state sync. Reference Apple Home adapter in `workers/homekit_hap.py`; future `matter.js` adapters plug in via `config.json` with zero Go core changes.
- **Siri / Apple Shortcuts (`internal/channel/siri_http.go`) & Web Native TLS**: Pure Go stdlib TLS 1.2+ with `mkcert` IP-SAN certificates (`~/.tars/certs/tars.pem` + `tars-key.pem`), automatic 30-day idempotent expiry reminders in SQLite `todos`, and 30s synchronous reply with lossless async background fallback. See [`docs/guide.md`](docs/guide.md) for full `mkcert` and Shortcut setup steps.
