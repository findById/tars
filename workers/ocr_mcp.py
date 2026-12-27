#!/usr/bin/env python3
"""TARS OCR MCP Worker (stdio / Streamable HTTP).

Lazily imports RapidOCR so the worker starts cleanly without heavy model weights
and returns structured diagnostics or --dry-run output when weights are absent.
"""

from __future__ import annotations

import argparse
import hashlib
import json
from pathlib import Path
from typing import Any

from mcp.server import MCPServer

DRY_RUN = False

server = MCPServer(
    name="tars-ocr-worker",
    version="0.1.0",
    description="Isolated local OCR worker for TARS",
    log_level="WARNING",
)


def _file_sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


@server.tool(
    name="ocr_extract",
    description="Extract text from a local image or document path using RapidOCR (or dry-run diagnostic).",
)
def ocr_extract(path: str, lang: str = "auto") -> str:
    target = Path(path).expanduser()
    if not target.exists():
        return json.dumps(
            {
                "status": "error",
                "error": f"file not found: {target}",
                "path": str(target),
            },
            ensure_ascii=False,
        )

    doc_hash = _file_sha256(target)
    if DRY_RUN:
        preview = ""
        if target.suffix.lower() in {".txt", ".md", ".json"}:
            preview = target.read_text(encoding="utf-8", errors="replace")[:200]
        result: dict[str, Any] = {
            "status": "dry_run",
            "engine": "rapidocr (dry-run)",
            "path": str(target),
            "doc_hash": doc_hash,
            "lang": lang,
            "text": preview or f"[dry-run] OCR ready for {target.name} ({target.stat().st_size} bytes)",
        }
        return json.dumps(result, ensure_ascii=False)

    try:
        from rapidocr_onnxruntime import RapidOCR  # type: ignore[import-not-found]
    except ImportError:
        return json.dumps(
            {
                "status": "diagnostic",
                "error": "rapidocr_onnxruntime is not installed in worker venv",
                "install_hint": "uv sync --project workers --extra ocr",
                "path": str(target),
                "doc_hash": doc_hash,
            },
            ensure_ascii=False,
        )

    engine = RapidOCR()
    ocr_result, _ = engine(str(target))
    lines = [item[1] for item in (ocr_result or []) if len(item) >= 2]
    return json.dumps(
        {
            "status": "ok",
            "engine": "rapidocr_onnxruntime",
            "path": str(target),
            "doc_hash": doc_hash,
            "lang": lang,
            "text": "\n".join(lines),
        },
        ensure_ascii=False,
    )


def main() -> None:
    global DRY_RUN
    parser = argparse.ArgumentParser(description="TARS OCR MCP Worker")
    parser.add_argument("--dry-run", action="store_true", help="Return deterministic dry-run output without loading OCR weights")
    parser.add_argument("--transport", choices=["stdio", "streamable-http"], default="stdio")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8763)
    args = parser.parse_args()

    DRY_RUN = args.dry_run
    if args.transport == "streamable-http":
        server.run(transport="streamable-http", host=args.host, port=args.port, streamable_http_path="/mcp")
    else:
        server.run(transport="stdio")


if __name__ == "__main__":
    main()
