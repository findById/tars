#!/usr/bin/env python3
"""Reference Apple Home (HAP-python >= 6.0.1) Bridge Worker for TARS.

Communicates exclusively via TARS's protocol-agnostic loopback Bridge HTTP contract:
  - Worker -> Go : POST /internal/bridge/trigger  {"source": "homekit", "action": "...", "event_id": "..."}
  - Worker -> Go : GET  /internal/bridge/state    -> {"ok": true, "states": {"muted": bool}, ...}
  - Go -> Worker : POST /state (on sync_listen_addr) {"origin": "...", "states": {"muted": bool}, ...}

Strict isolation invariants:
  - Never accesses ~/.tars/workspace, SQLite DBs, or LLM API keys.
  - Reads only `bridge.listen_addr`, `bridge.token` (or TARS_BRIDGE_TOKEN), and `bridge.workers.homekit`.
  - Binds HAP explicitly to configured LAN `bind_ip` + `hap_port` (never 0.0.0.0).
  - Binds reverse-sync endpoint strictly to loopback (`sync_listen_addr`).
  - Prints pairing PIN only once on first run (when state_file does not exist).
"""

from __future__ import annotations

import argparse
import asyncio
import hmac
import ipaddress
import json
import logging
import os
import re
import signal
import sys
import tempfile
import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Awaitable, Callable
from urllib.parse import urlparse

import aiohttp
from aiohttp import web
from pyhap.accessory import Accessory, Bridge
from pyhap.accessory_driver import AccessoryDriver
from pyhap.const import CATEGORY_SWITCH
from zeroconf.asyncio import AsyncZeroconf

LOG = logging.getLogger("tars.bridge.homekit")

SOURCE_NAME = "homekit"
PIN_PATTERN = re.compile(r"^\d{3}-\d{2}-\d{3}$")
WEAK_PINS = {
    "000-00-000",
    "111-11-111",
    "222-22-222",
    "333-33-333",
    "444-44-444",
    "555-55-555",
    "666-66-666",
    "777-77-777",
    "888-88-888",
    "999-99-999",
    "012-34-567",
    "123-45-678",
    "234-56-789",
    "987-65-432",
    "876-54-321",
    "031-45-154",
    "111-22-333",
    "123-12-345",
    "000-00-001",
    "123-45-679",
}

AID_BRIEFING = 2
AID_OCR_INBOX = 3
AID_MUTE_TTS = 4


@dataclass(frozen=True)
class HomeKitWorkerSettings:
    bridge_name: str
    listen_addr: str
    sync_listen_addr: str
    token: str
    bind_ip: str
    hap_port: int
    pin: str
    state_file: Path


def validate_pin(pin: str) -> str:
    cleaned = pin.strip()
    if not PIN_PATTERN.match(cleaned):
        raise ValueError("HomeKit PIN must strictly match XXX-XX-XXX (8 digits)")
    if cleaned in WEAK_PINS:
        raise ValueError("HomeKit PIN rejected: weak or well-known default PIN")
    digits = cleaned.replace("-", "")
    if len(set(digits)) < 4:
        raise ValueError("HomeKit PIN rejected: requires at least 4 distinct digits")
    if digits in "0123456789" or digits in "9876543210":
        raise ValueError("HomeKit PIN rejected: sequential digits are not allowed")
    return cleaned


def validate_bind_ip(bind_ip: str) -> str:
    raw = bind_ip.strip()
    if not raw or raw in {"0.0.0.0", "::", "*"}:
        raise ValueError("bridge.workers.homekit.bind_ip must be an explicit LAN IP (0.0.0.0 forbidden)")
    try:
        ip = ipaddress.ip_address(raw)
    except ValueError as exc:
        raise ValueError(f"invalid bind_ip: {raw!r}") from exc
    if ip.is_unspecified or ip.is_multicast:
        raise ValueError(f"bind_ip must be a unicast address, got {raw!r}")
    return str(ip)


def parse_loopback_addr(addr: str, label: str) -> tuple[str, int]:
    raw = addr.strip()
    parsed = urlparse(raw if "://" in raw else f"http://{raw}")
    host = parsed.hostname or ""
    port = parsed.port or 0
    if not host or not (1 <= port <= 65535):
        raise ValueError(f"invalid {label}: {addr!r}")
    if host.lower() == "localhost":
        return "127.0.0.1", port
    try:
        ip = ipaddress.ip_address(host)
    except ValueError as exc:
        raise ValueError(f"{label} must use loopback address, got {host!r}") from exc
    if not ip.is_loopback:
        raise ValueError(f"{label} must use loopback address (127.0.0.1/::1), got {host!r}")
    return str(ip), port


