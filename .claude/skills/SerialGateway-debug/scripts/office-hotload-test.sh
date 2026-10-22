#!/usr/bin/env bash
# Windows 隔离热加载验收；实际执行须先获得用户明确授权。
set -euo pipefail

usage() {
  printf '%s\n' '用法: office-hotload-test.sh [--repo DIR] [--go FILE] [--runner FILE]' \
    '       [--ssh ALIAS] --output NEW_DIR [--count 1..100] [--plan-only]' \
    '默认本仓库、/home/yicong.wu/go/bin/go、已有 office-run.sh、office-pc、count=3。' \
    '--plan-only 仅准备本地文件，不构建、不调用 runner/SCP/SSH。' \
    '输出目录必须全新；result.txt、*.full.rc 和下载的 summary.json 保留状态/完整退出码。' \
    '不重启生产实例、不清理远端占用进程；本地及远端证据均保留。'
}
HERE=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO=$(cd -- "$HERE/../../../.." && pwd)
GO=/home/yicong.wu/go/bin/go
RUNNER=${HOME}/.claude/skills/serialgateway/scripts/office-run.sh
HOST=office-pc
OUTPUT=
COUNT=3
PLAN=false
while (($#)); do
  case "$1" in
    --repo|--go|--runner|--ssh|--output|--count)
      (($# >= 2)) && [[ -n $2 && $2 != --* ]] || { usage >&2; exit 2; }
      case "$1" in
        --repo) REPO=$2 ;; --go) GO=$2 ;; --runner) RUNNER=$2 ;;
        --ssh) HOST=$2 ;; --output) OUTPUT=$2 ;; --count) COUNT=$2 ;;
      esac
      shift 2 ;;
    --plan-only) PLAN=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done
[[ $COUNT =~ ^[1-9][0-9]{0,2}$ ]] && ((COUNT <= 100)) || { printf 'count 必须为 1..100 的整数\n' >&2; exit 2; }
[[ $HOST =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ ]] || { printf 'SSH alias 格式无效\n' >&2; exit 2; }
[[ -n $OUTPUT && -f $REPO/go.mod && -f $HERE/office-hotload-test.ps1 && -x $GO && -f $RUNNER ]] || {
  printf '需要新 --output、仓库 go.mod、Go 可执行文件和已有 runner\n' >&2; exit 2;
}
REPO=$(cd -- "$REPO" && pwd)
GO=$(realpath -- "$GO")
RUNNER=$(realpath -- "$RUNNER")
# 不用 mkdir -p；即使目录为空，已有目录/文件/符号链接也拒绝覆盖。
mkdir -- "$OUTPUT" || { printf '拒绝已有或无效输出目录\n' >&2; exit 2; }
OUTPUT=$(cd -- "$OUTPUT" && pwd)
mkdir -- "$OUTPUT/bundle" "$OUTPUT/download"
STAGE=prepare
REMOTE_DIR=unknown
OUTCOME=failed
finish() {
  local rc=$?
  trap - EXIT
  printf 'outcome=%s\nstage=%s\nexit_code=%s\nssh_alias=%s\nremote_directory=%s\ncount=%s\n' \
    "$OUTCOME" "$STAGE" "$rc" "$HOST" "$REMOTE_DIR" "$COUNT" >"$OUTPUT/result.txt"
  printf '证据目录: %s\n远端保留位置: %s\n结果: %s (exit %s)\n' "$OUTPUT" "$REMOTE_DIR" "$OUTCOME" "$rc" >&2
  exit "$rc"
}
trap finish EXIT
cp -- "$HERE/office-hotload-test.ps1" "$OUTPUT/bundle/office-hotload-test.ps1"
printf '%s\n' \
  'gateway: {http_port: 0}' \
  'ssh:' '  base_port: 2200' '  auth: {type: password, password: isolated-hotload-test}' \
  'reverse_tunnel: {host: ""}' 'adb_reverse_tunnel: {host: ""}' 'serial_ssh_tunnel: {host: ""}' \
  'reverse_tunnels: []' 'ports: []' \
  'file_recording: {output_dir: ./serial_logs}' \
  'logging: {output: file, file_path: ./evidence/isolated-gateway.log}' \
  >"$OUTPUT/bundle/isolated.template.yaml"
printf 'repo=%s\ngo=%s\nrunner=%s\nssh_alias=%s\ncount=%s\n' "$REPO" "$GO" "$RUNNER" "$HOST" "$COUNT" >"$OUTPUT/plan.txt"
if $PLAN; then OUTCOME=planned; STAGE=plan-only; exit 0; fi
command -v scp >/dev/null
command -v python3 >/dev/null
STAGE=build-gateway
(cd -- "$REPO" && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 "$GO" build -o "$OUTPUT/bundle/serial-gateway-hotload-test.exe" ./cmd/serial-gateway/) \
  >"$OUTPUT/build-gateway.stdout.log" 2>"$OUTPUT/build-gateway.stderr.log"
STAGE=build-http-tests
(cd -- "$REPO" && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 "$GO" test -c -o "$OUTPUT/bundle/serialgateway-hotload-http.test.exe" ./internal/http/) \
  >"$OUTPUT/build-http.stdout.log" 2>"$OUTPUT/build-http.stderr.log"
