# DynLog MVP

DynLog is an experimental Go runtime-inspection prototype. It instruments Go source during the build, records a manifest of source locations and in-scope variables, and lets an operator turn selected probes on or off while the process is running.

**The application source does not need handwritten logging calls.** DynLog supplies transformed source through the Go build overlay; it does not rewrite the original files.

This is an MVP for local evaluation, not a production-ready observability agent. Read [Limitations and safety](#limitations-and-safety) before using it with real data.

## What works in this MVP

- `dynlog build` creates an instrumented binary and a JSON probe manifest.
- `dynlog test` runs Go tests/benchmarks against instrumented source using a build overlay.
- The instrumenter discovers parameters and local names at supported statement boundaries.
- A function-level atomic gate keeps the original function body on the inactive path. A separate generated helper contains the probes and is called only while one or more probes in that function are enabled.
- Probe activation/deactivation can be sent to a localhost HTTP control endpoint without restarting the process.
- Captured events are written by DynLog's own batching writer as one JSON object per line (`{"type":"dynlog_event",...}`), independent of the application's logger. `DYNLOG_OUTPUT` selects `stderr` (default), `stdout` or a file path.
- **Choose where events go: shared with the application's output, or separate.**

  | Value | Mode | Where |
  |---|---|---|
  | `stderr` (default) or `shared` | shared | interleaved with the application's stderr |
  | `stdout` | shared | interleaved with the application's stdout |
  | `separate` | separate | `./dynlog-events.jsonl` in the process's working directory |
  | any path, e.g. `/var/log/app/dynlog.jsonl` | separate | that file (appended, mode 0600) |

  Set it at build time with `dynlog build -output=<value>` (compiled in as the binary's default), override it at start-up with `DYNLOG_OUTPUT=<value>`, or switch it while running with `POST /v1/output {"output":"<value>"}` (`scripts/dl output <value>`). `GET /v1/output` and `/health` report the current destination.

  **Prefer separate in any shared or loaded environment.** DynLog never blocks on its own output (a full queue drops events), but a shared stream has one reader: if that reader falls behind, the pipe fills and the *application's* log writes block. In testing, one active probe with stderr piped into a slow reader cut a service from ~15,000 to ~57 requests/s. In shared mode DynLog backs off: when a write takes longer than 50 ms it stops writing for a second (counted as `dropped_backoff`), so its events stop competing with the application's own lines. That cannot help if the reader is slow for every line, application lines included. A separate file has no such coupling: a slow reader, or none at all, never affects the application.
- Each active probe is rate-limited (default 100 events/s, `DYNLOG_RATE` or per-probe `"rate"`), with a global budget across all probes (default 2000 events/s, `DYNLOG_GLOBAL_RATE`). A probe over its budget, or a full writer queue, is skipped before any value is evaluated or encoded.
- The encoder writes JSON in one pass with limits for depth, node count, collection size, string length, value size and event size. Only exported struct fields are captured; `time.Time`, `time.Duration`, `error` and `context.Context` values are rendered as readable strings.

## Requirements

- Go 1.23 or newer.
- A Go module for the application being instrumented.
- Linux/macOS/Windows support depends on the Go toolchain and target package; the prototype has been exercised on Linux amd64 with Go 1.23.2.

## Quick start in this repository

From the repository root:

```bash
go test ./...

go run ./cmd/dynlog build \
  -o ./bin/payment \
  -include '^ProcessPayment$' \
  ./examples/payment
```

The build creates:

```text
bin/payment                 # instrumented executable
bin/payment.dynlog.json     # source/probe manifest
```

The `-include` flag accepts a regular expression matching function names. Omitting it instruments all eligible functions in the root package and first-party dependencies in the same main module. Start by instrumenting only the functions you need; broad instrumentation can have measurable performance and binary-size costs.

### Use DynLog in your own service

DynLog is two things: a CLI that builds an instrumented binary, and a small runtime library that the generated code imports. With Go 1.24 or newer, one command adds both to your module:

```bash
# Run from your application module.
go get -tool github.com/Sar-thak-3/Dynlog/cmd/dynlog@latest

go tool dynlog build \
  -o ./bin/my-service \
  -output=separate \
  -include '^MyHandler$' \
  ./cmd/my-service
```

`go get -tool` downloads DynLog's source into the Go module cache (not into your repository), adds a `tool` line and a `require` line to your `go.mod`, and lets the generated code's runtime import resolve. The `dynlog` CLI is compiled from source on first use and cached. Your source files are never modified.

To try an unpublished local checkout instead, point your module at it:

```bash
go mod edit -require=github.com/Sar-thak-3/Dynlog@v0.0.0
go mod edit -replace=github.com/Sar-thak-3/Dynlog=/absolute/path/to/dynlog
go run github.com/Sar-thak-3/Dynlog/cmd/dynlog build -o ./bin/my-service ./cmd/my-service
```

`scripts/dl` (bash, needs `jq` and `curl`) wraps the CLI and the control API: `dl where`, `dl on <file>:<line> <vars>`, `dl off`, `dl active`, `dl tail` and `dl output`. Run `scripts/dl` with no arguments for help.

Inspect the discovered probe points:

```bash
jq '.probes[] | {id, function, file, line, variables}' \
  ./bin/payment.dynlog.json
```

## Activate a probe while the process is running

Terminal A — start the sample process with its localhost control endpoint. The demo delay leaves time to activate a probe before `ProcessPayment` executes:

```bash
DYNLOG_ADDR=127.0.0.1:6069 \
DYNLOG_DEMO_DELAY=10s \
./bin/payment
```

Terminal B — select a probe that has `balance` and `user` in scope:

```bash
PROBE_ID=$(jq -r '
  .probes[]
  | select(
      .function == "ProcessPayment"
      and ([.variables[].name] | index("balance"))
      and ([.variables[].name] | index("user"))
    )
  | .id
' ./bin/payment.dynlog.json | head -n 1)

echo "Enabling probe: $PROBE_ID"
curl -i -X POST http://127.0.0.1:6069/v1/probes \
  -H 'Content-Type: application/json' \
  -d "{\"id\":${PROBE_ID},\"enabled\":true,\"fields\":[\"balance\"]}"
```

Terminal A should print a line similar to this. Because the request selected only `balance`, neither `req` nor `user` is evaluated or serialized:

```text
{"type":"dynlog_event","time":"...","probe_id":11284641088239557528,"fields":{"balance":4700}}
```

To capture every variable available at that point, omit `fields` from the activation request. To capture a chosen subset, pass the names in `fields`. The names must match variables in the probe manifest.

Disable the probe with:

```bash
curl -i -X POST http://127.0.0.1:6069/v1/probes \
  -H 'Content-Type: application/json' \
  -d "{\"id\":${PROBE_ID},\"enabled\":false}"
```

Check the control endpoint:

```bash
curl -s http://127.0.0.1:6069/health
curl -s http://127.0.0.1:6069/v1/probes
```

You can also activate probes before the program starts by setting a comma-separated list of IDs:

```bash
DYNLOG_PROBES=11284641088239557528,9982852306126427958 ./bin/payment
```

### Control endpoint security

The MVP control HTTP server **refuses non-loopback addresses**. It does not implement TLS or mTLS, so do not expose it on a pod/network interface or use it as a remote control plane. `DYNLOG_TOKEN` can additionally require a bearer token even on loopback:

```bash
DYNLOG_ADDR=127.0.0.1:6069 DYNLOG_TOKEN='use-a-local-dev-secret' ./bin/payment
curl -H 'Authorization: Bearer use-a-local-dev-secret' \
  http://127.0.0.1:6069/v1/probes
```

The MVP has no UI, central control plane, agent identity, TTL, per-probe rate limits or RBAC yet. Add those before any shared or production deployment.

## Run the test suite

```bash
go test ./...
go test -race ./...
go vet ./...
```

Run the end-to-end dynamic activation smoke test (requires `go`, `curl` and `jq`):

```bash
bash ./scripts/smoke.sh
```

Run the three benchmark variants and optionally compare them with `benchstat`:

```bash
bash ./scripts/benchmark.sh
```

Build and run the generic/method/variadic edge-case sample:

```bash
go run ./cmd/dynlog build -o ./bin/edgecases ./examples/edgecases
./bin/edgecases
```

## Benchmark the overhead

Always compare the same Go version, machine, CPU allocation, workload, build tags and benchmark duration. Use three variants:

1. **Baseline:** ordinary Go build, with no DynLog instrumentation.
2. **Selective, disabled:** DynLog-instrumented build, but all probes disabled; instrument only the function under test.
3. **Broad, disabled:** DynLog-instrumented build with all eligible functions in the package instrumented; all probes disabled.

Run a baseline benchmark:

```bash
go test -run '^$' \
  -bench '^BenchmarkProcessPayment$' \
  -benchtime=200ms -benchmem -count=10 \
  ./examples/payment > baseline.txt
```

Run with just `ProcessPayment` instrumented:

```bash
go run ./cmd/dynlog test -include '^ProcessPayment$' -- \
  -run '^$' \
  -bench '^BenchmarkProcessPayment$' \
  -benchtime=200ms -benchmem -count=10 \
  ./examples/payment > selective-disabled.txt 2>&1
```

Run with every eligible function instrumented:

```bash
go run ./cmd/dynlog test -- \
  -run '^$' \
  -bench '^BenchmarkProcessPayment$' \
  -benchtime=200ms -benchmem -count=10 \
  ./examples/payment > broad-disabled.txt 2>&1
```

If you have `benchstat` installed, compare the files:

```bash
benchstat baseline.txt selective-disabled.txt
benchstat baseline.txt broad-disabled.txt
```

Install it with:

```bash
go install golang.org/x/perf/cmd/benchstat@latest
```

For CPU and heap profiles, add `-cpuprofile cpu.out` or `-memprofile mem.out` to a benchmark command, then inspect with `go tool pprof`. For workload-level tests, run the instrumented service under representative concurrent traffic and compare throughput plus p50/p95/p99 latency. Microbenchmarks alone are not enough to validate production impact.

### Initial benchmark observation

On the development container (Linux amd64, Go 1.23.2, AMD EPYC 9V74), a small sample benchmark showed:

- Baseline median: about **75 ns/op**, **8 B/op**, **1 alloc/op**.
- Only `ProcessPayment` instrumented, probes disabled: about **70 ns/op**, **8 B/op**, **1 alloc/op**.
- All eligible functions instrumented, probes disabled: about **101 ns/op**, **32 B/op**, **2 allocs/op**.

These are illustrative measurements from a tiny synthetic workload (10 runs using a 200 ms benchmark window), not a performance guarantee. The selective result is within the noise range of this microbenchmark; the broad result shows that instrumentation density and compiler optimization effects matter. Run the benchmark on your service and target hardware before defining an overhead budget.

## Current instrumentation behavior

- A probe is placed immediately **before** a supported statement boundary. The manifest uses `boundary: "before_statement"`.
- The variable list represents names considered in scope at that point. It includes parameters, named results, local `var`/`const` declarations, short declarations, and supported block/case variables.
- At runtime, capture code is generated for the listed names; the operator selects a probe and a subset of its variables. Unselected variables are not encoded. A probe's variables are passed to the runtime only when the probe is active and within its rate limit.
- Cost model: a function with no active probe pays one atomic load per call. Inside a function with an active probe, the traced copy loads its probe table once on entry; each inactive or rate-limited probe is then an inlined check with no function call (well under a nanosecond, which matters inside loops).
- `main.main` gets a deferred `Flush()`, so short-lived programs write their last events before exiting. `os.Exit` and `log.Fatal` skip deferred calls.
- `dynlog build` accepts `-ldflags` and `-trimpath`, so it can match a production build (e.g. `-trimpath -ldflags="-s -w"`).
- Function-level gates are initialized at process startup and updated when a probe is activated/deactivated. A change affects subsequent function invocations; an invocation already in progress keeps the path it selected on entry.
- Probe IDs are derived from source path, function name and source position. Rebuilds that move code can change IDs. Always use the manifest that matches the running binary.

## Limitations and safety

This is an experimental MVP. Important known limitations:

- It instruments statement boundaries, not arbitrary points inside expressions, individual operands, or machine instructions.
- Function literals/closures are not instrumented yet.
- `init` functions and functions with certain compiler directives are skipped. cgo files are skipped.
- Type strings in the manifest are best-effort because the MVP type-checks each source file independently. Variable capture still compiles when a type string cannot be resolved, but the manifest may omit that type.
- The current CLI accepts one root Go package. It discovers first-party package dependencies in that package's main module; complex multi-module workspaces, generated-code pipelines and unusual build systems need additional testing.
- Generated traced helpers can affect inlining, stack traces, `runtime.Caller`, profiling labels and code size. The active path includes helper frames.
- Broad instrumentation can prevent optimizations and increase allocations even when probes are disabled. Use `-include` to start with a small set of functions.
- **Capturing a map that another goroutine is writing at the same moment crashes the process** (`fatal error: concurrent map iteration and map write`; Go cannot recover from it). More generally, capturing pointers, maps or slices races with concurrent mutation; DynLog cannot make arbitrary object graphs race-free. Do not select variables that hold, or point to, shared mutable maps unless their access is synchronized.
- Snapshot values are bounded (depth, node count, collection size, string length, per-value size and event size). Some types are represented with placeholders. Map key types other than simple scalar keys are represented generically.
- The MVP has no configurable secret redaction. Unexported struct fields are skipped, but exported ones are captured as they are, so a `Password` or `PasswordHash` field ends up in the event, and enabling a probe without a field list captures every variable in scope. **Do not capture credentials, access tokens, payment data or personal data.** Always pass an explicit field list, and add policy-based redaction before using real customer traffic.
- The bounded event queue drops events when full; check `/health` for the dropped-event counter.
- The localhost control endpoint has no TLS/mTLS, RBAC, audit trail, TTL or central authorization. Do not expose it beyond loopback and do not deploy it in production.
- A probe must already exist in the instrumented binary. You cannot add a brand-new source location to a running binary without rebuilding it.

## Development notes

The repository is intentionally dependency-light. The compiler front-end uses Go's standard `go/parser`, `go/ast`, `go/types`, `go/importer` and build overlay support. The runtime package has no third-party dependencies.
