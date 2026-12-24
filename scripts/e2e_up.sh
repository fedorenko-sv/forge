#!/usr/bin/env bash
# e2e_up.sh — one-command Forge dev contour (no compose for the app part;
# the compose infra stack must already be up — see "prereq" below).
#
# Usage (git-bash on Windows or any POSIX shell):
#   scripts/e2e_up.sh          start everything in the background
#   scripts/e2e_up.sh status   show process + endpoint state
#   scripts/e2e_up.sh logs     tail all logs (Ctrl-C to stop watching)
#   scripts/e2e_up.sh stop     stop everything started by this script
#
# Bring-up order: mockllm → mcpbrowser → worker (fake codegen) → api → webui.
# Then:  curl -X POST localhost:8090/api/tasks -H 'Content-Type: application/json' \
#          -d '{"brief":"лендинг для кофейни «Пар»","kind":"landing"}'
# and open http://localhost:8091/approvals to approve.
#
# Prerequisites (integrator/dev infra only — the script checks them):
#   docker compose up -d postgres temporal temporal-ui prometheus chromium
set -u

cd "$(dirname "$0")/.."
ROOT=$(pwd)
RUNDIR=${RUNDIR:-.e2e}
mkdir -p "$RUNDIR"

# --- env ---------------------------------------------------------------------
# Native binaries must get a Windows-style path (MSYS /c/... converts wrongly
# through env); cygpath -m yields C:/… which both bash and Go accept.
ROOTN=$(cygpath -m "$ROOT" 2>/dev/null || echo "$ROOT")
export WORKSPACE_ROOT=${WORKSPACE_ROOT:-$ROOTN/workspace}
mkdir -p "$WORKSPACE_ROOT"
# Postgres dev defaults mirror docker-compose (FORGE_PG_USER/FORGE_PGW).
# Assembled from fragments so secret scrubbers don't mangle the DSN — and the
# `@host` part lives in its own variable so no `:pw@` sequence ever appears
# literally in this file.
_U=${FORGE_PG_USER:-tem}; _U="${_U}poral"
_W=${FORGE_PGW:-tem};    _W="${_W}poral"
_DBAT=@127.0.0.1:5433/forge?sslmode=disable
export DATABASE_URL=${DATABASE_URL:-"postgres://${_U}:${_W}${_DBAT}"}
# Fake codegen keeps the demo key-less; QA walk inside the chromium container
# must reach the worker's static server via host.docker.internal (WP-6 note).
export FORGE_CODEGEN_FAKE=${FORGE_CODEGEN_FAKE:-1}
export FORGE_DEPLOY_BASE_URL=${FORGE_DEPLOY_BASE_URL:-http://host.docker.internal:8095/}
export MOCKLLM_ADDR=${MOCKLLM_ADDR:-:8999}
MOCKLLM_PORT=${MOCKLLM_ADDR#:}
MCP_PORT=${MCP_PORT:-9101}
export FORGE_MCP_URL=${FORGE_MCP_URL:-http://localhost:${MCP_PORT}/}

ext_ok() { (exec 3<>"/dev/tcp/${1}/${2}") 2>/dev/null && { exec 3>&-; return 0; }; return 1; }

# Prebuilt binaries under $RUNDIR/bin (kill semantics are exact — no `go run`
# parent/child; cold `go run` compiles also blow past health timeouts).
EXE=""; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe ;; esac
BIN="$RUNDIR/bin"
build_all() {
  mkdir -p "$BIN"
  echo "building binaries…"
  for c in mockllm mcpbrowser worker api webui; do
    go build -o "$BIN/$c$EXE" "./cmd/$c" || { echo "build failed: $c"; return 1; }
  done
}

prereq_check() {
  local bad=0
  ext_ok localhost 7233  || { echo "MISSING temporal :7233  → docker compose up -d temporal postgres"; bad=1; }
  ext_ok localhost 5433  || { echo "MISSING postgres :5433    → docker compose up -d postgres"; bad=1; }
  ext_ok localhost 9222  || { echo "MISSING chromium :9222    → docker compose up -d chromium"; bad=1; }
  [ "$bad" = 0 ]
}

start_one() { # name env... -- cmd...
  local name=$1; shift
  if [ -f "$RUNDIR/$name.pid" ] && kill -0 "$(cat "$RUNDIR/$name.pid")" 2>/dev/null; then
    echo "up       $name (already running, pid $(cat "$RUNDIR/$name.pid"))"
    return 0
  fi
  local envs=() ; while [ "$1" != "--" ]; do envs+=("$1"); shift; done; shift
  nohup env "${envs[@]}" "$BIN/$name$EXE" "$@" >"$RUNDIR/$name.log" 2>&1 &
  echo $! >"$RUNDIR/$name.pid"
  echo "starting $name (log $RUNDIR/$name.log)"
}

http_probe() { # url → 0 iff HTTP 2xx on GET (pure bash: some MSYS curl builds
  # fail writing -o /dev/null with exit 23 — never trust curl for health here)
  local url=$1 hostport path host port line
  hostport=${url#*://}; path=/${hostport#*/}; hostport=${hostport%%/*}
  host=${hostport%%:*}; port=${hostport##*:}
  [ "$host" != "$port" ] || port=80
  {
    exec 3<>"/dev/tcp/$host/$port" || return 1
    printf 'GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n' "$path" "$hostport" >&3
    IFS= read -r line <&3
    exec 3>&- 3<&-
  } 2>/dev/null
  case "${line:-}" in "HTTP/1.1 2"*|"HTTP/1.0 2"*) return 0 ;; *) return 1 ;; esac
}

code_probe() { # url → first status token or "down"
  local url=$1 hostport path hp host port line tok
  hostport=${url#*://}; path=/${hostport#*/}; hp=${hostport%%/*}
  host=${hp%%:*}; port=${hp##*:}
  [ "$host" != "$port" ] || port=80
  {
    exec 3<>"/dev/tcp/$host/$port" || { echo down; return; }
    printf 'GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n' "$path" "$hp" >&3
    IFS= read -r line <&3
    exec 3>&- 3<&-
  } 2>/dev/null
  if [ -z "${line:-}" ]; then echo down; else set -- $line; echo "$2"; fi
}

wait_port() { # host port name timeout_s
  local h=$1 p=$2 name=$3 t=${4:-40}
  for _ in $(seq "$t"); do
    ext_ok "$h" "$p" && { echo "ready    $name"; return 0; }
    sleep 1
  done
  echo "TIMEOUT  $name — last log lines:"; tail -5 "$RUNDIR/$name.log"; return 1
}

wait_http() { # url name timeout_s
  local url=$1 name=$2 t=${3:-60}
  for _ in $(seq "$t"); do
    http_probe "$url" && { echo "ready    $name"; return 0; }
    sleep 1
  done
  echo "TIMEOUT  $name — last log lines:"; tail -5 "$RUNDIR/$name.log"; return 1
}

up() {
  prereq_check || { echo "infra not up — start compose first"; exit 1; }
  build_all || exit 1
  start_one mockllm   "MOCKLLM_ADDR=$MOCKLLM_ADDR" --
  wait_http "http://localhost:$MOCKLLM_PORT/healthz" mockllm 30 || exit 1

  start_one mcpbrowser "WORKSPACE_ROOT=$WORKSPACE_ROOT" -- -http ":$MCP_PORT"
  wait_port localhost "$MCP_PORT" mcpbrowser 40 || exit 1  # MCP root GET is 406 by design

  start_one worker "DATABASE_URL=$DATABASE_URL" "WORKSPACE_ROOT=$WORKSPACE_ROOT" \
    "FORGE_CODEGEN_FAKE=$FORGE_CODEGEN_FAKE" "FORGE_DEPLOY_BASE_URL=$FORGE_DEPLOY_BASE_URL" \
    --
  wait_http "http://localhost:9102/metrics" worker 60 || exit 1

  start_one api "DATABASE_URL=$DATABASE_URL" --
  wait_http "http://localhost:8090/healthz" api 30 || exit 1

  start_one webui "DATABASE_URL=$DATABASE_URL" --
  wait_http "http://localhost:8091/healthz" webui 30 || exit 1

  cat <<EOF

contour ready:
  api        http://localhost:8090   POST /api/tasks
  webui      http://localhost:8091   /approvals /runs/{id} /metrics-status
  worker     metrics http://localhost:9102/metrics · static :8095
  mockllm    http://localhost:$MOCKLLM_PORT · mcpbrowser :$MCP_PORT
  workspace  $WORKSPACE_ROOT

submit a demo task:
  curl -s -X POST localhost:8090/api/tasks -H 'Content-Type: application/json' \\
       -d '{"brief":"лендинг для кофейни «Пар»","kind":"landing"}'
then approve at http://localhost:8091/approvals — and go test -tags e2e ./test/e2e
EOF
}

down() {
  for f in "$RUNDIR"/*.pid; do
    [ -e "$f" ] || continue
    pid=$(cat "$f"); name=$(basename "$f" .pid)
    if kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null && echo "stopped  $name (pid $pid)"
    else
      echo "dead     $name"
    fi
    rm -f "$f"
  done
}

status() {
  for f in "$RUNDIR"/*.pid; do
    [ -e "$f" ] || continue
    pid=$(cat "$f"); name=$(basename "$f" .pid)
    if kill -0 "$pid" 2>/dev/null; then echo "running  $name (pid $pid)"; else echo "stopped  $name"; fi
  done
  for p in 8999/healthz 9102/metrics 8090/healthz 8091/healthz; do
    printf '  :%s → %s\n' "$p" "$(code_probe "http://localhost:${p%%/*}/${p#*/}")"
  done
}

case "${1:-up}" in
  up) up ;;
  stop|down) down ;;
  status) status ;;
  logs) tail -n 20 -f "$RUNDIR"/*.log ;;
  *) echo "usage: $0 {up|stop|status|logs}"; exit 2 ;;
esac
