#!/usr/bin/env bash
# Testbed orchestrator for two SerialGateway instances (srv-a / srv-b).
#
# Modes:
#   up      docker if the daemon is usable, otherwise local (default)
#   docker  build the image, start both containers, smoke, then tear down
#   local   build a Linux binary, run both instances as host processes, smoke
#   serve   run one instance in the foreground (image entrypoint)
#   smoke   run the smoke checks against both HTTP ports
#   down    stop locally recorded exact PIDs / the compose project
#
# All runtime state lives under tests/testbed/.run/:
#   .run/bin/                    locally built serial-gateway
#   .run/local/<instance>/       cwd: COM3 symlink, config, host_key, logs
#   .run/docker/<instance>/      bind-mounted container cwd
#
# Cleanup never uses pattern matching: PIDs come from exact pid files and are
# re-validated against /proc/<pid>/cwd or cmdline before a signal is sent.
set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
RUN_DIR="$SCRIPT_DIR/.run"
LOCAL_DIR="$RUN_DIR/local"
DOCKER_DIR="$RUN_DIR/docker"
BIN_DIR="$RUN_DIR/bin"
COMPOSE_FILE="$SCRIPT_DIR/compose.yaml"
PROJECT="serialgateway-testbed"

INSTANCES=(srv-a srv-b)
HTTP_PORTS=(19080 19081)
SSH_BASES=(32100 32200)

GO_BIN=${GO:-/home/yicong.wu/go/bin/go}
if ! command -v "$GO_BIN" >/dev/null 2>&1; then
  GO_BIN=go
fi

MODE=""
KEEP=0
CLEAN=0

log() { printf '[testbed] %s\n' "$*" >&2; }
die() { printf '[testbed] ERROR: %s\n' "$*" >&2; exit 1; }