(cd -- "$OUTPUT/bundle" && sha256sum -- office-hotload-test.ps1 isolated.template.yaml \
  serial-gateway-hotload-test.exe serialgateway-hotload-http.test.exe) >"$OUTPUT/bundle/SHA256SUMS"
STAGE=remote-setup
# 远端命令全部复用已有 runner；SCP 只传输本次产物。
SETUP='d=$(mktemp -d "$HOME/AppData/Local/Temp/serialgateway-hotload.XXXXXXXX") || exit; printf "HOTLOAD_DIR=%s\n" "$(cygpath -m "$d")"'
setup_rc=0
bash "$RUNNER" --ssh "$HOST" --result "$OUTPUT/setup.full.rc" -c "$SETUP" \
  >"$OUTPUT/setup.stdout.log" 2>"$OUTPUT/setup.stderr.log" || setup_rc=$?
printf '%s\n' "$setup_rc" >"$OUTPUT/setup.transport.rc"
while IFS= read -r line; do
  line=${line%$'\r'}
  if [[ $line == HOTLOAD_DIR=* ]]; then
    candidate=${line#HOTLOAD_DIR=}
    if [[ $candidate =~ ^[A-Za-z]:/.+/AppData/Local/Temp/serialgateway-hotload\.[A-Za-z0-9]+$ && $candidate != *$'\r'* ]]; then REMOTE_DIR=$candidate; fi
  fi
done <"$OUTPUT/setup.stdout.log"
# 传输失败不能证明远端创建/执行未发生；保留位置，不盲重试。
if ((setup_rc != 0)); then OUTCOME=unknown; exit "$setup_rc"; fi
[[ -f $OUTPUT/setup.full.rc && $(<"$OUTPUT/setup.full.rc") == 0 && $REMOTE_DIR != unknown ]] || {
  OUTCOME=unknown; exit 125;
}
STAGE=upload
upload_rc=0
scp -q -o BatchMode=yes "$OUTPUT/bundle/"* "$HOST:$REMOTE_DIR/" \
  >"$OUTPUT/upload.stdout.log" 2>"$OUTPUT/upload.stderr.log" || upload_rc=$?
printf '%s\n' "$upload_rc" >"$OUTPUT/upload.transport.rc"
if ((upload_rc != 0)); then OUTCOME=unknown; exit "$upload_rc"; fi
STAGE=windows-test
run_rc=0
# 使用位置参数；runner splat 的 '-TestDir' 字符串不会成为 PS5 命名参数。
bash "$RUNNER" --ssh "$HOST" --ps5 --result "$OUTPUT/run.full.rc" \
  "$OUTPUT/bundle/office-hotload-test.ps1" "$REMOTE_DIR" "$COUNT" "$(sha256sum -- "$OUTPUT/bundle/SHA256SUMS" | cut -d ' ' -f1)" \
  >"$OUTPUT/run.stdout.log" 2>"$OUTPUT/run.stderr.log" || run_rc=$?
printf '%s\n' "$run_rc" >"$OUTPUT/run.transport.rc"
STAGE=download
# 下载到全新独立目录；不执行下载文件，不解压归档。
download_rc=0
scp -q -o BatchMode=yes -r "$HOST:$REMOTE_DIR/evidence" "$OUTPUT/download/" \
  >"$OUTPUT/download.stdout.log" 2>"$OUTPUT/download.stderr.log" || download_rc=$?
printf '%s\n' "$download_rc" >"$OUTPUT/download.transport.rc"
STAGE=verify-result
verify_rc=0
python3 -I - "$OUTPUT/download/evidence/summary.json" "$COUNT" >"$OUTPUT/verify.stdout.log" 2>"$OUTPUT/verify.stderr.log" <<'PY' || verify_rc=$?
import json, sys
with open(sys.argv[1], encoding='utf-8-sig') as f:
    result = json.load(f)
required = ('success', 'hashes_verified', 'fixture_coverage_verified', 'smoke_verified',
            'original_processes_preserved', 'original_listeners_preserved', 'test_processes_stopped')
if not all(result.get(key) is True for key in required):
    raise SystemExit('Windows 验收失败或不完整；请核对 summary 和日志')
if result.get('exit_code') != '0' or result.get('fixture_exit_code') != '0' or result.get('count') != int(sys.argv[2]):
    raise SystemExit('完整退出码/执行次数不能确认成功')
print('已核验 Windows 终态结果（不只依赖 PASS 文本）')
PY
printf '%s\n' "$verify_rc" >"$OUTPUT/verify.rc"
# 即使远端测试通过，外层传输/runner 清理非零也不改报成功。
if ((run_rc != 0)); then
  OUTCOME=unknown
  [[ ! -f $OUTPUT/download/evidence/summary.json ]] || OUTCOME=remote-result-retained-transport-failed
  exit "$run_rc"
fi
if ((download_rc != 0)); then OUTCOME=unknown; exit "$download_rc"; fi
[[ -f $OUTPUT/run.full.rc && $(<"$OUTPUT/run.full.rc") == 0 ]] || { OUTCOME=unknown; exit 125; }
((verify_rc == 0)) || exit 1
OUTCOME=passed
STAGE=complete
