#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

for dependency in go curl jq; do
  if ! command -v "$dependency" >/dev/null 2>&1; then
    echo "missing required command: $dependency" >&2
    exit 1
  fi
done

ADDR="${DYNLOG_TEST_ADDR:-127.0.0.1:6069}"
BASE_URL="http://${ADDR}"
BIN="$ROOT/bin/dynlog-payment-smoke"
LOG_FILE="$(mktemp)"
APP_PID=""
cleanup() {
  if [[ -n "$APP_PID" ]]; then
    kill "$APP_PID" 2>/dev/null || true
    wait "$APP_PID" 2>/dev/null || true
  fi
  rm -f "$LOG_FILE"
}
trap cleanup EXIT

mkdir -p "$ROOT/bin"
go run ./cmd/dynlog build -o "$BIN" -include '^ProcessPayment$' ./examples/payment

DYNLOG_ADDR="$ADDR" DYNLOG_DEMO_DELAY=6s "$BIN" >"$LOG_FILE" 2>&1 &
APP_PID=$!

ready=0
for _ in $(seq 1 60); do
  if curl -fsS "$BASE_URL/health" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.1
done
if [[ "$ready" != "1" ]]; then
  echo "DynLog control endpoint did not start at $BASE_URL" >&2
  cat "$LOG_FILE" >&2
  exit 1
fi

PROBE_ID="$(jq -r '
  .probes[]
  | select(
      .function == "ProcessPayment"
      and ([.variables[].name] | index("balance"))
      and ([.variables[].name] | index("user"))
    )
  | .id
' "$BIN.dynlog.json" | head -n 1)"
if [[ -z "$PROBE_ID" || "$PROBE_ID" == "null" ]]; then
  echo "could not find expected ProcessPayment probe in manifest" >&2
  exit 1
fi

curl -fsS -o /dev/null -X POST "$BASE_URL/v1/probes" \
  -H 'Content-Type: application/json' \
  -d "{\"id\":${PROBE_ID},\"enabled\":true,\"fields\":[\"balance\"]}"

wait "$APP_PID"
APP_PID=""

if ! grep -q '"fields":{"balance":4700}' "$LOG_FILE"; then
  echo "expected selected balance event was not emitted" >&2
  cat "$LOG_FILE" >&2
  exit 1
fi
if grep -q '"req"\|"user"' "$LOG_FILE"; then
  echo "unselected variables were captured unexpectedly" >&2
  cat "$LOG_FILE" >&2
  exit 1
fi

echo "PASS: probe enabled without restarting; only selected variable was captured."
