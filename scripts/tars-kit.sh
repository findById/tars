#!/usr/bin/env bash
# TARS Developer Hardware Kit — Zero-Pollution User-Space Manager & ARM64 Packager
# Works identically on macOS Apple Silicon and Raspberry Pi 5 (Ubuntu 24.04 ARM64).

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TARS_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
AGENT_DIR="${TARS_AGENT_DIR:-$(cd "${TARS_DIR}/.." && pwd)/tars-agent}"
RUNTIME_DIR="${HOME}/.tars/runtime"
LOG_DIR="${HOME}/.tars/logs"
TARS_PID="${RUNTIME_DIR}/tars.pid"
AGENT_PID="${RUNTIME_DIR}/tars-agent.pid"

mkdir -p "${RUNTIME_DIR}" "${LOG_DIR}"

detect_bin() {
  local base="$1"
  local os arch
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  arch="$(uname -m)"
  if [[ "${arch}" == "aarch64" ]]; then arch="arm64"; fi
  if [[ -x "${base}" ]]; then
    echo "${base}"
  elif [[ -x "${base}-${os}-${arch}" ]]; then
    echo "${base}-${os}-${arch}"
  else
    echo ""
  fi
}

is_running() {
  local pidfile="$1"
  if [[ -f "${pidfile}" ]]; then
    local pid
    pid="$(cat "${pidfile}" 2>/dev/null || true)"
    if [[ -n "${pid}" ]] && kill -0 "${pid}" 2>/dev/null; then
      return 0
    fi
  fi
  return 1
}

stop_proc() {
  local name="$1"
  local pidfile="$2"
  if ! is_running "${pidfile}"; then
    rm -f "${pidfile}"
    echo "[${name}] not running"
    return 0
  fi
  local pid
  pid="$(cat "${pidfile}")"
  kill -TERM "${pid}" 2>/dev/null || true
  for _ in $(seq 1 20); do
    if ! kill -0 "${pid}" 2>/dev/null; then
      rm -f "${pidfile}"
      echo "[${name}] stopped (pid ${pid})"
      return 0
    fi
    sleep 0.2
  done
  kill -KILL "${pid}" 2>/dev/null || true
  rm -f "${pidfile}"
  echo "[${name}] force-stopped (pid ${pid})"
}

cmd_start() {
  local tars_bin agent_bin agent_cfg
  tars_bin="$(detect_bin "${TARS_DIR}/bin/tars")"
  if [[ -z "${tars_bin}" ]]; then
    echo "error: tars binary not found under ${TARS_DIR}/bin (run 'make build' first)" >&2
    exit 1
  fi

  # Optional: start tars-agent privacy proxy if binary + config are present.
  agent_bin="$(detect_bin "${AGENT_DIR}/bin/tars-agent")"
  if [[ -z "${agent_bin}" ]]; then
    agent_bin="$(detect_bin "${TARS_DIR}/bin/tars-agent")"
  fi
  agent_cfg=""
  for cand in "${HOME}/.tars/tars-agent.json" "${AGENT_DIR}/config.json" "${TARS_DIR}/tars-agent.json"; do
    if [[ -f "${cand}" ]]; then
      agent_cfg="${cand}"
      break
    fi
  done

  if [[ -n "${agent_bin}" && -n "${agent_cfg}" ]]; then
    if is_running "${AGENT_PID}"; then
      echo "[tars-agent] already running (pid $(cat "${AGENT_PID}"))"
    else
      nohup "${agent_bin}" -config "${agent_cfg}" >>"${LOG_DIR}/tars-agent.log" 2>&1 &
      echo $! > "${AGENT_PID}"
      echo "[tars-agent] started (pid $(cat "${AGENT_PID}"), config=${agent_cfg})"
    fi
  else
    echo "[tars-agent] skipped (no config found at ~/.tars/tars-agent.json)"
  fi

  if is_running "${TARS_PID}"; then
    echo "[tars] already running (pid $(cat "${TARS_PID}"))"
  else
    (
      cd "${TARS_DIR}"
      nohup "${tars_bin}" --web --daemon >>"${LOG_DIR}/tars.log" 2>&1 &
      echo $! > "${TARS_PID}"
    )
    echo "[tars] started (pid $(cat "${TARS_PID}"), web console enabled)"
  fi
}

