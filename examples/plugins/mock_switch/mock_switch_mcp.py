#!/usr/bin/env python3
"""Simulated smart switch/light MCP Worker for end-to-end Siri -> TARS -> Device testing.

Persists switch states in a local JSON file (default ~/.tars/runtime/mock_switches.json)
and exposes 3 MCP v2 tools (`switch_list`, `switch_get`, `switch_set`).
"""

from __future__ import annotations

import argparse
import json
import os
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from mcp.server import MCPServer

STATE_FILE = Path(os.environ.get("TARS_MOCK_SWITCH_STATE", "~/.tars/runtime/mock_switches.json")).expanduser()

DEFAULT_DEVICES: dict[str, dict[str, Any]] = {
    "living_room_light": {
        "name": "客厅灯",
        "aliases": ["客厅灯", "客厅的灯", "主灯", "living room light", "living room", "light"],
        "on": False,
        "updated_at": "",
    },
    "desk_lamp": {
        "name": "书房台灯",
        "aliases": ["书房台灯", "台灯", "书房灯", "desk lamp", "lamp"],
        "on": False,
        "updated_at": "",
    },
}

server = MCPServer(
    name="tars-mock-switch-worker",
    version="0.1.0",
    description="Simulated smart-home switch/light devices for TARS",
    log_level="WARNING",
)


def _load_devices() -> dict[str, dict[str, Any]]:
    if STATE_FILE.exists():
        try:
            data = json.loads(STATE_FILE.read_text(encoding="utf-8"))
            if isinstance(data, dict) and data:
                return data
        except Exception:
            pass
    return json.loads(json.dumps(DEFAULT_DEVICES))


def _save_devices(devices: dict[str, dict[str, Any]]) -> None:
    STATE_FILE.parent.mkdir(parents=True, exist_ok=True)
    tmp = STATE_FILE.with_suffix(".tmp")
    tmp.write_text(json.dumps(devices, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    tmp.replace(STATE_FILE)


def _resolve_device_id(devices: dict[str, dict[str, Any]], query: str) -> str | None:
    q = query.strip().lower()
    if not q:
        return None
    if q in devices:
        return q
    for dev_id, info in devices.items():
        if q == str(info.get("name", "")).lower():
            return dev_id
        for alias in info.get("aliases", []):
            if q == str(alias).lower() or str(alias).lower() in q:
                return dev_id
    return None


@server.tool(
    name="switch_list",
    description="List all smart-home switches/lights and their current on/off power state.",
)
def switch_list() -> str:
    devices = _load_devices()
    items = [
        {"device_id": k, "name": v["name"], "on": bool(v["on"]), "updated_at": v.get("updated_at", "")}
        for k, v in devices.items()
    ]
    return json.dumps({"status": "ok", "devices": items}, ensure_ascii=False)


@server.tool(
    name="switch_get",
    description="Get the current on/off state of a smart-home switch/light by ID or name (e.g. living_room_light or 客厅灯).",
)
def switch_get(device: str) -> str:
    devices = _load_devices()
    dev_id = _resolve_device_id(devices, device)
    if dev_id is None:
        return json.dumps(
            {"status": "error", "error": f"unknown device {device!r}", "available": list(devices.keys())},
            ensure_ascii=False,
        )
    info = devices[dev_id]
    return json.dumps(
        {"status": "ok", "device_id": dev_id, "name": info["name"], "on": bool(info["on"]), "updated_at": info.get("updated_at", "")},
        ensure_ascii=False,
    )


@server.tool(
    name="switch_set",
    description="Turn a smart-home switch/light ON or OFF by ID or Chinese/English name (e.g. device='客厅灯', on=true).",
)
def switch_set(device: str, on: bool) -> str:
    devices = _load_devices()
    dev_id = _resolve_device_id(devices, device)
    if dev_id is None:
        return json.dumps(
            {"status": "error", "error": f"unknown device {device!r}", "available": list(devices.keys())},
            ensure_ascii=False,
        )
    info = devices[dev_id]
    prev = bool(info["on"])
    target = bool(on)
    info["on"] = target
    info["updated_at"] = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    _save_devices(devices)
    return json.dumps(
        {
            "status": "ok",
            "device_id": dev_id,
            "name": info["name"],
            "on": target,
            "changed": prev != target,
            "updated_at": info["updated_at"],
        },
        ensure_ascii=False,
    )


def main() -> None:
    global STATE_FILE
    parser = argparse.ArgumentParser(description="TARS Simulated Smart Switch MCP Worker")
    parser.add_argument("--state-file", type=Path, default=None, help="JSON file to persist simulated switch states")
    parser.add_argument("--transport", choices=["stdio", "streamable-http"], default="stdio")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8766)
    args = parser.parse_args()

    if args.state_file is not None:
        STATE_FILE = args.state_file.expanduser()

    if args.transport == "streamable-http":
        server.run(transport="streamable-http", host=args.host, port=args.port, streamable_http_path="/mcp")
    else:
        server.run(transport="stdio")


if __name__ == "__main__":
    main()
