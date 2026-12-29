#!/usr/bin/env bash
# User-space lifecycle manager for TARS core + optional local workers.
# Zero system pollution: stores PIDs & logs strictly under ~/.tars/runtime/.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
CONFIG_PATH="${TARS_CONFIG:-${HOME}/.tars/config.json}"
RUNTIME_DIR="${HOME}/.tars/runtime"
PID_DIR="${RUNTIME_DIR}/pids"
LOG_DIR="${RUNTIME_DIR}/logs"
TARS_BIN="${ROOT_DIR}/bin/tars"
WORKER_PY="${ROOT_DIR}/workers/.venv/bin/python"

if [[ ! -x "${WORKER_PY}" ]]; then
  WORKER_PY="$(command -v python3 || true)"
fi

mkdir -p "${PID_DIR}" "${LOG_DIR}"
chmod 700 "${RUNTIME_DIR}" "${PID_DIR}" "${LOG_DIR}" 2>/dev/null || true

# Inspect config.json cleanly without printing any secrets or tokens.
detect_components() {
  if [[ -z "${WORKER_PY}" || ! -f "${CONFIG_PATH}" ]]; then
    echo "MOCK_SWITCH=0"
    echo "MOCK_SWITCH_HOST=127.0.0.1"
    echo "MOCK_SWITCH_PORT=8766"
    echo "HOMEKIT=0"
    echo "BRIDGE_LISTEN="
    echo "SIRI_LISTEN="
    return
  fi
  "${WORKER_PY}" - "${CONFIG_PATH}" <<'PY'
import json, sys
from urllib.parse import urlparse

cfg_path = sys.argv[1]
try:
    cfg = json.loads(open(cfg_path, encoding="utf-8").read())
except Exception:
    cfg = {}

mock_switch = 0
ms_host, ms_port = "127.0.0.1", 8766
for srv in cfg.get("mcp_servers") or []:
    if not isinstance(srv, dict):
        continue
    if str(srv.get("transport", "")).lower() == "http" and "mock_switch" in str(srv.get("name", "")).lower():
        url = str(srv.get("url") or "")
        u = urlparse(url)
        if u.hostname in {"127.0.0.1", "localhost"} and u.port:
            mock_switch = 1
            ms_host = "127.0.0.1" if u.hostname == "localhost" else u.hostname
            ms_port = u.port
            break

bridge = cfg.get("bridge") if isinstance(cfg.get("bridge"), dict) else {}
bridge_enabled = bool(bridge.get("enabled"))
bridge_listen = str(bridge.get("listen_addr") or "") if bridge_enabled else ""
workers = bridge.get("workers") if isinstance(bridge.get("workers"), dict) else {}
hk = workers.get("homekit") if isinstance(workers.get("homekit"), dict) else {}
homekit = 1 if (bridge_enabled and hk.get("bind_ip") and hk.get("pin")) else 0

siri = cfg.get("siri") if isinstance(cfg.get("siri"), dict) else {}
siri_listen = str(siri.get("listen_addr") or "") if bool(siri.get("enabled")) else ""

print(f"MOCK_SWITCH={mock_switch}")
print(f"MOCK_SWITCH_HOST={ms_host}")
print(f"MOCK_SWITCH_PORT={ms_port}")
print(f"HOMEKIT={homekit}")
print(f"BRIDGE_LISTEN={bridge_listen}")
print(f"SIRI_LISTEN={siri_listen}")
PY
}

pid_file() { echo "${PID_DIR}/$1.pid"; }
log_file() { echo "${LOG_DIR}/$1.log"; }

is_running() {
  local name="$1"
  local pf
  pf="$(pid_file "$name")"
  if [[ -f "$pf" ]]; then
    local pid
    pid="$(cat "$pf" 2>/dev/null || true)"
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      return 0
    fi
    rm -f "$pf"
  fi
  return 1
}

wait_tcp() {
  local host="$1" port="$2" timeout_sec="$3"
  local i=0
  while (( i < timeout_sec * 10 )); do
    if "${WORKER_PY}" - "$host" "$port" <<'PY' >/dev/null 2>&1
import socket, sys
s = socket.socket()
s.settimeout(0.2)
try:
    s.connect((sys.argv[1], int(sys.argv[2])))
    sys.exit(0)
except Exception:
    sys.exit(1)
finally:
    s.close()
PY
    then
      return 0
    fi
    sleep 0.1
    i=$((i + 1))
  done
  return 1
}

start_proc() {
  local name="$1"
  shift
  if is_running "$name"; then
    echo "[ok]   ${name} already running (pid=$(cat "$(pid_file "$name")"))"
    return 0
  fi
  local lf pf
  lf="$(log_file "$name")"
  pf="$(pid_file "$name")"
  : > "$lf"
  chmod 600 "$lf" 2>/dev/null || true
  nohup "$@" </dev/null >>"$lf" 2>&1 &
  local pid=$!
  echo "$pid" > "$pf"
  echo "[start] ${name} (pid=${pid}, log=${lf})"
}

stop_proc() {
  local name="$1"
  local pf
  pf="$(pid_file "$name")"
  if ! is_running "$name"; then
    rm -f "$pf"
    echo "[skip] ${name} not running"
    return 0
  fi
  local pid
  pid="$(cat "$pf")"
  kill -TERM "$pid" 2>/dev/null || true
  local i=0
  while (( i < 50 )); do
    if ! kill -0 "$pid" 2>/dev/null; then
      rm -f "$pf"
      echo "[stop] ${name} (pid=${pid}) exited cleanly"
      return 0
    fi
    sleep 0.1
    i=$((i + 1))
  done
  kill -KILL "$pid" 2>/dev/null || true
  rm -f "$pf"
  echo "[stop] ${name} (pid=${pid}) force-killed"
}

