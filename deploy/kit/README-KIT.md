# TARS Developer Hardware Kit (Raspberry Pi 5 / ARM64 Linux)

A self-contained, zero-CGo, user-space AI privacy vault designed to run 24/7 on a Raspberry Pi 5 (8GB, Ubuntu 24.04 ARM64) without polluting system packages or requiring root privileges.

## What's Inside
- `bin/tars-linux-arm64` — Pure Go TARS core (SQLite FTS5 Knowledge Vault + Inbox Watcher + Embedded PWA Web Console + MCP Bridge)
- `bin/tars-agent-linux-arm64` — Pure Go stdlib OpenAI Privacy Proxy (local PII redaction/restoration + model masking + circuit breaker)
- `workers/` — Isolated Python (`uv`) MCP workers (`ocr_mcp.py`, `stt_mcp.py`, `tts_mcp.py`, `homekit_hap.py`, `openai_cli_shim.py`)
- `plugins/` — Optional declarative plugin examples (`weather`, `mock_switch`)
- `scripts/tars-kit.sh` — User-space start/stop/status/logs manager (`~/.tars/runtime/` & `~/.tars/logs/`)

## Quick Start on Raspberry Pi 5 (No `sudo` Required)

1. **Unpack & initialize workspace**:
   ```bash
   tar -xzf tars-kit-linux-arm64.tar.gz
   cd tars-kit-linux-arm64
   ./bin/tars-linux-arm64 init
   ```

2. **Create isolated Python worker venv (zero system pollution)**:
   ```bash
   cd workers
   uv sync --extra ocr --extra stt --extra tts
   cd ..
   ```

3. **Configure LAN Web access & optional `tars-agent` privacy proxy**:
   - Edit `~/.tars/config.json`:
     - Set `"web": { "enabled": true, "listen_addr": "<PI_LAN_IP>:8790", "token": "<STRONG_RANDOM_TOKEN>", "watch_inbox_sec": 3 }`
     - To route cloud LLMs through local PII redaction, copy `tars-agent.example.json` to `~/.tars/tars-agent.json` and point `llm.base_url` to `http://127.0.0.1:8090/v1`.

4. **Start 24/7 user-space services**:
   ```bash
   ./scripts/tars-kit.sh start
   ./scripts/tars-kit.sh status
   ```

5. **Open on iPhone / iPad / Laptop**:
   - Visit `http://<PI_LAN_IP>:8790` (or over your WireGuard tunnel), paste your `TARS_WEB_TOKEN` once, and tap **Add to Home Screen** (PWA) for one-tap document/photo/voice archiving.
