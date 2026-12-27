# TARS

> Calm, honest, efficient local tactical AI assistant with understated dry humor.

**Architecture**: Pure Go zero-CGo single binary core (`tars`) + isolated Python (`uv`) MCP multimodal workers (`workers/`). Designed for local inference on Apple Silicon (macOS ARM64) and 24/7 operation on Raspberry Pi 5 (Ubuntu 24.04 ARM64).

**Docs**:
- Installation, Usage & Deployment Guide: [`docs/guide.md`](docs/guide.md) ([中文](docs/guide_zh.md))
- System Design & Architecture: [`docs/architecture.md`](docs/architecture.md) ([中文](docs/architecture_zh.md))

## Quick Start

```bash
# 1. Build Go core
make build

# 2. Initialize ~/.tars/config.json and ~/.tars/workspace
./bin/tars init

# 3. Run interactive CLI (defaults to OpenAI-compatible http://127.0.0.1:8080/v1,
#    or use local logged-in Codex CLI via codex://local)
./bin/tars
TARS_LLM_BASE_URL=codex://local ./bin/tars
```

Override config or credentials via flags or environment variables:
- `TARS_CONFIG`, `TARS_WORKSPACE`, `TARS_DB_PATH`
- `TARS_LLM_BASE_URL`, `TARS_LLM_MODEL`, `TARS_LLM_API_KEY` (or `OPENAI_API_KEY`)

## Fast-Path Commands (Zero LLM Calls)

- `/help` — Show command list
- `/status` — Show LLM endpoint, workspace, mounted MCP tool count, and `SOUL.md` honesty/humor settings
- `/todo list` | `/todo add <text>` | `/todo done <id>` — SQLite todo ledger
- `/ocr <path>` — Invoke mounted OCR MCP worker and upsert digest into `ocr_docs`
- `/say <text>` — Invoke mounted TTS MCP worker

## Multimodal Python MCP Workers

Workers stay process-isolated under `workers/` and use Python `mcp` SDK v2 (`from mcp.server import MCPServer`):

```bash
# Sync all multimodal worker dependencies into isolated workers/.venv
uv sync --project workers --python 3.12 --all-extras

# Download local ONNX weights into ~/.tars/models/ (Kokoro INT8, SenseVoice INT8, Zipformer KWS)
uv run --project workers python workers/download_models.py
```

Run workers (omit `--dry-run` to use downloaded local ONNX models):
```bash
uv run --project workers python workers/ocr_mcp.py
uv run --project workers python workers/tts_mcp.py
uv run --project workers python workers/stt_mcp.py --transport streamable-http --port 8765
```

## Testing & Cross-Compilation (Raspberry Pi 5)

```bash
make test         # Unit + integration tests
make race         # Race detector suite
make build-arm64  # Static zero-CGo linux/arm64 binary -> bin/tars-linux-arm64
```

## Protocol-Agnostic Smart-Home Bridge (Apple Home / Future Matter)

TARS Go core exposes a **protocol-agnostic, loopback-only** local HTTP Bridge (`internal/channel/bridge_http.go`) with zero HAP/Matter dependencies. Any edge protocol adapter (`workers/homekit_hap.py` today, `workers/matter_bridge/` tomorrow, or both in parallel) speaks the same JSON contract authenticated via `Authorization: Bearer <TARS_BRIDGE_TOKEN>` (64 KiB body cap, loopback-only anti-SSRF validation):

| Direction | Endpoint | Purpose |
| :--- | :--- | :--- |
| Worker -> Go | `POST /internal/bridge/trigger` | Trigger allowlisted semantic action (`briefing`, `ocr_inbox`, `mute_on`, `mute_off`); returns `202` accepted, `200 + throttled:true` during cooldown, `401`/`403` on auth/allowlist failure, `503` if queue full |
| Worker -> Go | `GET /internal/bridge/state` | Fetch current states (`{"ok":true,"states":{"muted":bool},"updated_at":"..."}`) on startup/reconnect |
| Go -> Worker | `POST <sync_target.url>` (e.g. `http://127.0.0.1:8789/state`) | Async reverse push (`{"origin":"...","states":{"muted":bool},"updated_at":"..."}`), skipping targets whose `name == origin` |

### Reference Adapter: Apple Home (`workers/homekit_hap.py`)

Exposes `TARS Bridge` (`aid=1`) + 3 fixed-`aid` switches:
- Morning Briefing (`aid=2`, momentary -> `action: "briefing"`, bounces back to `False` after 600ms)
- OCR Inbox Archiver (`aid=3`, momentary -> `action: "ocr_inbox"`, bounces back to `False` after 600ms)
- Mute TTS (`aid=4`, stateful -> `action: "mute_on"` / `"mute_off"` + `~/.tars/runtime/tts_muted.flag`)

#### First-Time Pairing

1. Generate a shared loopback token and a strong 8-digit PIN (`XXX-XX-XXX`, never `000-00-000` / `123-45-678` / `031-45-154`):
   ```bash
   export TARS_BRIDGE_TOKEN="$(openssl rand -hex 24)"
   export TARS_HOMEKIT_PIN="xxx-xx-xxx"
   export TARS_HOMEKIT_BIND_IP="192.168.xx.xx"   # explicit home LAN IP (never 0.0.0.0)
   ```
2. Validate config, PIN, and HAP serialization without starting mDNS:
   ```bash
   cd workers && uv run python homekit_hap.py --dry-run
   ```
