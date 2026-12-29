#!/usr/bin/env python3
"""TARS External OpenAI-Compatible Local CLI Shim (Zero Third-Party Dependencies).

Reference adapter for connecting arbitrary local agent/LLM CLIs (mock, codex, claude,
gemini, kiro, or any custom command) to TARS without adding CLI-specific code to the Go core.

Usage examples:
  # 1. Offline zero-API-key smoke test (matches config.example.json default 127.0.0.1:8080/v1):
  python3 workers/openai_cli_shim.py --backend mock

  # 2. Wrap Claude Code / Gemini CLI / Kiro CLI / Codex CLI:
  python3 workers/openai_cli_shim.py --backend claude
  python3 workers/openai_cli_shim.py --backend gemini
  python3 workers/openai_cli_shim.py --backend kiro
  python3 workers/openai_cli_shim.py --backend codex

  # 3. Custom command reading prompt from stdin and printing answer to stdout:
  python3 workers/openai_cli_shim.py --backend custom --cmd "my-local-llm --stdin"
"""

from __future__ import annotations

import argparse
import json
import shlex
import subprocess
import tempfile
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

SUPPORTED_BACKENDS = ("mock", "codex", "claude", "gemini", "kiro", "custom")


def build_prompt(messages: list[dict[str, Any]], tools: list[dict[str, Any]] | None = None) -> str:
    """Flatten OpenAI chat messages into a clean plain-text transcript for CLI backends."""
    parts: list[str] = []
    if tools:
        names = [
            ((t.get("function") or {}).get("name") or "")
            for t in tools
            if isinstance(t, dict)
        ]
        names = [n for n in names if n]
        if names:
            parts.append(f"[Note: Caller supports tools: {', '.join(names)}. Answer directly in plain text unless tool JSON is requested.]")
    for m in messages:
        role = str(m.get("role", "user")).upper()
        content = m.get("content", "")
        if isinstance(content, list):
            content = "".join(str(p.get("text", "")) for p in content if isinstance(p, dict))
        parts.append(f"[{role}]\n{content}")
    return "\n\n".join(parts).strip()


def build_backend_command(backend: str, custom_cmd: str = "", out_path: str = "", model: str = "") -> list[str]:
    """Return the subprocess argv template for each supported local CLI backend."""
    if backend == "codex":
        cmd = ["codex", "exec", "--ephemeral", "--skip-git-repo-check", "-s", "read-only", "--color", "never"]
        if out_path:
            cmd.extend(["-o", out_path])
        if model and model not in {"local-model", "codex"}:
            cmd.extend(["-m", model])
        cmd.append("-")
        return cmd
    if backend == "claude":
        # Claude Code headless print mode (reads stdin, disables built-in tools for pure reasoning).
        cmd = ["claude", "-p", "--output-format", "text"]
        if model and model not in {"local-model", "claude"}:
            cmd.extend(["--model", model])
        return cmd
    if backend == "gemini":
        # Gemini CLI non-interactive prompt via stdin.
        cmd = ["gemini"]
        if model and model not in {"local-model", "gemini"}:
            cmd.extend(["-m", model])
        return cmd
    if backend == "kiro":
        # Kiro CLI non-interactive chat (adjust flags with --cmd if your installed version differs).
        return ["kiro-cli", "chat", "--no-interactive"]
    if backend == "custom":
        if not custom_cmd.strip():
            raise ValueError("--cmd is required when --backend=custom")
        return shlex.split(custom_cmd)
    raise ValueError(f"unsupported backend: {backend}")


def run_backend(
    backend: str,
    messages: list[dict[str, Any]],
    tools: list[dict[str, Any]] | None = None,
    custom_cmd: str = "",
    model: str = "",
    timeout_sec: int = 90,
) -> str:
    prompt = build_prompt(messages, tools)
    if backend == "mock":
        last_user = ""
        for m in reversed(messages):
            if m.get("role") == "user":
                last_user = str(m.get("content", "")).strip()
                break
        return f"[mock-shim] TARS pipeline OK. Received: {last_user[:200]}"

    with tempfile.TemporaryDirectory(prefix="tars_cli_shim_") as tmp_dir:
        out_file = str(Path(tmp_dir) / "out.txt") if backend == "codex" else ""
        cmd = build_backend_command(backend, custom_cmd=custom_cmd, out_path=out_file, model=model)
        proc = subprocess.run(
            cmd,
            input=prompt,
            text=True,
            capture_output=True,
            timeout=timeout_sec,
            cwd=tmp_dir,
        )
        if proc.returncode != 0:
            err_tail = (proc.stderr or proc.stdout or "").strip()[-400:]
            raise RuntimeError(f"{backend} CLI failed (rc={proc.returncode}): {err_tail}")
        if out_file and Path(out_file).exists():
            return Path(out_file).read_text(encoding="utf-8", errors="replace").strip()
        return (proc.stdout or "").strip()