def load_settings(config_path: str | None) -> HomeKitWorkerSettings:
    """Read ONLY bridge.listen_addr, bridge.token, and bridge.workers.homekit."""
    raw_path = config_path or os.environ.get("TARS_CONFIG") or "~/.tars/config.json"
    p = Path(raw_path).expanduser()
    bridge_cfg: dict[str, Any] = {}
    hk_cfg: dict[str, Any] = {}
    if p.exists():
        raw = json.loads(p.read_text(encoding="utf-8"))
        if isinstance(raw, dict) and isinstance(raw.get("bridge"), dict):
            bridge_cfg = raw["bridge"]
            workers = bridge_cfg.get("workers")
            if isinstance(workers, dict) and isinstance(workers.get("homekit"), dict):
                hk_cfg = workers["homekit"]

    token = (os.environ.get("TARS_BRIDGE_TOKEN") or str(bridge_cfg.get("token") or "")).strip()
    if not token:
        raise ValueError("bridge.token (or TARS_BRIDGE_TOKEN) must not be empty")

    pin = validate_pin(os.environ.get("TARS_HOMEKIT_PIN") or str(hk_cfg.get("pin") or ""))
    bind_ip = validate_bind_ip(os.environ.get("TARS_HOMEKIT_BIND_IP") or str(hk_cfg.get("bind_ip") or ""))
    hap_port = int(hk_cfg.get("hap_port") or 51826)
    if not (1 <= hap_port <= 65535):
        raise ValueError(f"invalid hap_port: {hap_port}")

    listen_addr = str(bridge_cfg.get("listen_addr") or "127.0.0.1:8788").strip()
    parse_loopback_addr(listen_addr, "bridge.listen_addr")

    sync_listen_addr = str(hk_cfg.get("sync_listen_addr") or "127.0.0.1:8789").strip()
    parse_loopback_addr(sync_listen_addr, "bridge.workers.homekit.sync_listen_addr")

    bridge_name = str(hk_cfg.get("bridge_name") or "TARS Bridge").strip() or "TARS Bridge"
    state_file = Path(str(hk_cfg.get("state_file") or "~/.tars/homekit/accessory.state")).expanduser()

    return HomeKitWorkerSettings(
        bridge_name=bridge_name,
        listen_addr=listen_addr,
        sync_listen_addr=sync_listen_addr,
        token=token,
        bind_ip=bind_ip,
        hap_port=hap_port,
        pin=pin,
        state_file=state_file,
    )


def ensure_secure_state_dir(state_file: Path) -> None:
    state_file.parent.mkdir(parents=True, exist_ok=True)
    os.chmod(state_file.parent, 0o700)
    if state_file.exists():
        os.chmod(state_file, 0o600)


class TarsBridgeClient:
    """Loopback HTTP client speaking TARS's protocol-agnostic Bridge contract."""

    def __init__(self, listen_addr: str, token: str, timeout_sec: float = 2.0) -> None:
        host, port = parse_loopback_addr(listen_addr, "bridge.listen_addr")
        self.base_url = f"http://{host}:{port}"
        self._token = token
        self._timeout = aiohttp.ClientTimeout(total=timeout_sec)

    async def trigger_action(self, action: str, event_id: str | None = None) -> tuple[int, str]:
        url = f"{self.base_url}/internal/bridge/trigger"
        headers = {"Authorization": f"Bearer {self._token}"}
        payload = {
            "source": SOURCE_NAME,
            "action": action,
            "event_id": event_id or f"hk_{uuid.uuid4().hex[:12]}",
        }
        async with aiohttp.ClientSession(timeout=self._timeout) as session:
            async with session.post(url, json=payload, headers=headers) as resp:
                return resp.status, await resp.text()

    async def fetch_muted(self) -> bool | None:
        url = f"{self.base_url}/internal/bridge/state"
        headers = {"Authorization": f"Bearer {self._token}"}
        try:
            async with aiohttp.ClientSession(timeout=self._timeout) as session:
                async with session.get(url, headers=headers) as resp:
                    if resp.status == 200:
                        data = await resp.json()
                        states = data.get("states") if isinstance(data, dict) else None
                        if isinstance(states, dict) and isinstance(states.get("muted"), bool):
                            return states["muted"]
        except Exception as exc:
            LOG.warning("Failed to fetch initial bridge state: %s", type(exc).__name__)
        return None


ActionDispatcher = Callable[[str], Awaitable[Any]]