usage() {
  sed -n '2,26p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

need_tools() {
  local missing=()
  command -v python3 >/dev/null 2>&1 || missing+=(python3)
  command -v curl >/dev/null 2>&1 || missing+=(curl)
  ((${#missing[@]} == 0)) || die "missing required tools: ${missing[*]}"
}

# ---------------------------------------------------------------------------
# shared helpers
# ---------------------------------------------------------------------------
instance_index() {
  local name=$1 i
  for i in "${!INSTANCES[@]}"; do
    if [[ "${INSTANCES[$i]}" == "$name" ]]; then
      echo "$i"
      return 0
    fi
  done
  die "unknown instance $name"
}

http_get() {
  # $1 = url, $2 = optional max time
  curl -sS --max-time "${2:-5}" "$1"
}

wait_http() {
  local url=$1 timeout=${2:-15} i
  for ((i = 0; i < timeout * 10; i++)); do
    if http_get "$url" 1 >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.1
  done
  return 1
}

wait_file() {
  local path=$1 timeout=${2:-10} i
  for ((i = 0; i < timeout * 100; i++)); do
    [[ -s "$path" ]] && return 0
    sleep 0.01
  done
  return 1
}

tcp_open() {
  python3 - "$1" "$2" <<'PY'
import socket, sys
host, port = sys.argv[1], int(sys.argv[2])
try:
    with socket.create_connection((host, port), 2):
        pass
except OSError as exc:
    print(f"tcp {host}:{port} failed: {exc}", file=sys.stderr)
    sys.exit(1)
PY
}

write_config() {
  # $1 dir, $2 http port, $3 ssh base port, $4 bind host
  local dir=$1 http=$2 base=$3 bind=$4
  cat >"$dir/serial-gateway.yaml" <<YAML
gateway:
  host: "$bind"
  http_port: $http

serial_defaults:
  baudrate: 115200
  timeout: 5s
  bytesize: 8
  parity: "N"
  stopbits: 1
  write_timeout: 2s
  exec_silence_timeout: 1s
  exec_max_duration: 10s

serial_discovery:
  enabled: false

ring_buffer:
  max_lines: 2000
  max_bytes: 1048576

ssh:
  base_port: $base
  bind_address: "$bind"
  auth:
    type: "password"
    password: "testbed"

reconnect:
  initial_interval: 200ms
  max_interval: 2s
  discard_input_on_disconnect: true

file_recording:
  output_dir: "serial_logs"
  max_size_mb: 5
  trim_size_mb: 1

logging:
  level: "info"
  format: "text"
  output: "file"
  file_path: "gateway.log"
  max_size_mb: 5
  max_age_days: 1
  max_backups: 1
  compress: false

ports:
  - device: "COM3"
    baudrate: 115200
YAML
}

kill_pidfile() {
  # $1 pid file, $2 gateway|board, $3 instance dir
  local pidfile=$1 kind=$2 dir=$3 pid
  [[ -f "$pidfile" ]] || return 0
  pid=$(tr -d '[:space:]' <"$pidfile")
  rm -f "$pidfile"
  [[ -n "$pid" ]] || return 0
  if ! kill -0 "$pid" 2>/dev/null; then
    return 0
  fi
  case "$kind" in
    gateway)
      local cwd
      cwd=$(readlink -f "/proc/$pid/cwd" 2>/dev/null || true)
      if [[ "$cwd" != "$(readlink -f "$dir")" ]]; then
        log "skip pid $pid: cwd $cwd does not match $dir"
        return 0
      fi
      ;;
    board)
      if ! tr '\0' ' ' <"/proc/$pid/cmdline" 2>/dev/null | grep -qF -- "$dir/.board.path"; then
        log "skip pid $pid: cmdline does not reference $dir/.board.path"
        return 0
      fi
      ;;
    *)
      log "skip pid $pid: unknown kind $kind"
      return 0
      ;;
  esac
  log "stopping $kind pid $pid ($dir)"
  kill -TERM "$pid" 2>/dev/null || true
  local i
  for ((i = 0; i < 50; i++)); do
    kill -0 "$pid" 2>/dev/null || return 0
    sleep 0.1
  done
  log "pid $pid did not exit, sending SIGKILL"
  kill -KILL "$pid" 2>/dev/null || true
}

# ---------------------------------------------------------------------------
# local mode
# ---------------------------------------------------------------------------
build_local_binary() {
  mkdir -p "$BIN_DIR"
  log "building Linux serial-gateway -> $BIN_DIR/serial-gateway"
  (
    cd "$REPO_ROOT"
    CGO_ENABLED=0 GOOS=linux "$GO_BIN" build -trimpath -o "$BIN_DIR/serial-gateway" ./cmd/serial-gateway/
  ) || die "go build failed"
}

start_local_instance() {
  local name=$1 http=$2 base=$3
  local dir="$LOCAL_DIR/$name"
  mkdir -p "$dir/serial_logs"
  rm -f "$dir/COM3" "$dir/.board.path" "$dir/board.pid" "$dir/gateway.pid"

  # shellcheck disable=SC2086 # SG_BOARD_ARGS is a deliberately split arg list
  python3 "$SCRIPT_DIR/board.py" \
    --name "$name" \
    --path-file "$dir/.board.path" \
    ${SG_BOARD_ARGS:-} >"$dir/board.log" 2>&1 &
  echo $! >"$dir/board.pid"
  wait_file "$dir/.board.path" 10 || die "board $name did not publish a PTY path"
  local pts
  pts=$(head -n1 "$dir/.board.path")
  [[ -e "$pts" ]] || die "board $name reported missing PTY $pts"
  ln -sfn "$pts" "$dir/COM3"

  write_config "$dir" "$http" "$base" "127.0.0.1"

  (
    cd "$dir"
    exec "$BIN_DIR/serial-gateway" --config serial-gateway.yaml
  ) >"$dir/gateway.log" 2>&1 &
  echo $! >"$dir/gateway.pid"

  log "$name: board pid $(cat "$dir/board.pid") pty $pts, gateway pid $(cat "$dir/gateway.pid") http :$http ssh base $base"
}

cleanup_local() {
  local name
  for name in "${INSTANCES[@]}"; do
    local dir="$LOCAL_DIR/$name"
    kill_pidfile "$dir/gateway.pid" gateway "$dir"
    kill_pidfile "$dir/board.pid" board "$dir"
  done
}

start_local() {
  need_tools
  build_local_binary
  mkdir -p "$LOCAL_DIR"
  local i
  for i in "${!INSTANCES[@]}"; do
    start_local_instance "${INSTANCES[$i]}" "${HTTP_PORTS[$i]}" "${SSH_BASES[$i]}"
  done
  if ((KEEP == 0)); then
    trap cleanup_local EXIT INT TERM
  fi
  local i
  for i in "${!INSTANCES[@]}"; do
    wait_http "http://127.0.0.1:${HTTP_PORTS[$i]}/api/mappings" 15 ||
      die "${INSTANCES[$i]} did not become ready; see $LOCAL_DIR/${INSTANCES[$i]}/gateway.log"
  done
  log "both instances ready"
  smoke_all "$LOCAL_DIR"
  if ((KEEP == 0)); then
    log "smoke passed; stopping instances (trap)"
    trap - EXIT INT TERM
    cleanup_local
  else
    log "keeping instances running; stop with: $0 down"
    for i in "${!INSTANCES[@]}"; do
      log "  ${INSTANCES[$i]}: http://127.0.0.1:${HTTP_PORTS[$i]} ssh base ${SSH_BASES[$i]} (COM3 -> $(( SSH_BASES[i] + 3 )))"
    done
  fi
}

stop_local() {
  cleanup_local
}

# ---------------------------------------------------------------------------
# docker mode
# ---------------------------------------------------------------------------
docker_usable() {
  command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1
}

compose() {
  docker compose -p "$PROJECT" -f "$COMPOSE_FILE" "$@"
}

pick_image() {
  # Prefer the default Docker Hub name; fall back to the configured mirror.
  local name=$1 mirror=${SG_TESTBED_REGISTRY_MIRROR:-docker.m.daocloud.io/library}
  if docker image inspect "$name" >/dev/null 2>&1; then
    echo "$name"
    return 0
  fi
  if docker image inspect "$mirror/$name" >/dev/null 2>&1; then
    echo "$mirror/$name"
    return 0
  fi
  if docker pull "$mirror/$name" >/dev/null 2>&1; then
    echo "$mirror/$name"
    return 0
  fi
  echo "$name"
}

start_docker() {
  need_tools
  docker_usable || die "docker daemon unavailable (try: sudo systemctl start docker, or use '$0 local')"
  mkdir -p "$DOCKER_DIR"
  local i
  for i in "${!INSTANCES[@]}"; do
    mkdir -p "$DOCKER_DIR/${INSTANCES[$i]}/serial_logs"
  done

  export SG_UID SG_GID
  SG_UID=$(id -u)
  SG_GID=$(id -g)
  export SG_TESTBED_GO_IMAGE=${SG_TESTBED_GO_IMAGE:-$(pick_image "golang:1.26-bookworm")}
  export SG_TESTBED_RUNTIME_IMAGE=${SG_TESTBED_RUNTIME_IMAGE:-$(pick_image "debian:bookworm-slim")}
  log "base images: $SG_TESTBED_GO_IMAGE / $SG_TESTBED_RUNTIME_IMAGE"

  compose build
  compose up -d
  if ((KEEP == 0)); then
    trap 'compose down --remove-orphans >/dev/null 2>&1 || true' EXIT INT TERM
  fi
  local i
  for i in "${!INSTANCES[@]}"; do
    wait_http "http://127.0.0.1:${HTTP_PORTS[$i]}/api/mappings" 30 ||
      { compose logs --no-color "${INSTANCES[$i]}" >&2 || true; die "${INSTANCES[$i]} did not become ready"; }
  done
  log "both containers ready"
  smoke_all "$DOCKER_DIR"
  if ((KEEP == 0)); then
    log "smoke passed; tearing down compose project $PROJECT"
    trap - EXIT INT TERM
    compose down --remove-orphans
  else
    log "keeping containers running; stop with: $0 down"
  fi
}

stop_docker() {
  if command -v docker >/dev/null 2>&1; then
    compose down --remove-orphans >/dev/null 2>&1 || true
  fi
}

# ---------------------------------------------------------------------------
# serve mode (container entrypoint)
# ---------------------------------------------------------------------------
serve_instance() {
  local name=${SG_INSTANCE:-srv-a}
  local http=${SG_HTTP_PORT:-19080}
  local base=${SG_SSH_BASE_PORT:-32100}
  local dir=${SG_CWD:-/srv/serialgateway}
  local bind=${SG_BIND_HOST:-""}
  local bin=${SG_TESTBED_BIN:-/usr/local/bin/serial-gateway}
  mkdir -p "$dir/serial_logs"
  rm -f "$dir/COM3" "$dir/.board.path"

  # shellcheck disable=SC2086
  python3 /opt/testbed/board.py \
    --name "$name" \
    --path-file "$dir/.board.path" \
    ${SG_BOARD_ARGS:-} >"$dir/board.log" 2>&1 &
  local board_pid=$!
  local gw_pid=0
  local stopping=0

  stop_children() {
    stopping=1
    kill -INT "$gw_pid" 2>/dev/null || true
    kill -TERM "$board_pid" 2>/dev/null || true
  }
  trap stop_children TERM INT

  if ! wait_file "$dir/.board.path" 10; then
    echo "[serve] board did not create a PTY" >&2
    kill -TERM "$board_pid" 2>/dev/null || true
    exit 1
  fi
  local pts
  pts=$(head -n1 "$dir/.board.path")
  ln -sfn "$pts" "$dir/COM3"
  write_config "$dir" "$http" "$base" "$bind"

  (
    cd "$dir"
    exec "$bin" --config serial-gateway.yaml
  ) &
  gw_pid=$!
  echo "[serve] $name board=$board_pid gateway=$gw_pid pty=$pts http=:$http ssh_base=$base"

  local rc=0
  wait "$gw_pid" || rc=$?
  kill -TERM "$board_pid" 2>/dev/null || true
  wait "$board_pid" 2>/dev/null || true
  if ((stopping == 1)); then
    rc=0
  fi
  exit "$rc"
}

# ---------------------------------------------------------------------------
# smoke
# ---------------------------------------------------------------------------
smoke_one() {
  local name=$1 http_port=$2 ssh_base=$3 dir=$4
  local base="http://127.0.0.1:$http_port"
  local ssh_port=$((ssh_base + 3))
  local failures=0

  log "[$name] GET /api/ports"
  local ports
  ports=$(http_get "$base/api/ports" 5) || { log "[$name] /api/ports request failed"; return 1; }
  if ! grep -q '"ports"' <<<"$ports"; then
    log "[$name] /api/ports response missing \"ports\": $ports"
    failures=$((failures + 1))
  fi

  log "[$name] GET /api/mappings"
  local mappings
  mappings=$(http_get "$base/api/mappings" 5) || { log "[$name] /api/mappings request failed"; return 1; }
  if ! grep -q '"serial_port":"COM3"' <<<"$mappings"; then
    log "[$name] COM3 mapping missing: $mappings"
    failures=$((failures + 1))
  fi
  if ! grep -q "\"ssh_port\":$ssh_port" <<<"$mappings"; then
    log "[$name] expected ssh_port $ssh_port: $mappings"
    failures=$((failures + 1))
  fi

  log "[$name] GET /api/mappings/COM3/exec?cmd=help%0A"
  local exec_out
  exec_out=$(http_get "$base/api/mappings/COM3/exec?cmd=help%0A&silence_timeout=1&max_duration=5" 12) ||
    { log "[$name] exec request failed"; return 1; }
  if ! grep -q 'help - list available commands' <<<"$exec_out"; then
    log "[$name] exec output missing help text: $exec_out"
    failures=$((failures + 1))
  fi
  if ! grep -q 'event: done' <<<"$exec_out"; then
    log "[$name] exec stream missing done event: $exec_out"
    failures=$((failures + 1))
  fi

  log "[$name] TCP connect ssh port $ssh_port"
  if ! tcp_open 127.0.0.1 "$ssh_port"; then
    failures=$((failures + 1))
  fi

  log "[$name] recorder file serial_logs/COM3"
  local rec="$dir/$name/serial_logs/COM3" i
  for ((i = 0; i < 30; i++)); do
    [[ -s "$rec" ]] && break
    sleep 0.1
  done
  if [[ ! -s "$rec" ]]; then
    log "[$name] recorder file $rec is missing or empty (non-fatal warning)"
  fi

  if ((failures > 0)); then
    log "[$name] SMOKE FAILED ($failures checks)"
    return 1
  fi
  log "[$name] smoke OK (http :$http_port, COM3 ssh :$ssh_port)"
}

smoke_all() {
  local root=$1
  local i rc=0
  for i in "${!INSTANCES[@]}"; do
    smoke_one "${INSTANCES[$i]}" "${HTTP_PORTS[$i]}" "${SSH_BASES[$i]}" "$root" || rc=1
  done
  ((rc == 0)) || die "smoke checks failed"
}

# ---------------------------------------------------------------------------
# dispatch
# ---------------------------------------------------------------------------
while (($# > 0)); do
  case "$1" in
    up | docker | local | serve | smoke | down)
      MODE=$1
      shift
      ;;
    --keep) KEEP=1; shift ;;
    --clean) CLEAN=1; shift ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      die "unknown argument: $1 (see --help)"
      ;;
  esac
done

case "${MODE:-up}" in
  up)
    if docker_usable; then
      start_docker
    else
      log "docker unavailable, falling back to local mode"
      start_local
    fi
    ;;
  docker) start_docker ;;
  local) start_local ;;
  serve) serve_instance ;;
  smoke)
    need_tools
    root=$LOCAL_DIR
    [[ -d "$DOCKER_DIR/srv-a" && ! -d "$LOCAL_DIR/srv-a" ]] && root=$DOCKER_DIR
    smoke_all "$root"
    ;;
  down)
    stop_local
    stop_docker
    ;;
esac

if ((CLEAN == 1)); then
  log "removing $RUN_DIR"
  rm -rf -- "$RUN_DIR"
fi