def make_handler(backend: str, custom_cmd: str, default_model: str, timeout_sec: int) -> type[BaseHTTPRequestHandler]:
    class ShimHandler(BaseHTTPRequestHandler):
        def log_message(self, fmt: str, *args: Any) -> None:  # quiet stdout/stderr
            return

        def _send_json(self, code: int, payload: dict[str, Any]) -> None:
            raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self) -> None:
            if self.path.rstrip("/") == "/v1/models":
                self._send_json(
                    200,
                    {
                        "object": "list",
                        "data": [
                            {
                                "id": default_model,
                                "object": "model",
                                "created": int(time.time()),
                                "owned_by": f"tars-cli-shim:{backend}",
                            }
                        ],
                    },
                )
                return
            if self.path.rstrip("/") == "/healthz":
                self._send_json(200, {"ok": True, "backend": backend})
                return
            self._send_json(404, {"error": {"message": "not found"}})

        def do_POST(self) -> None:
            if self.path.rstrip("/") != "/v1/chat/completions":
                self._send_json(404, {"error": {"message": "not found"}})
                return
            length = int(self.headers.get("Content-Length", "0"))
            if length <= 0 or length > 4 * 1024 * 1024:
                self._send_json(400, {"error": {"message": "invalid content length"}})
                return
            try:
                req = json.loads(self.rfile.read(length).decode("utf-8"))
            except Exception:
                self._send_json(400, {"error": {"message": "invalid json"}})
                return

            model = str(req.get("model") or default_model)
            messages = req.get("messages") or []
            tools = req.get("tools")
            is_stream = bool(req.get("stream"))

            try:
                reply = run_backend(
                    backend=backend,
                    messages=messages,
                    tools=tools,
                    custom_cmd=custom_cmd,
                    model=model,
                    timeout_sec=timeout_sec,
                )
            except Exception as exc:
                self._send_json(502, {"error": {"message": str(exc), "type": "server_error"}})
                return

            now = int(time.time())
            req_id = f"chatcmpl-shim-{now}"
            if is_stream:
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream; charset=utf-8")
                self.send_header("Cache-Control", "no-cache")
                self.end_headers()
                chunk = {
                    "id": req_id,
                    "object": "chat.completion.chunk",
                    "created": now,
                    "model": model,
                    "choices": [{"index": 0, "delta": {"role": "assistant", "content": reply}, "finish_reason": "stop"}],
                }
                self.wfile.write(f"data: {json.dumps(chunk, ensure_ascii=False)}\n\n".encode("utf-8"))
                self.wfile.write(b"data: [DONE]\n\n")
                self.wfile.flush()
                return

            self._send_json(
                200,
                {
                    "id": req_id,
                    "object": "chat.completion",
                    "created": now,
                    "model": model,
                    "choices": [
                        {
                            "index": 0,
                            "message": {"role": "assistant", "content": reply},
                            "finish_reason": "stop",
                        }
                    ],
                },
            )

    return ShimHandler


def main() -> None:
    parser = argparse.ArgumentParser(description="OpenAI-compatible loopback shim for local CLIs (mock/codex/claude/gemini/kiro)")
    parser.add_argument("--backend", choices=SUPPORTED_BACKENDS, default="mock")
    parser.add_argument("--cmd", default="", help="Custom shell command template when --backend=custom")
    parser.add_argument("--model", default="local-model", help="Default model ID advertised by /v1/models")
    parser.add_argument("--host", default="127.0.0.1", help="Loopback bind host (default 127.0.0.1)")
    parser.add_argument("--port", type=int, default=8080, help="Listen port (default 8080)")
    parser.add_argument("--timeout", type=int, default=90, help="Per-request CLI timeout in seconds")
    args = parser.parse_args()

    if args.host not in {"127.0.0.1", "::1", "localhost"}:
        raise SystemExit("security error: openai_cli_shim only allows loopback binding (127.0.0.1 / ::1 / localhost)")

    httpd = ThreadingHTTPServer((args.host, args.port), make_handler(args.backend, args.cmd, args.model, args.timeout))
    print(f"[tars-cli-shim] listening at http://{args.host}:{args.port}/v1 (backend={args.backend})", flush=True)
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        httpd.server_close()


if __name__ == "__main__":
    main()