class MomentarySwitch(Accessory):
    """Momentary switch that triggers a semantic action on True and bounces back to False."""

    category = CATEGORY_SWITCH

    def __init__(
        self,
        driver: AccessoryDriver,
        display_name: str,
        aid: int,
        action: str,
        dispatch: ActionDispatcher,
        bounce_delay_sec: float = 0.6,
    ) -> None:
        super().__init__(driver, display_name, aid=aid)
        self.action = action
        self._dispatch = dispatch
        self._bounce_delay_sec = bounce_delay_sec
        self._bouncing = False

        serv = self.add_preload_service("Switch")
        self.char_on = serv.configure_char("On", value=False, setter_callback=self.on_set)

    def on_set(self, value: Any) -> None:
        if self._bouncing or not bool(value):
            return
        loop = getattr(self.driver, "loop", None) or asyncio.get_running_loop()
        loop.create_task(self._trigger_and_bounce())

    async def _trigger_and_bounce(self) -> None:
        try:
            await self._dispatch(self.action)
        except Exception as exc:
            LOG.warning("Bridge action %s dispatch failed: %s", self.action, type(exc).__name__)
        await asyncio.sleep(self._bounce_delay_sec)
        self._bouncing = True
        try:
            self.char_on.set_value(False, should_notify=True)
        finally:
            self._bouncing = False


class StatefulMuteSwitch(Accessory):
    """Stateful mute switch synchronized bidirectionally via TARS Bridge HTTP contract."""

    category = CATEGORY_SWITCH

    def __init__(
        self,
        driver: AccessoryDriver,
        display_name: str,
        aid: int,
        dispatch: ActionDispatcher,
    ) -> None:
        super().__init__(driver, display_name, aid=aid)
        self._dispatch = dispatch
        self._suppress_external = False

        serv = self.add_preload_service("Switch")
        self.char_on = serv.configure_char("On", value=False, setter_callback=self.on_set)

    def on_set(self, value: Any) -> None:
        if self._suppress_external:
            return
        action = "mute_on" if bool(value) else "mute_off"
        loop = getattr(self.driver, "loop", None) or asyncio.get_running_loop()
        loop.create_task(self._safe_dispatch(action))

    async def _safe_dispatch(self, action: str) -> None:
        try:
            await self._dispatch(action)
        except Exception as exc:
            LOG.warning("Bridge action %s dispatch failed: %s", action, type(exc).__name__)

    def apply_external_mute(self, muted: bool, notify: bool = True) -> bool:
        """Idempotently update characteristic from Go without echoing back. Returns True if changed."""
        target = bool(muted)
        if bool(self.char_on.value) == target:
            return False
        self._suppress_external = True
        try:
            self.char_on.set_value(target, should_notify=notify)
            return True
        finally:
            self._suppress_external = False


def build_bridge(
    driver: AccessoryDriver,
    dispatch: ActionDispatcher,
    bridge_name: str = "TARS Bridge",
    bounce_delay_sec: float = 0.6,
) -> tuple[Bridge, MomentarySwitch, MomentarySwitch, StatefulMuteSwitch]:
    bridge = Bridge(driver, bridge_name)
    briefing = MomentarySwitch(driver, "TARS 早间简报", AID_BRIEFING, "briefing", dispatch, bounce_delay_sec)
    ocr_inbox = MomentarySwitch(driver, "TARS 收件箱 OCR 归档", AID_OCR_INBOX, "ocr_inbox", dispatch, bounce_delay_sec)
    mute_tts = StatefulMuteSwitch(driver, "TARS 静音播报", AID_MUTE_TTS, dispatch)
    bridge.add_accessory(briefing)
    bridge.add_accessory(ocr_inbox)
    bridge.add_accessory(mute_tts)
    driver.add_accessory(accessory=bridge)
    return bridge, briefing, ocr_inbox, mute_tts


def build_sync_app(token: str, mute_switch: StatefulMuteSwitch) -> web.Application:
    app = web.Application(client_max_size=64 * 1024)

    async def handle_state_sync(request: web.Request) -> web.Response:
        auth = request.headers.get("Authorization", "")
        prefix = "Bearer "
        if not auth.startswith(prefix) or not hmac.compare_digest(auth[len(prefix):], token):
            return web.json_response({"ok": False, "error": "unauthorized"}, status=401)
        try:
            data = await request.json()
        except Exception:
            return web.json_response({"ok": False, "error": "invalid json"}, status=400)

        states = data.get("states") if isinstance(data, dict) else None
        if not isinstance(states, dict) or not isinstance(states.get("muted"), bool):
            return web.json_response({"ok": False, "error": "states.muted boolean is required"}, status=400)

        changed = mute_switch.apply_external_mute(states["muted"], notify=True)
        return web.json_response({
            "ok": True,
            "changed": changed,
            "states": {"muted": bool(mute_switch.char_on.value)},
        })

    app.router.add_post("/state", handle_state_sync)
    return app


