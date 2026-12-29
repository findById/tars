# TARS Installation, Usage & Deployment Guide

> **English** | [中文](guide_zh.md)  
> Target platforms: macOS Apple Silicon (local dev & multimodal inference) and Linux ARM64 (e.g., Raspberry Pi 5 Ubuntu 24.04 24/7 operation)

---

## 1. Prerequisites

| Dependency | Purpose | Install Hint |
| :--- | :--- | :--- |
| **Go 1.24+** | Build the pure-Go, zero-CGo `tars` core binary | [go.dev/dl](https://go.dev/dl/) or `brew install go` |
| **uv** *(optional)* | Run isolated Python multimodal & smart-home workers without polluting system Python | `brew install uv` or Astral installer |
| **OpenAI-compatible LLM** | Reasoning backend (Ollama, `mlx_lm.server`, DeepSeek, OpenAI, or local Codex CLI) | Choose any option in Section 3 |

> Running the Go core alone (CLI chat, todos, long-term memory, sandboxed file tools, Siri endpoint, Cron) requires **no Python and no `uv`**.

---

## 2. Build & Initialize

```bash
# 1. Build the zero-CGo Go core binary
cd /path/to/tars
make build

# 2. Initialize ~/.tars/config.json and ~/.tars/workspace/
./bin/tars init
```

`tars init` creates:
- `~/.tars/config.json` (`0600` permissions, runtime configuration)
- `~/.tars/workspace/SOUL.md` (persona, honesty & humor parameters)
- `~/.tars/workspace/USER.md` (user profile and preferences)
- `~/.tars/workspace/memory/MEMORY.md` (long-term soft memory)
- `~/.tars/workspace/skills/document_triage/SKILL.md` (sample on-demand skill)

---

## 3. Configure an LLM Backend

Edit the `llm` section in `~/.tars/config.json`, or inject credentials via environment variables (**recommended so API keys stay off disk**):

1. **Local Ollama / `mlx_lm.server` (default)**
   ```json
   "llm": {
     "base_url": "http://127.0.0.1:8080/v1",
     "api_key": "",
     "model": "qwen2.5-7b-instruct",
     "temperature": 0.2,
     "max_iterations": 8,
     "timeout_sec": 60
   }
   ```
2. **Cloud OpenAI-Compatible API (e.g., DeepSeek / OpenAI)**
   ```bash
   export TARS_LLM_BASE_URL="https://api.deepseek.com/v1"
   export TARS_LLM_MODEL="deepseek-chat"
   export TARS_LLM_API_KEY="sk-your-key"   # Also accepts OPENAI_API_KEY / ANTHROPIC_AUTH_TOKEN
   ```
3. **Locally Logged-In Codex CLI (no extra API key needed)**
   ```bash
   TARS_LLM_BASE_URL=codex://local ./bin/tars
   ```

Useful environment variable overrides:
- `TARS_CONFIG`: custom config file path (default `~/.tars/config.json`)
- `TARS_WORKSPACE`: custom workspace directory (default `~/.tars/workspace`)
- `TARS_DB_PATH`: custom SQLite database path (default `~/.tars/tars.db`)
- `TARS_PLUGINS_DIR`: custom plugin directory (default `~/.tars/plugins`)
- `TARS_AUTO_SPEAK`: `on` / `off` to override automatic TTS playback
- `TARS_SIRI_TOKEN` / `TARS_BRIDGE_TOKEN`: Bearer tokens for Siri & smart-home Bridge endpoints

---

## 4. Daily Usage

### 4.1 Interactive CLI Mode
```bash
./bin/tars
```

### 4.2 Fast-Path Deterministic Commands (Zero LLM Calls)

| Command | Description |
| :--- | :--- |
| `/help` | Show all Fast-Path commands |
| `/status` | Show LLM endpoint, workspace, mounted MCP tool count, mute state, and `SOUL.md` parameters |
| `/briefing` | Generate local briefing (clock, mute state, pending todos, recent memories, recent OCR docs) |
| `/todo list` / `add <text>` / `done <id>` | Manage the SQLite todo ledger |
| `/memory [query]` | List or search saved personal long-term memories (Chinese & English) |
| `/ocr <workspace-rel-path>` | Run mounted OCR worker on a file inside the workspace and upsert digest |
| `/ocr inbox` | Batch-OCR new files under `~/.tars/workspace/inbox/` (skips unchanged files via raw SHA-256) |
| `/say <text>` | Speak text aloud via mounted TTS worker |
| `/voice [on\|off]` / `/tts mute [on\|off]` | Toggle TTS playback and broadcast mute state to connected Bridges |
| `/quit` | Exit cleanly |

### 4.3 Long-Term Memory & Custom Skills
- **Long-Term Memory**: Simply tell TARS *"Remember that I drink black Americano with no sugar"* or ask *"Where do I usually pick up packages?"*. The model calls `remember_fact` / `recall_memory` (stored in SQLite FTS5 and automatically projected into `workspace/memory/MEMORY.md` markers; destructive `forget_memory` requires interactive CLI confirmation).
- **Custom Skills**: Drop a `SKILL.md` with YAML frontmatter under `~/.tars/workspace/skills/<skill-name>/SKILL.md`:
  ```markdown
  ---
  name: weekly_report
  description: Format weekly engineering updates from pending todos and recent memories.
  always: false
  ---
  # Full instructions are loaded on demand only when the model calls read_file
  ```

---

## 5. Enable Local Multimodal Workers (Offline Wake Word / STT / TTS / OCR)

All Python dependencies remain isolated inside `workers/.venv/`:

```bash
# 1. Create isolated Python 3.12 virtualenv and install all worker extras
uv sync --project workers --python 3.12 --all-extras

# 2. Download offline ONNX model weights to ~/.tars/models/ (supports --only tts|stt|kws|all)
uv run --project workers python workers/download_models.py
```

Then enable `voice`, `auto_speak`, and `mcp_servers` (`ocr`, `tts`, `stt`) in `~/.tars/config.json` (see [config.example.json](../config.example.json); pointing `command` directly to `<repo>/workers/.venv/bin/python` minimizes on-demand startup latency):

- **Wake-Word Listener**: Dual streaming KWS models support both English (`Hey TARS`) and Chinese (`塔斯`) with adaptive energy VAD. Tune sensitivity via `kws_threshold` (`0.25`–`0.5` recommended on macOS mics).
- **Dual-Engine Offline TTS**: Automatically routes English text to Kokoro (`af_heart`) and Chinese text to Matcha + Vocos, pausing the microphone during playback (half-duplex echo prevention).
- **Dry-Run Mode**: Every worker supports `--dry-run` so you can validate wiring before downloading weights.

---

## 6. Connect Siri / Apple Shortcuts (iPhone & HomePod)

### 6.1 Issue a Local LAN / WireGuard TLS Certificate (Recommended)
```bash
mkcert -install
mkdir -p ~/.tars/certs
mkcert \
  -cert-file ~/.tars/certs/tars.pem \
  -key-file  ~/.tars/certs/tars-key.pem \
  192.168.xx.xx 10.8.0.2 127.0.0.1
chmod 600 ~/.tars/certs/tars-key.pem

# Locate rootCA.pem and transfer it to your iPhone (AirDrop / Files) -> Install Profile -> Enable Full Trust
mkcert -CAROOT
```
> For temporary home-LAN testing or pure L3-encrypted WireGuard tunnels without TLS certs, explicitly set `"allow_insecure_http": true`. Non-loopback plaintext HTTP is rejected fail-closed by default.  
> With TLS enabled, TARS checks `siri.tls_cert` at startup and every 24 hours, automatically inserting an idempotent `[TLS提醒]` todo when <= 30 days remain.

### 6.2 Enable `siri` in `~/.tars/config.json`
```json
"siri": {
  "enabled": true,
  "listen_addr": "192.168.xx.xx:8787",
  "token": "",
  "tls_cert": "~/.tars/certs/tars.pem",
  "tls_key": "~/.tars/certs/tars-key.pem",
  "allow_insecure_http": false,
  "cert_warn_days": 30,
  "sync_timeout_seconds": 30
}
```
Generate a Bearer token and export it: `export TARS_SIRI_TOKEN="$(openssl rand -hex 24)"`.

### 6.3 Configure the Apple Shortcut (with Auto Bilingual Voice)
Create a new Shortcut named **`Ask TARS`** (or **`问塔斯`** for Chinese Siri):
1. **Ask for Input**: Type `Text`, prompt `"What do you need?"` *(prefer Ask for Input over Dictate Text for lock-screen and HomePod reliability)*.
2. **URL**: `https://192.168.xx.xx:8787/v1/ask`
3. **Get Contents of URL**:
   - Method: `POST`
   - Headers: `Authorization: Bearer <TARS_SIRI_TOKEN>` and `Content-Type: application/json`
   - Request Body (`JSON`):
     - `text` → **`Provided Input`** from Step 1 *(never `Shortcut Input`)*
     - `session` → `siri:iphone`
     - `mode` → `voice`
4. **Get Dictionary Value**: Extract both `reply` and `lang` from `Contents of URL`.
5. **If** `lang` **is** `zh` → **Speak** `reply` (Chinese voice); **Otherwise** → **Speak** `reply` (English voice).

> **HomePod Support**: In the iPhone **Home** app → **Home Settings** → your profile, enable **Recognize My Voice** and **Personal Requests** for your HomePod, confirm **Settings → Apple ID → Find My → Use This iPhone as My Location** is enabled, and ensure the Shortcut name matches your HomePod's Siri language.

---

## 7. Connect Smart-Home Bridge (Apple Home / Future Matter / Home Assistant)

### 7.1 End-to-End Simulated Smart Switches
Install the reference plugin [`examples/plugins/mock_switch/`](../examples/plugins/mock_switch/) into `~/.tars/plugins/mock_switch/` (or mount `examples/plugins/mock_switch/mock_switch_mcp.py` under `mcp_servers` via `stdio` or `Streamable HTTP` at `http://127.0.0.1:8766/mcp`). It persists simulated switch states (`living_room_light` / `desk_lamp`) to `~/.tars/runtime/mock_switches.json` so you can test natural-language voice/Siri control end to end.

### 7.2 Pair Apple Home (`workers/homekit_hap.py`)
1. Enable `bridge` and `bridge.workers.homekit` in `~/.tars/config.json` with an explicit LAN `bind_ip` and a strong 8-digit PIN (`XXX-XX-XXX`; weak/default PINs are rejected).
2. Validate config and HAP serialization without starting mDNS:
   ```bash
   uv run --project workers python workers/homekit_hap.py --dry-run
   ```
3. Start the stack with `make up` (Section 9). On first run, the pairing PIN is printed once to `~/.tars/runtime/logs/homekit.log`.
4. Open the iPhone **Home** app → **+** → **Add Accessory** → **More options...** → select **TARS Bridge** → **Add Anyway** → enter the 8-digit PIN to pair the 3 virtual switches (Morning Briefing, OCR Inbox, and two-way TTS Mute).

---

## 8. Out-of-Process Plugins (Any Language)

Extend TARS in Python, Node.js/TypeScript, Go, Rust, or Shell without touching the Go core by placing a `plugin.json` manifest under `~/.tars/plugins/<plugin-name>/`:

```json
{
  "name": "home-assistant",
  "version": "0.1.0",
  "enabled": true,
  "kind": "mcp",
  "transport": "stdio",
  "command": "./run.sh",
  "on_demand": false,
  "requires_confirm": false,
  "env_allowlist": ["HA_URL", "HA_TOKEN"],
  "skills_dir": "./skills"
}
```

Manage installed plugins with the built-in CLI:
```bash
./bin/tars plugin list
./bin/tars plugin enable home-assistant
./bin/tars plugin disable home-assistant
./bin/tars plugin doctor
```
> **Secret Isolation**: Subprocesses launched by TARS receive only a sanitized minimal environment plus keys explicitly listed in `env_allowlist`; core LLM keys and Siri/Bridge tokens are never inherited.

---

## 9. Deployment Options

### Option A: User-Space Lifecycle Script (Recommended, Zero Host Pollution)

PIDs and logs stay under `~/.tars/runtime/` (`0700`) with no `systemd` or `launchd` modifications:

```bash
cd /path/to/tars
make up        # Start mock_switch -> tars --daemon -> homekit in order
make status    # Show component PIDs, endpoints, and log paths
make logs      # Follow core logs (or ./scripts/tars-ctl.sh logs homekit)
make restart   # Graceful restart
make down      # Graceful reverse-order SIGTERM stop
```

### Option B: Raspberry Pi 5 (Ubuntu 24.04 ARM64) 24/7 Deployment

1. **Cross-compile the static zero-CGo binary**:
   ```bash
   make build-arm64   # Outputs bin/tars-linux-arm64
   ```
2. **Copy to the Raspberry Pi** (e.g., `/opt/tars/`) and sync the isolated Python venv if using multimodal/HomeKit workers:
   ```bash
   uv sync --project /opt/tars/workers --python 3.12 --all-extras
   ```
3. **Lock down `ufw` to your home LAN CIDR only** (never expose loopback ports `8788`/`8789`):
   ```bash
   sudo ufw allow from 192.168.xx.0/24 to any port 5353 proto udp comment "HomeKit mDNS (LAN only)"
   sudo ufw allow from 192.168.xx.0/24 to any port 51826 proto tcp comment "TARS HomeKit HAP (LAN only)"
   sudo ufw allow from 192.168.xx.0/24 to any port 8787 proto tcp comment "TARS Siri HTTPS (LAN only)"
   sudo ufw status numbered
   ```
4. **Choose a supervisor**:
   - Keep it purely in user-space: run `make up` inside `tmux`.
   - Enable boot-time auto-start: adapt and install the optional hardened units under [deploy/systemd/](../deploy/systemd/) (`tars.service`, `tars-homekit.service`, `tars-switch-mcp.service`).

---

## 10. Troubleshooting

| Symptom | Likely Cause | Resolution |
| :--- | :--- | :--- |
| Apple Shortcut runs silently with no output | `text` bound to empty `Shortcut Input` (HTTP 400) or malformed `Bearer ` header (HTTP 401) | Bind `text` to Step 1's `Provided Input`; inspect `[siri]` access logs in `~/.tars/runtime/logs/tars.log` |
| `TARS Bridge` does not appear in Apple Home | On macOS 15+, background IDE processes lack Local Network permission (`[Errno 65] No route to host` in `homekit.log`) | Run `make restart` from your native Terminal/iTerm2 and enable **System Settings → Privacy & Security → Local Network** for Terminal & Python |
| Remote Siri blocked from writing files or deleting memory | Intentional fail-closed guardrail (`write_file` and `forget_memory` require interactive `cli:` confirmation) | Run destructive actions from the local interactive CLI |
| Wake-word triggers too often or misses speech | Ambient noise floor / microphone gain | Tune `kws_threshold` in `~/.tars/config.json` (lower = more sensitive; `0.25`–`0.5` typical) |
| Verify full stack after changes | Regression check | Run `make race` (Go race suite) and `cd workers && uv run pytest` |