cmd_stop() {
  stop_proc "tars" "${TARS_PID}"
  stop_proc "tars-agent" "${AGENT_PID}"
}

cmd_status() {
  echo "=== TARS Hardware Kit Status ==="
  if is_running "${TARS_PID}"; then
    echo "tars       : RUNNING (pid $(cat "${TARS_PID}"))"
  else
    echo "tars       : STOPPED"
  fi
  if is_running "${AGENT_PID}"; then
    echo "tars-agent : RUNNING (pid $(cat "${AGENT_PID}"))"
  else
    echo "tars-agent : STOPPED"
  fi
  if [[ -x "${TARS_DIR}/workers/.venv/bin/python" ]]; then
    echo "worker venv: OK (${TARS_DIR}/workers/.venv)"
  else
    echo "worker venv: MISSING (run: cd workers && uv sync --extra ocr --extra tts --extra stt)"
  fi
  if [[ -d "${HOME}/.tars" ]]; then
    echo "vault size : $(du -sh "${HOME}/.tars" 2>/dev/null | awk '{print $1}')"
  fi
  echo "logs       : ${LOG_DIR}/tars.log"
}

cmd_logs() {
  tail -n 60 -f "${LOG_DIR}/tars.log" "${LOG_DIR}/tars-agent.log" 2>/dev/null || tail -n 60 "${LOG_DIR}/tars.log"
}

cmd_package_arm64() {
  local dist_dir stage_dir archive
  dist_dir="${TARS_DIR}/dist"
  stage_dir="${dist_dir}/tars-kit-linux-arm64"
  archive="${dist_dir}/tars-kit-linux-arm64.tar.gz"

  echo "[pack] cross-compiling tars (linux/arm64, CGO_ENABLED=0)..."
  (cd "${TARS_DIR}" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/tars-linux-arm64 ./cmd/tars)

  if [[ -d "${AGENT_DIR}/cmd/tars-agent" ]]; then
    echo "[pack] cross-compiling tars-agent (linux/arm64, CGO_ENABLED=0)..."
    (cd "${AGENT_DIR}" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/tars-agent-linux-arm64 ./cmd/tars-agent)
  fi

  rm -rf "${stage_dir}"
  mkdir -p "${stage_dir}/bin" "${stage_dir}/scripts" "${stage_dir}/workers" "${stage_dir}/skills"
  cp "${TARS_DIR}/bin/tars-linux-arm64" "${stage_dir}/bin/"
  if [[ -f "${AGENT_DIR}/bin/tars-agent-linux-arm64" ]]; then
    cp "${AGENT_DIR}/bin/tars-agent-linux-arm64" "${stage_dir}/bin/"
    cp "${AGENT_DIR}/config.example.json" "${stage_dir}/tars-agent.example.json"
  fi
  cp "${TARS_DIR}/config.example.json" "${stage_dir}/"
  cp "${TARS_DIR}/scripts/tars-kit.sh" "${stage_dir}/scripts/"
  chmod +x "${stage_dir}/scripts/tars-kit.sh"
  cp "${TARS_DIR}/deploy/kit/README-KIT.md" "${stage_dir}/README.md"
  cp "${TARS_DIR}/workers/pyproject.toml" "${stage_dir}/workers/"
  cp "${TARS_DIR}/workers/"*.py "${stage_dir}/workers/"
  if [[ -d "${TARS_DIR}/examples/skills" ]]; then
    cp -R "${TARS_DIR}/examples/skills/"* "${stage_dir}/skills/"
  fi
  if [[ -d "${TARS_DIR}/examples/plugins" ]]; then
    mkdir -p "${stage_dir}/plugins"
    cp -R "${TARS_DIR}/examples/plugins/"* "${stage_dir}/plugins/"
  fi

  tar -czf "${archive}" -C "${dist_dir}" "tars-kit-linux-arm64"
  rm -rf "${stage_dir}"
  echo "[pack] ready: ${archive} ($(du -h "${archive}" | awk '{print $1}'))"
}

case "${1:-status}" in
  start) cmd_start ;;
  stop) cmd_stop ;;
  restart) cmd_stop; cmd_start ;;
  status) cmd_status ;;
  logs) cmd_logs ;;
  package-arm64) cmd_package_arm64 ;;
  *)
    echo "Usage: $0 {start|stop|restart|status|logs|package-arm64}" >&2
    exit 2
    ;;
esac
