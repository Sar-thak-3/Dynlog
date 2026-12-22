#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_DIR="${1:-$ROOT/.bench-results}"
mkdir -p "$OUT_DIR"
cd "$ROOT"

GO_TEST_ARGS=(
  -run '^$'
  -bench '^BenchmarkProcessPayment$'
  -benchtime=200ms
  -benchmem
  -count=10
  ./examples/payment
)

echo '[1/3] Baseline Go build'
go test "${GO_TEST_ARGS[@]}" >"$OUT_DIR/baseline.txt"

echo '[2/3] DynLog: only ProcessPayment instrumented, probes disabled'
go run ./cmd/dynlog test -include '^ProcessPayment$' -- \
  "${GO_TEST_ARGS[@]}" >"$OUT_DIR/selective-disabled.txt" 2>&1

echo '[3/3] DynLog: all eligible functions instrumented, probes disabled'
go run ./cmd/dynlog test -- \
  "${GO_TEST_ARGS[@]}" >"$OUT_DIR/broad-disabled.txt" 2>&1

echo "Benchmark files written to: $OUT_DIR"
if command -v benchstat >/dev/null 2>&1; then
  echo '--- Baseline vs selective ---'
  benchstat "$OUT_DIR/baseline.txt" "$OUT_DIR/selective-disabled.txt"
  echo '--- Baseline vs broad ---'
  benchstat "$OUT_DIR/baseline.txt" "$OUT_DIR/broad-disabled.txt"
else
  echo "Install benchstat for statistical comparison: go install golang.org/x/perf/cmd/benchstat@latest"
fi