3. Enable `bridge.enabled: true` in `~/.tars/config.json`, start `tars`, then start the HomeKit worker:
   ```bash
   cd workers && uv run python homekit_hap.py
   ```
4. On first run (when `~/.tars/homekit/accessory.state` does not yet exist), the worker prints the pairing PIN once. Open Apple **Home** -> **+** -> **Add Accessory** -> **More options...** -> select **TARS Bridge** -> enter the 8-digit PIN. Subsequent restarts load `~/.tars/homekit/accessory.state` (`0600`) without logging the PIN.

### Raspberry Pi 5 `ufw` Firewall (Home LAN Only)

Allow HomeKit mDNS (`UDP 5353`) and HAP (`TCP 51826`) strictly from your home LAN CIDR (replace `192.168.xx.0/24`). Loopback Bridge ports (`127.0.0.1:8788`, `127.0.0.1:8789`) are never exposed to the LAN:

```bash
sudo ufw allow from 192.168.xx.0/24 to any port 5353 proto udp comment "HomeKit mDNS (LAN only)"
sudo ufw allow from 192.168.xx.0/24 to any port 51826 proto tcp comment "TARS HomeKit HAP (LAN only)"
sudo ufw status numbered
```

Hardened `systemd` service templates are provided under `deploy/systemd/` (`tars.service`, `tars-homekit.service`, `tars-switch-mcp.service`) as **optional** Linux deployment references. If you prefer not to touch system configs (e.g., on macOS or user-space Linux), simply run headless in your own terminal or `tmux`:

```bash
./bin/tars --daemon
# Optional persistent workers in separate panes/tabs:
cd workers && uv run python homekit_hap.py
cd workers && uv run python mock_switch_mcp.py --transport streamable-http --host 127.0.0.1 --port 8766
```

### Adding / Switching to `matter.js` (Zero Go Core Changes)

To run a `workers/matter_bridge/` worker (either replacing HomeKit or dual-stack alongside it), **no Go code changes or rebuilds are needed** — only update `config.json`:
1. Ensure `"matter"` is in `bridge.allowed_sources`.
2. Add a loopback target to `bridge.sync_targets`, e.g. `{"name": "matter", "url": "http://127.0.0.1:8790/state"}`.
3. Place Matter-specific parameters under `bridge.workers.matter` (Go ignores `bridge.workers`) and have the `matter.js` worker call `POST /internal/bridge/trigger` with `"source": "matter"` and `GET /internal/bridge/state`.

## Siri / Apple Shortcuts (`POST /v1/ask`)

TARS provides a pure Go stdlib HTTPS endpoint (`internal/channel/siri_http.go`) for Siri / Apple Shortcuts over your home LAN or self-hosted WireGuard tunnel (`10.8.0.x` / `100.64.0.0/10`), featuring TLS 1.2+, constant-time Bearer Token auth (`TARS_SIRI_TOKEN`), 30-day automatic idempotent certificate expiry reminders in SQLite `todos`, 30s synchronous reply with lossless async background fallback, and `mode: "voice"` spoken formatting.

### 1. Issue Leaf Certificate with `mkcert`

```bash
# On Raspberry Pi 5 or Mac host (install mkcert once, then issue cert for LAN + WireGuard IP):
mkcert -install
mkdir -p ~/.tars/certs
mkcert \
  -cert-file ~/.tars/certs/tars.pem \
  -key-file  ~/.tars/certs/tars-key.pem \
  192.168.xx.xx 10.8.0.2 127.0.0.1
chmod 600 ~/.tars/certs/tars-key.pem

# Export root CA path for iPhone import:
mkcert -CAROOT   # copy rootCA.pem from this directory to iPhone (AirDrop / Files)
```

> TARS automatically checks `siri.tls_cert` at startup and once daily via `cron`; when <= 30 days remain (or expired), it idempotently inserts a TLS expiry reminder todo into SQLite without duplicating across restarts.

### 2. Trust `rootCA.pem` on iPhone (2 Steps)

1. **Install profile**: Send `rootCA.pem` to iPhone -> open it -> **Settings -> Profile Downloaded -> Install**.
2. **Enable full trust**: **Settings -> General -> About -> Certificate Trust Settings -> Enable full trust for `mkcert`** root certificate.

### 3. Configure Apple Shortcut (5 Steps)

Create a Shortcut named **"Ask TARS"** (trigger via *"Hey Siri, Ask TARS"*):
1. **Ask for Input** (`Text`, prompt: `"What do you need?"`) — or **Dictate Text**.
2. **URL**: `https://192.168.xx.xx:8787/v1/ask` (or your WireGuard IP `https://10.8.0.2:8787/v1/ask`).
3. **Get Contents of URL**:
   - Method: `POST`
   - Headers: `Authorization: Bearer <YOUR_TARS_SIRI_TOKEN>` and `Content-Type: application/json`
   - Request Body (`JSON`): `{"text": <Provided Input>, "session": "siri:iphone", "mode": "voice"}`
4. **Get Dictionary Value**: Key `reply` from `Contents of URL`.
5. **Speak Text** (or **Show Result**): `<Dictionary Value>`.

> For pure WireGuard L3 encrypted tunnels without TLS certs, explicitly set `"allow_insecure_http": true` in `siri` config; non-loopback plaintext HTTP is rejected fail-closed by default.