load_components() {
  MOCK_SWITCH=0
  MOCK_SWITCH_HOST="127.0.0.1"
  MOCK_SWITCH_PORT="8766"
  HOMEKIT=0
  BRIDGE_LISTEN=""
  SIRI_LISTEN=""
  local k v
  while IFS='=' read -r k v; do
    case "$k" in
      MOCK_SWITCH)      MOCK_SWITCH="$v" ;;
      MOCK_SWITCH_HOST) MOCK_SWITCH_HOST="$v" ;;
      MOCK_SWITCH_PORT) MOCK_SWITCH_PORT="$v" ;;
      HOMEKIT)          HOMEKIT="$v" ;;
      BRIDGE_LISTEN)    BRIDGE_LISTEN="$v" ;;
      SIRI_LISTEN)      SIRI_LISTEN="$v" ;;
    esac
  done < <(detect_components)
}

cmd_up() {
  load_components

  if [[ ! -x "${TARS_BIN}" ]]; then
    echo "[build] building ${TARS_BIN}..."
    (cd "${ROOT_DIR}" && make build)
  fi

  if [[ "${MOCK_SWITCH}" == "1" ]]; then
    start_proc "mock_switch" "${WORKER_PY}" "${ROOT_DIR}/examples/plugins/mock_switch/mock_switch_mcp.py" \
      --transport streamable-http --host "${MOCK_SWITCH_HOST}" --port "${MOCK_SWITCH_PORT}"
    if wait_tcp "${MOCK_SWITCH_HOST}" "${MOCK_SWITCH_PORT}" 6; then
      echo "[ready] mock_switch listening on http://${MOCK_SWITCH_HOST}:${MOCK_SWITCH_PORT}/mcp"
    else
      echo "[warn] mock_switch did not open port ${MOCK_SWITCH_PORT} in time; check $(log_file mock_switch)" >&2
    fi
  fi

  start_proc "tars" "${TARS_BIN}" --daemon --config "${CONFIG_PATH}"
  local ready=0 i=0
  while (( i < 120 )); do
    if ! is_running "tars"; then
      echo "[error] tars exited prematurely:" >&2
      tail -n 20 "$(log_file tars)" >&2 || true
      exit 1
    fi
    if grep -q "TARS daemon online" "$(log_file tars)" 2>/dev/null; then
      ready=1
      break
    fi
    sleep 0.1
    i=$((i + 1))
  done
  if (( ready == 1 )); then
    grep "TARS daemon online" "$(log_file tars)" | tail -n 1
  else
    echo "[warn] tars started but readiness line not seen yet; check $(log_file tars)" >&2
  fi

  if [[ "${HOMEKIT}" == "1" ]]; then
    start_proc "homekit" "${WORKER_PY}" "${ROOT_DIR}/workers/homekit_hap.py" --config "${CONFIG_PATH}"
    sleep 1.5
    if ! is_running "homekit"; then
      echo "[error] homekit worker exited prematurely:" >&2
      tail -n 20 "$(log_file homekit)" >&2 || true
      exit 1
    fi
    if grep -q "Pairing PIN:" "$(log_file homekit)" 2>/dev/null; then
      grep "Pairing PIN:" "$(log_file homekit)" | tail -n 1
    else
      echo "[ready] homekit bridge running (log=$(log_file homekit))"
    fi
  fi
}

cmd_down() {
  stop_proc "homekit"
  stop_proc "tars"
  stop_proc "mock_switch"
}

cmd_status() {
  load_components
  echo "TARS User-Space Stack (config=${CONFIG_PATH})"
  for name in mock_switch tars homekit; do
    if is_running "$name"; then
      printf "  %-12s RUNNING  pid=%-7s log=%s\n" "$name" "$(cat "$(pid_file "$name")")" "$(log_file "$name")"
    else
      printf "  %-12s STOPPED  log=%s\n" "$name" "$(log_file "$name")"
    fi
  done
  [[ -n "${SIRI_LISTEN}" ]]   && echo "  Siri HTTP   : ${SIRI_LISTEN}"
  [[ -n "${BRIDGE_LISTEN}" ]] && echo "  Bridge HTTP : ${BRIDGE_LISTEN}"
}

cmd_logs() {
  local target="${1:-tars}"
  local follow="${2:-follow}"
  local lf
  lf="$(log_file "$target")"
  if [[ ! -f "$lf" ]]; then
    echo "No log file yet for '${target}' (${lf})"
    return 0
  fi
  if [[ "$follow" == "--no-follow" ]]; then
    tail -n 50 "$lf"
  else
    tail -n 50 -f "$lf"
  fi
}

case "${1:-status}" in
  up)      cmd_up ;;
  down)    cmd_down ;;
  restart) cmd_down; cmd_up ;;
  status)  cmd_status ;;
  logs)    cmd_logs "${2:-tars}" "${3:-follow}" ;;
  *)
    echo "Usage: $0 {up|down|restart|status|logs [tars|mock_switch|homekit] [--no-follow]}" >&2
    exit 2
    ;;
esac
