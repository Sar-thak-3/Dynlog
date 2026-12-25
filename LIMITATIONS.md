# DynLog: limitations, safety and open issues

DynLog is experimental. This page lists what it cannot do yet, what can go wrong, and how to stay safe. For how it works, see the [README](README.md#architecture).

Each item says what happens and what to do about it. Items marked **open** are planned fixes, not permanent design limits.

## Contents

- [Before you use it: the short list](#before-you-use-it-the-short-list)
- [Process safety](#process-safety)
- [Data safety](#data-safety)
- [Control API security](#control-api-security)
- [What can and cannot be probed](#what-can-and-cannot-be-probed)
- [Behaviour you might not expect](#behaviour-you-might-not-expect)
- [Performance and resources](#performance-and-resources)
- [Output and operations](#output-and-operations)
- [Build and tooling](#build-and-tooling)

## Before you use it: the short list

1. **Use `name!` only for values no other goroutine writes.** It turns off DynLog's map protection, and a wrong `!` can crash the whole process.
2. **Always name the variables you want** (`dl on file:line user,email`). Without a list, every variable in scope is captured, secrets included.
3. **Keep the control API on localhost, or secure it**: named users or mutual TLS on any shared machine, and `DYNLOG_DEFAULT_TTL` so probes don't stay on forever.
4. **Use `-output=separate`** wherever something else reads your service's stdout/stderr.
5. **Use the manifest built with the binary you are running.** Probe IDs change when code moves.

## Process safety

### Maps: protected by default, with two ways to opt out of the protection

If one goroutine reads a Go map while another writes it, the runtime stops the whole process (`fatal error: concurrent map iteration and map write`). `recover()` cannot catch it. DynLog therefore shows a map's contents only when it knows the read is safe, and otherwise only its size (`{"$map": N}`). See [how maps are read](README.md#2-run-time-the-hot-path).

The process can still crash in two cases:

- **You wrote `name!` for a map that is shared.** `!` turns the protection off for that variable and everything inside it. Use it only for values the request owns, or on lines that hold the lock guarding them.
- **A struct's mutex doesn't actually guard its map.** DynLog assumes that a mutex in a struct guards that struct's maps, which is the Go convention. If code writes the map without taking that mutex, a background refresher for example, the read can collide with the write. That code already has a data race of its own, and `go test -race` reports it.

### When a map shows only its size

The process doesn't crash in these cases, but you won't see the contents. The fix for each is in the last column.

| Situation | Example | Why | Fix |
|---|---|---|---|
| The map is a parameter | `func Handle(params map[string]string)` | the caller may share it with other goroutines | `dl on file:line params!` if you know it's per-request |
| A local map handed to something else | `m := make(map[string]int); fill(m)` | `fill` could pass it to a goroutine | probe a line inside `fill`, or `m!` |
| A local map assigned, stored or captured | `other := m`, `s.M = m`, `go func(){ m[k] = v }()`, `&m` | it may now be reachable from elsewhere | `m!` if it isn't |
| A local map made by a function | `m := buildIndex()` | DynLog can't see what `buildIndex` kept a reference to | `m!` |
| A map inside an owned map | `tags := map[string]any{"s": s.Sessions}` | only the top-level map is owned | `tags!` |
| A map field of a struct with no mutex | `cfg *Config{Routes map[...]}` | nothing says who writes it | `cfg!` |
| The struct's lock is held at that moment | a probe between `s.mu.Lock()` and `s.mu.Unlock()` (**always busy**, because this goroutine holds it), or another request holds it | DynLog never waits for a lock | inside the locked section, `s!` is safe: no one else can write while this goroutine holds the lock. Elsewhere, the next event usually gets the lock |
| The guarding mutex is in another struct, or package-level | `var cacheMu sync.Mutex` beside a `Cache` map, or the lock in a parent struct | DynLog only pairs a mutex with maps in the same struct | `name!` on a line that holds that lock |
| The struct was captured by value, not through a pointer | `func f(s Service)` | its mutex is a copy, so locking it protects nothing | capture a pointer to it, or `s!` |
| A pointer inside a locked struct | `s.Child *Inner` with an `Index` map | `Inner` may be guarded by a different lock, or none | give `Inner` its own mutex, or `s!` |
| A `sync.Map` on Go 1.23 | `var cache sync.Map` | reading it there makes the app's next write copy the whole map | build with Go 1.24+ |
| An unexported map field | `s.cache` | unexported fields are never captured | not available |
| Limits | a map over 32 entries, or nested deeper than 5 levels | events are bounded | not configurable yet |

### Other values can be read while they change

A struct field, string or slice read during a concurrent write is a data race. It does not crash the process the way a map does, but the captured value may be stale or half-updated, and `go test -race` reports the race. In a struct with a mutex, DynLog reads with the lock held, or, when the lock is busy, reads only single-word values (numbers, booleans) and shows strings and slices as their length. In structs without a mutex, values are read as they are. DynLog cannot make arbitrary object graphs race-free.

### Your `Error()` and other methods run during capture

Encoding an `error` calls its `Error()` method, which is your code. DynLog guards against two failures:

- **Panics:** a panic inside `Error()` is recovered and encoded as a placeholder.
- **Recursion:** while DynLog is inside your method, all probes stand down, so an instrumented `Error()` with an active probe cannot recurse until the stack overflows.

- **Deadlock under a held lock:** while DynLog holds one of your locks, it doesn't call `Error()` at all; it shows the type name instead.

A slow or blocking `Error()` still runs on the request goroutine and slows that request down. One deadlock remains possible: a probe inside a locked section (`s.mu.Lock(); …probe…`) that captures an `error` *variable* whose `Error()` takes the same `s.mu`. Leave `err` out of the variable list on such lines.

### `os.Exit` and `log.Fatal` lose the last events

`main.main` gets a deferred `Flush()`, but `os.Exit` and `log.Fatal` skip deferred calls. Events queued just before them may never be written. `Flush()` itself waits at most 2 seconds.

## Data safety

### Secrets are captured unless you exclude them (open)

DynLog has no redaction yet:

- **Unexported struct fields are skipped.** Exported fields are captured as they are, so a `Password` or `PasswordHash` field ends up in the event.
- **A probe switched on with no variable list captures every variable in scope.** Function parameters like `password string` are included.
- **`DYNLOG_PROBES`** switches probes on with all variables.

**What to do:**

- Always pass an explicit variable list.
- Don't probe authentication, payment or personal-data code paths with real user traffic.
- Treat the event file as sensitive. Separate files are created with mode 0600, but shared mode writes into your normal logs.

**Planned:** redaction by field name and type (`password`, `token`, `secret`, `authorization`, ...), on by default.

### Values are truncated

Values are bounded so one event can't grow without limit:

- **Depth:** 5 levels.
- **Collections:** 32 elements.
- **Strings:** 512 characters.
- **Nodes per event:** 2,048.
- **Size:** 16 KB per value, 64 KB per event.

A variable that would push the event past its size limit is left out of the event. Map keys that are not simple scalars are shown generically.

These types become placeholders:

- channels and functions;
- `sync`, `sync/atomic`, `reflect` and `unsafe` types.

## Control API security

The control API now has TLS and mutual TLS, named users with roles, an approval step, an audit log, optional TTLs and a restricted output path. See [Securing the control API](README.md#5-securing-the-control-api). What remains:

- **Open by default on loopback.** With no authentication configured, anyone on the machine is an admin. That's convenient on a laptop and wrong on a shared host: configure named users or mutual TLS there.
- **Tokens are plain secrets in a file.** `DYNLOG_USERS_FILE` holds tokens as they are, not hashed. Keep it readable only by the service's user, or use mutual TLS, which keeps no secrets on the server.
- **No certificate revocation.** A client certificate stays valid until it expires, because DynLog doesn't check revocation lists. Issue short-lived client certificates.
- **The centralised probe list is only as protected as where it lives.** Anyone who can edit the ConfigMap, AppConfig profile or S3 object can switch on capture in every copy. Limit that with Kubernetes permissions or IAM. The list has no approval step of its own: use your normal change review (for example, edits via pull request) if you need one. Changes reach copies with a delay: the kubelet takes up to about a minute for a ConfigMap, then each copy's poll interval adds more.
- **The list wins over the API for the probes it lists.** A listed probe switched off through the API comes back at the next read; remove it from the list instead.
- **The audit log is local.** Each copy writes its own audit records to stderr or a file. Ship them to central storage with your normal logs if you need them kept.
- **TTL is optional.** Without `--ttl` or `DYNLOG_DEFAULT_TTL`, a forgotten probe keeps writing until it's switched off or the process restarts. Set `DYNLOG_DEFAULT_TTL` on shared environments.
- **No per-user quotas.** An operator can switch on many probes at once; the global rate limit (2,000 events/s by default) caps the total output, but there is no per-user quota.
- **No conditional probes.** There is no "only when `user.ID == 42`" yet; it is planned for v2 ([dynamic conditional probing](README.md#1-dynamic-conditional-probing)). Until then, use a variable list and the rate limit to keep the volume down.

## What can and cannot be probed

- **Probes are only at statement boundaries.** You can't probe inside an expression, between operands, or after a statement inside the same line.
- **A probe sees the state *before* its statement.** To see the result of `user, err := findUser(email)`, use the probe on the following line.
- **Not instrumented:**
  - closures and function literals, including inline handlers like `r.GET("/x", func(c *gin.Context) {…})` and `go func() {…}()` bodies (planned for [v2](README.md#2-probes-inside-closures-and-inline-handlers));
  - `init` functions;
  - functions with the compiler directives `//go:linkname`, `//go:nosplit`, `//go:systemstack` or `//go:wasmexport`;
  - cgo files.
- **Only first-party code.** Packages in your main module are instrumented. The standard library and third-party modules (Gin, GORM, ...) are not; probe your own line that calls them instead. Opt-in instrumentation of named modules is planned for [v2](README.md#3-probes-inside-third-party-modules-and-the-standard-library-opt-in).
- **One root package per build.** Multi-module workspaces, generated-code pipelines and unusual build systems are lightly tested.
- **New lines need a rebuild.** A probe must exist in the binary. You can't add a location to a running process.

## Behaviour you might not expect

- **Switching a probe on doesn't affect calls already running.** A function chooses between the original and the traced copy when it is called. A long-running function, such as a worker loop or a `main` that never returns, keeps the path it started with. Its probes start firing only on its next call (open).
- **Stack traces and `runtime.Caller` show shifted line numbers** (open). The compiler sees the rewritten file, which has extra lines, and DynLog does not yet emit `//line` directives. Panic traces from instrumented functions may point a few lines off. While probes are active, they also show `_dynlogTraced_...` frames.
- **Probe IDs come from file, function, line and column.** Editing code above a probe changes its ID. `dl` maps `file:line` with the manifest, so always use the manifest from the build you are running.
- **Type names in the manifest are best effort.** Each file is type-checked on its own, so types from other files or packages may be missing (shown as `invalid type`). Capture still works; only the manifest label is affected.

## Performance and resources

- **Binary size grows.** With every function instrumented, a stripped binary was 34.5% larger in testing (28.4 → 38.2 MB); instrumenting one area with `-include` added 0.6%. Use `-include` to instrument only what you need.
- **Instrumentation can change compiler optimizations.** The original body runs when probes are off, but the added gate check and the generated traced copy can change inlining decisions. In a microbenchmark with every function instrumented, an operation went from ~75 to ~101 ns. With only the function under test instrumented, it was within noise. Measure your own service under load.
- **Rate limits refill on whole-second boundaries** (open). A probe allowed 100 events/s can emit up to 100 at the end of one second and 100 more at the start of the next.
- **Queue memory.** The event queue holds up to 1,024 events of up to 64 KB each, so in the worst case about 64 MB is buffered. Typical events are a few hundred bytes.
- **Dropped events are counted, not reported.** A full queue, a rate limit or shared-mode backoff drops events silently. Check `dropped_events`, `dropped_backoff` and `rate_limited` in `GET /health`.

## Output and operations

- **A shared stream couples you to its reader.** In shared mode (stderr/stdout), a slow reader fills the pipe and blocks *your application's own* log writes. In testing, the service fell from ~15,000 to ~57 requests/s. DynLog's backoff (pausing for 1 s after a flush slower than 50 ms) only limits its own share. Use a separate file.
- **The event file is never rotated** (open). It grows until you truncate or rotate it. External `logrotate` must use `copytruncate`, because DynLog keeps the file open.
- **No central collection.** Events go to a local stream or file. Shipping them anywhere is up to your existing log pipeline.

## Build and tooling

- **Go 1.23+ is required.** `go get -tool` needs Go 1.24+.
- **Tested mainly on macOS and Linux (amd64/arm64).** Windows depends on the Go toolchain and has not been tested.
- **No `go.mod` changes with `dl build`.** It uses a temporary `go.work` instead. `dynlog build` itself needs DynLog in your module, via `go get -tool` or a `replace`.
- **`dl` needs bash, `jq` and `curl`.** It looks for the manifest as the newest `./bin/*.dynlog.json` in the directory you run it from. Set `DYNLOG_MANIFEST` if that is not the right one.
