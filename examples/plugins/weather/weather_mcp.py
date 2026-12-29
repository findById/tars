#!/usr/bin/env python3
"""Official Reference TARS MCP Plugin: Live Weather (Open-Meteo + wttr.in fallback).

Demonstrates keeping external third-party network APIs out of the pure-Go TARS kernel.
"""

from __future__ import annotations

import argparse
import json
import os
import urllib.parse
import urllib.request
from typing import Any

from mcp.server import MCPServer

DRY_RUN = False

server = MCPServer(
    name="tars-weather-plugin",
    version="1.0.0",
    description="External weather lookup MCP plugin for TARS",
    log_level="WARNING",
)


def _http_get_json(url: str, timeout: float = 8.0) -> dict[str, Any]:
    req = urllib.request.Request(url, headers={"User-Agent": "tars-weather-plugin/1.0"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read(512 * 1024).decode("utf-8", errors="replace"))


def _describe_wmo(code: int) -> str:
    if code == 0:
        return "晴 / Clear"
    if code <= 3:
        return "多云 / Partly cloudy"
    if code in (45, 48):
        return "雾 / Fog"
    if 51 <= code <= 57:
        return "毛毛雨 / Drizzle"
    if 61 <= code <= 67:
        return "雨 / Rain"
    if 71 <= code <= 77:
        return "雪 / Snow"
    if 80 <= code <= 82:
        return "阵雨 / Showers"
    if code >= 95:
        return "雷暴 / Thunderstorm"
    return f"WMO({code})"


def _fetch_open_meteo(city: str) -> str:
    geo_url = "https://geocoding-api.open-meteo.com/v1/search?count=1&language=zh&name=" + urllib.parse.quote(city)
    geo = _http_get_json(geo_url)
    results = geo.get("results") or []
    if not results:
        raise ValueError(f"city {city!r} not found")
    loc = results[0]
    lat, lon = float(loc["latitude"]), float(loc["longitude"])
    fc_url = (
        f"https://api.open-meteo.com/v1/forecast?latitude={lat:.4f}&longitude={lon:.4f}"
        "&current=temperature_2m,apparent_temperature,relative_humidity_2m,weather_code,wind_speed_10m"
        "&daily=temperature_2m_max,temperature_2m_min,precipitation_probability_max&forecast_days=2&timezone=auto"
    )
    fc = _http_get_json(fc_url)
    cur = fc.get("current") or {}
    daily = fc.get("daily") or {}
    place_parts = [loc.get("name", city)]
    if loc.get("admin1") and loc["admin1"] != loc.get("name"):
        place_parts.append(loc["admin1"])
    if loc.get("country"):
        place_parts.append(loc["country"])
    out = (
        f"Location: {', '.join(place_parts)} | Now: {_describe_wmo(int(cur.get('weather_code', 0)))}, "
        f"{cur.get('temperature_2m')}°C (feels {cur.get('apparent_temperature')}°C), "
        f"humidity {cur.get('relative_humidity_2m')}%, wind {cur.get('wind_speed_10m')} km/h"
    )
    t_min = daily.get("temperature_2m_min") or []
    t_max = daily.get("temperature_2m_max") or []
    rain = daily.get("precipitation_probability_max") or [0]
    if t_min and t_max:
        out += f" | Today: {t_min[0]}~{t_max[0]}°C, rain {rain[0]}%"
    return out


def _fetch_wttr(city: str) -> str:
    url = f"https://wttr.in/{urllib.parse.quote(city)}?format=j1"
    data = _http_get_json(url)
    cur = (data.get("current_condition") or [{}])[0]
    desc = ((cur.get("weatherDesc") or [{}])[0]).get("value", "unknown")
    place = city
    if not place:
        area = (data.get("nearest_area") or [{}])[0]
        place = ((area.get("areaName") or [{}])[0]).get("value", "local")
    out = (
        f"Location: {place} | Now: {desc}, {cur.get('temp_C')}°C "
        f"(feels {cur.get('FeelsLikeC')}°C), humidity {cur.get('humidity')}%, wind {cur.get('windspeedKmph')} km/h"
    )
    weather = data.get("weather") or []
    if weather:
        out += f" | Today: {weather[0].get('mintempC')}~{weather[0].get('maxtempC')}°C"
    return out


@server.tool(
    name="get_weather",
    description="Fetch live weather conditions and today's forecast for a city (leave empty for local auto-detection).",
)
def get_weather(city: str = "") -> str:
    target = city.strip() or os.environ.get("TARS_DEFAULT_CITY", "").strip()
    if DRY_RUN:
        return f"Location: {target or 'local'} | Now: Clear (dry-run), 22.0°C"
    if target:
        try:
            return _fetch_open_meteo(target)
        except Exception:
            pass
    try:
        return _fetch_wttr(target)
    except Exception as exc:
        return f"weather lookup failed: {exc}"


def main() -> None:
    global DRY_RUN
    parser = argparse.ArgumentParser(description="TARS Weather MCP Plugin")
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    DRY_RUN = args.dry_run
    server.run(transport="stdio")


if __name__ == "__main__":
    main()