def run_dry_run(settings: HomeKitWorkerSettings) -> dict[str, Any]:
    """Validate config, PIN, fixed AIDs, and HAP serialization without starting mDNS or touching real state."""
    loop = asyncio.new_event_loop()
    try:
        with tempfile.TemporaryDirectory(prefix="tars_hk_dryrun_") as tmpdir:
            driver = AccessoryDriver(
                address=settings.bind_ip,
                listen_address=settings.bind_ip,
                advertised_address=settings.bind_ip,
                port=settings.hap_port,
                persist_file=str(Path(tmpdir) / "accessory.state"),
                pincode=settings.pin.encode("ascii"),
                loop=loop,
                advertise=False,
            )

            async def noop_dispatch(_action: str) -> None:
                return None

            bridge, briefing, ocr_inbox, mute_tts = build_bridge(driver, noop_dispatch, settings.bridge_name)
            hap_payload = bridge.to_HAP()
            return {
                "status": "dry_run_ok",
                "source": SOURCE_NAME,
                "bridge_name": settings.bridge_name,
                "bind_ip": settings.bind_ip,
                "hap_port": settings.hap_port,
                "listen_addr": settings.listen_addr,
                "sync_listen_addr": settings.sync_listen_addr,
                "state_file": str(settings.state_file),
                "bridge_aid": bridge.aid,
                "accessories": [
                    {"name": briefing.display_name, "aid": briefing.aid, "action": briefing.action, "type": "momentary"},
                    {"name": ocr_inbox.display_name, "aid": ocr_inbox.aid, "action": ocr_inbox.action, "type": "momentary"},
                    {"name": mute_tts.display_name, "aid": mute_tts.aid, "actions": ["mute_on", "mute_off"], "type": "stateful"},
                ],
                "hap_accessories_count": len(hap_payload),
            }
    finally:
        loop.close()


async def run_bridge(settings: HomeKitWorkerSettings) -> None:
    ensure_secure_state_dir(settings.state_file)
    first_run = not settings.state_file.exists()

    loop = asyncio.get_running_loop()
    client = TarsBridgeClient(settings.listen_addr, settings.token)

    azc = AsyncZeroconf(interfaces=[settings.bind_ip])
    driver = AccessoryDriver(
        address=settings.bind_ip,
        listen_address=settings.bind_ip,
        advertised_address=settings.bind_ip,
        port=settings.hap_port,
        persist_file=str(settings.state_file),
        pincode=settings.pin.encode("ascii"),
        loop=loop,
        async_zeroconf_instance=azc,
        advertise=True,
    )
    _, _, _, mute_switch = build_bridge(driver, client.trigger_action, settings.bridge_name)

    initial_muted = await client.fetch_muted()
    if initial_muted is not None:
        mute_switch.apply_external_mute(initial_muted, notify=False)

    sync_host, sync_port = parse_loopback_addr(settings.sync_listen_addr, "bridge.workers.homekit.sync_listen_addr")
    sync_app = build_sync_app(settings.token, mute_switch)
    runner = web.AppRunner(sync_app)
    await runner.setup()
    site = web.TCPSite(runner, host=sync_host, port=sync_port)
    await site.start()

    await driver.async_start()
    if settings.state_file.exists():
        os.chmod(settings.state_file, 0o600)

    if first_run:
        # Print pairing PIN only once on initial setup; never log PIN or token routinely.
        print(f"[TARS Bridge/HomeKit] First-run setup on {settings.bind_ip}:{settings.hap_port} | Pairing PIN: {settings.pin}", flush=True)
    else:
        LOG.info("TARS HomeKit Bridge running on %s:%d (state loaded)", settings.bind_ip, settings.hap_port)

    stop_event = asyncio.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        try:
            loop.add_signal_handler(sig, stop_event.set)
        except NotImplementedError:
            pass

    await stop_event.wait()
    await driver.async_stop()
    await azc.async_close()
    await runner.cleanup()


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    parser = argparse.ArgumentParser(description="TARS Apple Home (HomeKit) Bridge Worker")
    parser.add_argument("--config", default=None, help="Path to tars config.json")
    parser.add_argument("--dry-run", action="store_true", help="Validate config, PIN, and HAP schema without starting mDNS")
    args = parser.parse_args()

    try:
        settings = load_settings(args.config)
    except Exception as exc:
        print(f"[homekit config error] {exc}", file=sys.stderr)
        sys.exit(2)

    if args.dry_run:
        print(json.dumps(run_dry_run(settings), ensure_ascii=False, indent=2))
        return

    asyncio.run(run_bridge(settings))


if __name__ == "__main__":
    main()
