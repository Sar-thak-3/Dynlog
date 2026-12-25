# DynLog

**Turn on logging at any line of a running Go service, and capture the variables in scope there: no log statements in your code, no redeploy.**

You build your service once with `dynlog build` in place of `go build`. While it runs, you pick a line (`dl on services/auth.go:71 user,email`) and DynLog starts writing that line's variables as JSON events. When you are done, you switch it off (`dl off services/auth.go:71`). Your source files are never modified.

> **Status: experimental.** DynLog works end to end, and with every probe in a real service switched on it held the service's normal throughput in testing. It still has sharp edges, including one that can crash the process. Read [LIMITATIONS.md](LIMITATIONS.md) before pointing it at anything that matters.

## Contents

- [How it works, in one minute](#how-it-works-in-one-minute)
- [Architecture](#architecture)
  - [1. Build time](#1-build-time)
  - [2. Run time: the hot path](#2-run-time-the-hot-path)
  - [3. Run time: the control path](#3-run-time-the-control-path)
  - [4. Where events go](#4-where-events-go)
  - [What it costs](#what-it-costs)
  - [Repository layout](#repository-layout)
  - [5. Securing the control API](#5-securing-the-control-api)
- [Use DynLog in your own service](#use-dynlog-in-your-own-service)
- [Running on many servers](#running-on-many-servers)
  - [The centralised probe list](#the-centralised-probe-list-recommended)
- [Try it in this repository](#try-it-in-this-repository)
- [The dl helper](#the-dl-helper)
- [Reference](#reference)
- [Development](#development)
- [Limitations](#limitations)
- [Roadmap](#roadmap)

## How it works, in one minute

1. **At build time**, DynLog rewrites a copy of each function: before each statement it adds a *probe*, a tiny check that can capture the variables in scope at that point. It writes a *manifest* listing every probe (file, line, variables). The copies go to the Go compiler through `go build -overlay`, so your files on disk stay untouched.
2. **At run time**, every probe starts switched off. A function with no active probe runs its original code, after one atomic load to check that.
3. **When you switch a probe on** through a small HTTP API on localhost, that function starts taking its instrumented path. At that one line, the selected variables are encoded as JSON and handed to a background writer. The request goroutine never waits for output.

## Architecture
![alt text](docs/architecture.png)

DynLog has three parts:

| Part | Where it lives | What it does |
|---|---|---|
| **The instrumenter** | `cmd/dynlog`, `compiler/` | builds your service with probes added, and writes the manifest |
| **The runtime** | `runtime/` (a library the generated code imports) | gates, rate limits, encoding, output, control API |
| **The operator tools** | `scripts/dl`, or `curl` | find probes in the manifest, switch them on and off, read events |

### 1. Build time

`dynlog build` stands in for `go build`. It runs once per build of your service.

1. **Find the code to instrument.** `go list -deps` lists the root package and every package it imports. DynLog keeps the packages in your own module (*first-party*) and skips the standard library and third-party modules. `-include '<regex>'` narrows it further to matching function names.
2. **Rewrite each file in memory.** `compiler.InstrumentFile` parses the file (`go/parser`), type-checks it (`go/types`) to name variable types, and changes the syntax tree (`go/ast`):
   - The original function keeps its body. A **gate check** goes in at the top.
   - A **traced copy** of the function is generated, with a probe before each supported statement.
   - A package-level **gate variable** registers the function and its probe IDs with the runtime at start-up.
3. **Hand the copies to the Go compiler.** The rewritten files go to a temporary directory. An `overlay.json` maps each original path to its rewritten copy, and `go build -overlay overlay.json` compiles as if the files had those contents. Your files on disk are never written.
4. **Write the manifest** next to the binary (`bin/<name>.dynlog.json`). For each probe it records the ID, function, file, line, column and the variables in scope. Operators use the manifest to turn "line 71 of auth.go" into a probe ID.

**What the generated code looks like.** Given this function:

```go
func SignIn(email, password string) (*User, error) {
	user, err := findUser(email)
	if err != nil {
		return nil, err
	}
	return user, nil
}
```

the compiler sees this (real output, shortened to the first two probes):

```go
import dynlogrt "github.com/Sar-thak-3/Dynlog/runtime"

func SignIn(email, password string) (*User, error) {
	if _dynlogGate_b252b73825df279c.Enabled() {          // one atomic load
		return _dynlogTraced_b252b73825df279c(email, password)
	}
	user, err := findUser(email)                         // original body, untouched
	if err != nil {
		return nil, err
	}
	return user, nil
}

func _dynlogTraced_b252b73825df279c(email, password string) (*User, error) {
	_dynlogS := _dynlogGate_b252b73825df279c.Load()      // this function's active probes
	if _dynlogS.On(0) {                                  // probe 0: before line 4
		if _dynlogC := _dynlogS.Begin(0); _dynlogC != nil {
			_dynlogC.Add("email", email)
			_dynlogC.Add("password", password)
			_dynlogC.Emit()
		}
	}
	user, err := findUser(email)
	if _dynlogS.On(1) {                                  // probe 1: before line 5
		if _dynlogC := _dynlogS.Begin(1); _dynlogC != nil {
			_dynlogC.Add("email", email)
			_dynlogC.Add("err", err)
			_dynlogC.Add("password", password)
			_dynlogC.Add("user", user)
			_dynlogC.Emit()
		}
	}
	// ... probes 2 and 3, before `return nil, err` and `return user, nil`
	return user, nil
}

var _dynlogGate_b252b73825df279c = dynlogrt.RegisterFunction(
	12849534138622879644,                                // function ID
	[]uint64{15445610834522997142, 15977944886733033697, /* ... */}) // probe IDs, by index
```

Three points about this design:

- **Two copies keep the common case fast.** The original body is what the Go compiler optimizes for normal traffic. The traced copy, with all its probes, runs only while one of that function's probes is on.
- **A probe sits *before* a statement**, so it sees the variables declared above it, not the result of the statement it precedes. To see `user` after `findUser`, switch on the probe on the next line.
- **Every variable in scope is captured unless you select some.** Note `password` above: name the variables you want (`dl on auth.go:5 user,err`), or secrets end up in the output. See [LIMITATIONS.md](LIMITATIONS.md#data-safety).

**Probe IDs** are a 64-bit FNV-1a hash of `file|function|line|column`. They are stable for an unchanged file, but moving code changes them. Always use the manifest built with the binary you are running.

Also at build time:

- `defer Flush()` goes at the top of `main.main`, so a short-lived program writes its last events before it exits.
- `-output=<mode>` compiles in the default event destination. It is set with `-ldflags -X`.
- `-ldflags` and `-trimpath` pass through, so the instrumented build can match your production build.

### 2. Run time: the hot path

Everything in this section runs in your own goroutines, inside your request handling. The rule here is **never block and never allocate when off**.

| Step | Code | What happens | Cost |
|---|---|---|---|
| **Gate** | `gate.Enabled()` | Each instrumented function has a `Gate`: an `atomic.Pointer` to a table of its active probes. `nil` means none are active, so the original body runs. | one atomic load per call |
| **Load** | `gate.Load()` | The traced copy loads the table once on entry. A probe switched on mid-call takes effect on the function's next call. | once per traced call |
| **On(i)** | `s.On(i)` | Is probe *i* active, and does it have rate budget left this second? It reads one table slot and one "full this second" flag, with no function call. The Go compiler inlines it. | well under 1 ns, even in tight loops |
| **Begin(i)** | `s.Begin(i)` | Admission: per-probe rate limit (default 100 events/s), global rate limit across all probes (default 2000/s), and queue space. If any check fails, it returns `nil` and **no variable is evaluated or encoded**. It also refuses while DynLog is calling your code (see the recursion guard below). | a few atomic ops |
| **Add** | `c.Add("x", x)` | If `x` is one of the selected variables, it is encoded straight into a pooled byte buffer as JSON. Unselected variables are skipped. | ~440 ns for a typical struct |
| **Emit** | `c.Emit()` | Puts the finished line on a buffered channel (1,024 events). If the channel is full, the event is dropped and counted. **It never waits.** | one channel send |

**The encoder** writes JSON in a single pass. It caches per-type field information, so struct reflection is done once per type. Its limits:

- **Depth:** 5 levels.
- **Collections:** 32 elements each.
- **Strings:** 512 characters.
- **Nodes per event:** 2,048.
- **Size:** 16 KB per value, 64 KB per event.

What it renders and how:

- **Struct fields:** only exported ones. Unexported fields are skipped.
- **Readable strings:** `time.Time`, `time.Duration`, `error` and `context.Context`.
- **Placeholders:** channels, functions and sync primitives.
- **Maps:** their contents only when DynLog knows the read is safe. Otherwise only their size; see below.

**How maps are read safely.** If one goroutine reads a Go map while another writes it, the Go runtime kills the whole process (`fatal error: concurrent map iteration and map write`), and `recover()` cannot catch it. The application doing nothing wrong is no protection: DynLog doesn't take the application's locks. So a map's contents are read only in these cases:

| Case | Example | Event shows |
|---|---|---|
| **Default**: anything not listed below | a parameter `params map[string]string`, a map in a struct with no mutex | `{"$map": 2}`, the size only, which is always safe to read |
| **Owned** (decided at build time): created in this function and never handed to anything else | `tags := map[string]int{}`, then only `tags[k] = v`, `len(tags)`, `range tags` | full contents. The manifest marks the variable `"owned": true` |
| **Guarded**: the map is a field of a struct that has a `sync.Mutex` or `sync.RWMutex`, reached through a pointer | `s *Service{mu sync.Mutex; Sessions map[...]}` | DynLog calls `TryLock()` (or `TryRLock()`), which never waits. If the lock is free: full contents, then it unlocks. If the lock is busy: `{"$map": 1200, "locked": true}`, and the struct's other strings, slices and pointers are summarized too, because they may be mid-write |
| **`sync.Map`** | `var cache sync.Map` | full contents (Go 1.24+, where reading it has no side effects); `{"$sync_map": true}` on older Go |
| **You vouch for it**: add `!` to the variable name | `dl on auth.go:12 params!` | full contents, including maps nested inside it. If you're wrong, the process can crash |

DynLog never *waits* for an application lock. Waiting would hang a probe that sits inside the locked section, because Go mutexes can't be locked twice by the same goroutine. While DynLog holds an application lock, it also calls no application code: `error` values are shown by type name instead of calling `Error()`, which might take the same lock.

**The recursion guard.** Encoding an `error` calls its `Error()` method, which is your code, and which may itself be instrumented. While DynLog is inside such a call, every probe in the process stands down. Without that guard, an instrumented `Error()` with an active probe would recurse until the stack overflowed. A panic inside `Error()` is caught and encoded as a placeholder.

### 3. Run time: the control path

This path runs only when an operator changes something, so it can afford a mutex and an allocation.

```text
dl on auth.go:71 user,email
   │  looks up auth.go:71 in the manifest → probe ID 1597…
   ▼
POST 127.0.0.1:6069/v1/probes  {"id":1597…, "enabled":true, "fields":["user","email"], "rate":100}
   │  control server (loopback only, optional bearer token)
   ▼
probe registry: active[1597…] = {fields, rate}
   │  probeOwner[1597…] → the function that owns that probe
   ▼
refreshGate(): build a new table of that function's active probes
   │  and atomically swap it into the function's Gate
   ▼
the next call of that function sees a non-nil table → takes the traced copy → probe 1 fires
```

The hot path only ever reads a table and never takes a lock. Switching a probe on or off builds a new table and swaps the pointer, so readers see either the old table or the new one, never a half-updated one.

The runtime package's `init` does the start-up work:

- It reads the rate limits.
- It opens the event output.
- It switches on any probes listed in `DYNLOG_PROBES`.
- It starts the control server, if `DYNLOG_ADDR` is set.

A background clock ticks once a second, so rate-limit checks need no `time.Now()` call.

**Control API** (only when `DYNLOG_ADDR` is set). The role column is explained in [Securing the control API](#5-securing-the-control-api).

| Method and path | Body | Role | Does |
|---|---|---|---|
| `GET /health` | | viewer | counters (events written, dropped, rate-limited), output, rates, `instance`, `build_id`, `build` (module, version, VCS revision), `probe_list` (source, last read, error) |
| `GET /v1/probes` | | viewer | the same, plus active probes (fields, rate, who switched them on, when they expire) and pending requests |
| `POST /v1/probes` | `{"id":N,"enabled":true,"fields":["a","b!"],"rate":50,"ttl":"15m"}` | operator | switch a probe on. Leave out `fields` for every variable, `rate` for the default, and `ttl` for no expiry. A trailing `!` reads that variable's maps in full (see [how maps are read](#2-run-time-the-hot-path)). With approval required, it answers `202` and waits |
| `POST /v1/probes` | `{"id":N,"enabled":false}` | operator | switch a probe off (never needs approval) |
| `GET /v1/approvals` | | viewer | requests waiting for approval |
| `POST /v1/approvals` | `{"id":N,"approve":true}` | admin | approve or reject a request; must be someone other than the requester |
| `GET /v1/output` | | viewer | current event destination |
| `POST /v1/output` | `{"output":"separate"}` | admin | switch the destination while running (files only inside `DYNLOG_OUTPUT_DIR`) |

A probe ID that isn't in the running binary gets `404 probe N is not in this binary`. That usually means the manifest comes from a different build.

**Optional TTL.** A probe switched on with `"ttl":"15m"` (`dl on … --ttl 15m`) switches itself off after 15 minutes, and the audit log records `probe_expired`. `DYNLOG_DEFAULT_TTL` gives every probe without its own TTL a default. Without either, a probe stays on until it is switched off.

### 4. Where events go

A single writer goroutine takes events off the queue. It writes them in batches through a 64 KB buffer, and flushes when the queue is momentarily empty. Each event is one JSON line:

```json
{"type":"dynlog_event","time":"2026-12-23T10:15:42.123456Z","probe_id":15977944886733033697,"instance":"api-7d9f-x2k","fields":{"email":"you@example.com","err":null,"user":{"ID":42,"Email":"you@example.com"}}}
```

`instance` is `DYNLOG_INSTANCE`, or the host name (in Kubernetes, the pod name), so events from many servers can be told apart. `dl tail` and `dl pretty` look up `probe_id` in the manifest and print the line as `auth.go:5 SignIn  @api-7d9f-x2k`.

| Output value | Mode | Destination |
|---|---|---|
| `stderr` (default) or `shared` | shared | mixed into the application's stderr |
| `stdout` | shared | mixed into the application's stdout |
| `separate` | separate | `./dynlog-events.jsonl` in the process's working directory |
| a path, e.g. `/var/log/app/dynlog.jsonl` | separate | that file (append, mode 0600) |

The output is chosen at three points, and each later one overrides the earlier:

1. at build time, with `dynlog build -output=<value>`;
2. at start-up, with `DYNLOG_OUTPUT=<value>`;
3. while running, with `POST /v1/output` or `dl output <value>`.

When the output changes, the writer drains the queue to the old destination first, then switches.

**Prefer `separate` wherever the service's output is read by something else.** DynLog itself never blocks on output, but a shared stream has one reader. If that reader falls behind, the pipe fills, and then *your application's own log writes* block. In testing, with stderr piped to a slow reader, the service fell from ~15,000 to ~57 requests/s. In shared mode DynLog backs off: if a flush takes over 50 ms, it stops writing for a second (counted as `dropped_backoff`). That helps, but it can't fix a reader that is slow for every line. A separate file has no such coupling.

### 5. Securing the control API

The control API can switch on capture of any variable, so who may call it matters. Four settings control that:

| Setup | Settings | Who is the caller | Can listen beyond loopback? |
|---|---|---|---|
| **Local, open** (default) | `DYNLOG_ADDR=127.0.0.1:6069` | everyone on the machine is `local`, role admin | no |
| **One shared token** | `+ DYNLOG_TOKEN=…` | `token`, role admin | only with TLS |
| **Named users** | `+ DYNLOG_USERS_FILE=/etc/dynlog/users` | the user whose token matches | only with TLS |
| **Mutual TLS** | `+ DYNLOG_TLS_CERT`, `DYNLOG_TLS_KEY`, `DYNLOG_TLS_CLIENT_CA` | the client certificate's common name | yes |

- **TLS:** `DYNLOG_TLS_CERT` and `DYNLOG_TLS_KEY` serve HTTPS. Adding `DYNLOG_TLS_CLIENT_CA` makes every client present a certificate signed by that CA.
- **Listening beyond loopback** (e.g. `DYNLOG_ADDR=0.0.0.0:6069`) requires TLS **and** authentication. Otherwise the control API refuses to start and logs why.
- **Users file**, one user per line. A user without a token can only sign in with a client certificate of that name:

  ```text
  # name    role      token (optional)
  otto      operator  9f8c…
  ada       admin     41be…
  bob       admin
  ```

- **Roles:**
  - `viewer` reads.
  - `operator` also switches probes on and off.
  - `admin` also changes the output and approves requests.

  With mutual TLS and no users file, every certificate the CA signed is an admin.
- **Approval** (`DYNLOG_REQUIRE_APPROVAL=true`): switching a probe on becomes a request (`202`). It takes effect only when an admin other than the requester approves it (`dl approve file:line`).
  - Unapproved requests expire after 15 minutes.
  - Switching a probe off never needs approval.
  - DynLog refuses to start the API with approval on unless it can tell people apart: a users file with at least two users, or mutual TLS.
- **Audit log** (`DYNLOG_AUDIT`: `stderr` by default, or a file): one JSON line per change and per refused request: who, role, address, probe, fields, TTL, result. It's written synchronously and never dropped.

  ```json
  {"type":"dynlog_audit","time":"…","instance":"pod-1","action":"probe_approved","who":"bob","role":"admin","probe_id":1827…,"requested_by":"otto","fields":["order","total"],"ttl":"3s"}
  ```

  The actions are `probe_on`, `probe_off`, `probe_requested`, `probe_approved`, `probe_rejected`, `probe_expired`, `output` and `denied`.
- **Output destinations:** through the API, events can go to `stderr`, `stdout`, `separate`, or a file **inside `DYNLOG_OUTPUT_DIR`**. Symlinks that lead outside it are refused. Without `DYNLOG_OUTPUT_DIR`, the API can't name files at all. Start-up settings aren't limited: they come from whoever deploys the service.

### What it costs

Measured on a real Gin + GORM + Postgres service (macOS developer laptop) with **every one of its 9,588 probes switched on** under HTTP load. Rate limits keep the output bounded:

| | Before optimization | Now |
|---|---|---|
| Throughput with all probes on | ~400 req/s (37× slower than normal) | ~15,500 req/s (the same as a normal build) |
| Encoding one event | 2,943 ns · 9,189 B · 74 allocs | 438 ns · 72 B · 5 allocs |
| Inactive probe in a loop | | ~0.4 ns per iteration |
| Rate-limited probe in a loop | | ~0.45 ns per iteration |
| Binary size (stripped, every function instrumented) | +52% | +34.5% (28.4 → 38.2 MB) |

**Latency side by side, on the same service** ([full results, video and raw data](bench/results/2026-12-25-collegefest/)): a normal build and a DynLog build ran at the same time, each receiving 1,000 requests/s:

| State of the DynLog build | p50 | p99 | CPU |
|---|---|---|---|
| all probes off | +0.0% | +0.4% | +0.0% |
| one probe on, capturing every request (8.7 KB events) | +24 µs (+5.1%) | +0.2% | +7.5% |
| all 9,588 probes on (stress test) | +0.4% | +187% (2.2 → 6.2 ms) | +15% |
| binary size, stripped | | | +0.6% with `-include` on one area, +34.5% with every function |

![DynLog benchmark on a real service](bench/results/2026-12-25-collegefest/metrics.png)

These are measurements from one machine and one service, not guarantees. Use `-include` to instrument only the code you expect to look at. That shrinks both the binary and the per-call cost. To measure your own service, see [Benchmarks](#benchmarks).

### Repository layout

```text
cmd/dynlog/          CLI: `dynlog build` and `dynlog test` (package discovery, overlay, manifest)
compiler/            the instrumenter: AST rewrite, probe placement, manifest types
runtime/             imported by instrumented code
  runtime.go         gates, probe registry, TTLs, start-up configuration
  control.go         control API: TLS, users and roles, approvals, audit log, instance name
  source.go          centralised probe list: read, poll, reconcile
  capture.go         On / Begin / Add / Emit, rate limiters, clock
  encode.go          single-pass JSON encoder and type cache, safe Error() calls
  output.go          output modes, batching writer, backoff, Flush
scripts/dl           operator helper (bash + jq + curl)
scripts/smoke.sh     end-to-end test: build, run, switch a probe on, check the event
scripts/benchmark.sh baseline vs. instrumented benchmarks
examples/            sample programs (payment flow, generics/methods/variadics)
docs/                architecture diagram (draw.io source and exported PNG)
```

## Use DynLog in your own service

You need Go 1.24 or newer for `go get -tool`. The DynLog module itself needs Go 1.23+.

```bash
# From your application's module:
go get -tool github.com/Sar-thak-3/Dynlog/cmd/dynlog@main

go tool dynlog build \
  -o ./bin/my-service \
  -output=separate \
  -include '^(Handle|Process)' \
  ./cmd/my-service
```

What `go get -tool` does:

- It downloads DynLog's **source** into the Go module cache (`$(go env GOMODCACHE)`, usually `~/go/pkg/mod`), not into your repository.
- It adds a `tool` line and a `require` line to your `go.mod`, so the generated code's import of `github.com/Sar-thak-3/Dynlog/runtime` resolves.
- `go tool dynlog` compiles the CLI on first use and caches it.

Run the binary with the control API on:

```bash
DYNLOG_ADDR=127.0.0.1:6069 ./bin/my-service
```

To use a local checkout instead of the published module:

```bash
go mod edit -require=github.com/Sar-thak-3/Dynlog@v0.0.0
go mod edit -replace=github.com/Sar-thak-3/Dynlog=/absolute/path/to/dynlog
go run github.com/Sar-thak-3/Dynlog/cmd/dynlog build -o ./bin/my-service ./cmd/my-service
```

`dl build <service-dir>` does the same without touching your `go.mod`, by using a temporary `go.work`. See [The dl helper](#the-dl-helper).

## Running on many servers

A service usually runs as several copies: pods in Kubernetes, ECS tasks, EC2 instances. The copies share an image and configuration, but each is a separate process with its own probes and its own events. A request reaches only one copy, so a probe has to be on in all of them, including copies started later by autoscaling, restarts or deploys.

DynLog has two ways to do that.

### The centralised probe list (recommended)

Every copy reads one shared list: at start-up, and again every `DYNLOG_PROBES_POLL` (default `10s`). It switches its probes on and off to match. You change the list once, with `dl … --fleet`.

```text
          you:  dl on services/auth.go:71 user,email --ttl 30m --fleet
                         │  writes the list ONCE
                         ▼
          ┌──────────────────────────────────────┐
          │  probes.json  (one shared copy)      │
          │  ConfigMap / AppConfig / S3 / file   │
          └──────────────────────────────────────┘
             ▲          ▲          ▲          ▲
        read at start-up, then every DYNLOG_PROBES_POLL
             │          │          │          │
           pod A      pod B      pod C     pod D (new: reads it at start → probe on)
```

The list:

```json
{"probes": [
  {"id": 15977944886733033697, "build": "5fc0bd4f6ef1",
   "fields": ["user", "email"], "rate": 50,
   "expires_at": "2026-12-25T10:30:00Z",
   "location": "services/auth.go:71", "function": "SignIn"}
]}
```

| Field | Meaning |
|---|---|
| `id` | the probe, from the manifest |
| `build` | optional. Only binaries with this build ID apply the entry. `dynlog build` hashes the probes into a build ID, which it compiles into the binary and writes into the manifest (`build_id`). During a rolling deploy, old and new pods never apply each other's probes |
| `fields`, `rate` | as in `dl on`. `name!` works too |
| `expires_at` | optional absolute time. A copy that starts later runs the probe only for the time left. Without it, the probe stays on while it's listed (`DYNLOG_DEFAULT_TTL` doesn't apply to listed probes) |
| `location`, `function` | for people reading the list; DynLog ignores them |

How the list behaves:
- **New copies are covered:** a copy reads the list during start-up, before its first request.
- **The list wins for the probes it lists:** a listed probe that someone switches off through the API comes back on at the next read. Probes switched on through the API that aren't in the list are left alone.
- **A missing or broken list changes nothing:** the copy keeps its current probes, logs the error once, and shows it in `/health` under `probe_list`.
- **Every change is audited:** each copy writes `probe_on` and `probe_off` with `"who":"probe list"`.

**On AWS EKS (Kubernetes): a ConfigMap.** Mount it as a volume, so the kubelet keeps the file up to date in every pod:

```yaml
spec:
  containers:
    - name: api
      env:
        - { name: DYNLOG_PROBES_SOURCE, value: /etc/dynlog/probes.json }
        - { name: DYNLOG_INSTANCE, valueFrom: { fieldRef: { fieldPath: metadata.name } } }
      volumeMounts:
        - { name: dynlog, mountPath: /etc/dynlog }      # a directory: NOT subPath
  volumes:
    - name: dynlog
      configMap: { name: dynlog-probes, optional: true } # pods start even before the first `dl --fleet`
```

```bash
export DYNLOG_FLEET=configmap:prod/dynlog-probes DYNLOG_MANIFEST=./api.dynlog.json
dl on services/auth.go:71 user,email --ttl 30m --fleet    # every pod, now and new
dl active --fleet                                          # what the list says
dl off services/auth.go:71 --fleet
dl off-all --fleet
```

How the change travels:
1. **Storage:** the ConfigMap lives in the cluster's own database (etcd), which AWS runs for EKS.
2. **Into each pod:** the kubelet on each node writes the new content into every pod's file, all at once, usually within a minute.
3. **Into DynLog:** each pod notices within its poll interval.

Who may change the list is decided by Kubernetes permissions (`update` on `configmaps`), mapped from your IAM role. Don't use `subPath` mounts or ConfigMap environment variables: Kubernetes never updates those.

**On ECS or EC2: AWS AppConfig or S3.**
- **AppConfig:** run the AppConfig Agent as a sidecar and point DynLog at it: `DYNLOG_PROBES_SOURCE=http://localhost:2772/applications/<app>/environments/<env>/configurations/<profile>`. Publish the list as a new AppConfig version.
- **S3:** use `DYNLOG_FLEET=s3://bucket/dynlog/probes.json` for `dl` (it uses the `aws` CLI), and give each copy a URL it can read.
- **Your own HTTPS endpoint:** set `DYNLOG_PROBES_SOURCE_TOKEN` to send `Authorization: Bearer <token>`.

DynLog reads files and plain HTTP itself, so it needs no AWS SDK.

### Fan-out to the copies running now

For a quick one-off, `dl` can also send each command straight to every copy's control API. `DYNLOG_URL` takes a comma-separated list:

```bash
export DYNLOG_URL=https://10.0.1.12:6069,https://10.0.1.13:6069
export DYNLOG_CACERT=ca.pem DYNLOG_CERT=me.pem DYNLOG_KEY=me.key
dl on services/auth.go:71 user,email --ttl 15m
#   ok        https://10.0.1.12:6069
#   FAILED    https://10.0.1.13:6069  HTTP 404: probe 1597… is not in this binary (instance api-old-x2k): …
```

This reaches only the copies that exist when you run it. A 404 usually means that copy runs an older build: `GET /health` shows each copy's `build_id`. In Kubernetes you can also keep the control API on loopback and use `kubectl port-forward` to each pod.

### Collecting events

Every event carries `instance` (the pod name), so all copies can be searched together.
- **Shared mode:** events go to stderr, which your log pipeline already ships (Fluent Bit or Container Insights → CloudWatch Logs).
- **Separate mode:** point the shipper at the event file.

```text
fields @timestamp, instance, fields.user.ID
| filter type = "dynlog_event" and probe_id = 15977944886733033697
| sort @timestamp desc
```

## Try it in this repository

```bash
go run ./cmd/dynlog build -o ./bin/payment -include '^ProcessPayment$' ./examples/payment
# → bin/payment (instrumented binary) and bin/payment.dynlog.json (manifest)
```

Terminal A: start it. The demo delay leaves time to switch on a probe before `ProcessPayment` runs.

```bash
DYNLOG_ADDR=127.0.0.1:6069 DYNLOG_DEMO_DELAY=10s ./bin/payment
```

Terminal B: pick a probe where `balance` and `user` are in scope, and capture only `balance`.

```bash
PROBE_ID=$(jq -r '.probes[]
  | select(.function == "ProcessPayment"
      and ([.variables[].name] | index("balance"))
      and ([.variables[].name] | index("user")))
  | .id' ./bin/payment.dynlog.json | head -n 1)

curl -X POST http://127.0.0.1:6069/v1/probes \
  -H 'Content-Type: application/json' \
  -d "{\"id\":${PROBE_ID},\"enabled\":true,\"fields\":[\"balance\"]}"
```

Terminal A prints an event like this. Neither `req` nor `user` was evaluated:

```text
{"type":"dynlog_event","time":"...","probe_id":11284641088239557528,"fields":{"balance":4700}}
```

## The dl helper

`scripts/dl` (bash, needs `jq` and `curl`) wraps the CLI, the manifest and the control API. You work in `file:line` and it finds the probe IDs. Put it on your `PATH`, run it from your service's directory, and run `dl` with no arguments for full help.

| Command | Does |
|---|---|
| `dl build [--output mode] <service-dir> [package] [include-regex]` | builds `bin/<name>` and its manifest. Events go to `bin/dynlog-events.jsonl` unless `--output` says otherwise |
| `dl where` | lists instrumented files |
| `dl where <folder>` | lists functions under a folder |
| `dl where <file>[:line]` | lists probe lines with their variables; `(owned)` marks maps shown in full |
| `dl where <function-regex>` | lists probe lines of matching functions |
| `dl on <file>:<line> [var1,var2] [rate] [--ttl 15m]` | starts logging at that line. `var!` shows a map variable's contents when you know it isn't shared. `--ttl` switches it off by itself |
| `dl off <file>:<line>` | stops logging at that line |
| `dl off-all` | stops every probe |
| `dl active` | shows active probes as `file:line` |
| `dl tail [file]` | follows the event file, pretty-printed (asks the service which file it writes) |
| `dl pretty` | pretty-prints events from stdin, with `file:line` |
| `dl output [mode]` | shows or switches where events go |
| `dl on … --fleet`, `dl off … --fleet`, `dl off-all --fleet` | change the [centralised probe list](#the-centralised-probe-list-recommended) in `DYNLOG_FLEET` instead of calling copies, which reaches every copy, including new ones |
| `dl active --fleet` | shows the list: location, fields, time left, and whether each entry is for this manifest's build |
| `dl pending` | lists probe requests waiting for approval |
| `dl approve <file>:<line>` / `dl reject <file>:<line>` | decides a pending request (an admin other than the requester) |

`dl` reads these settings:
- `DYNLOG_MANIFEST` (default: the newest `./bin/*.dynlog.json`);
- `DYNLOG_URL` (default `http://127.0.0.1:6069`; comma-separated for [many servers](#running-on-many-servers));
- `DYNLOG_TOKEN`;
- `DYNLOG_CACERT`, and `DYNLOG_CERT` with `DYNLOG_KEY`, for TLS and mutual TLS;
- `DYNLOG_EVENTS`;
- `DYNLOG_FLEET`, the shared list for `--fleet`: `configmap:<namespace>/<name>` (uses `kubectl`), `s3://<bucket>/<key>` (uses the `aws` CLI), or a file path.

## Reference

### `dynlog build` / `dynlog test` flags

| Flag | Meaning |
|---|---|
| `-o <path>` | output binary. The manifest goes next to it as `<path>.dynlog.json` |
| `-manifest <path>` | write the manifest somewhere else |
| `-include <regex>` | instrument only functions whose names match |
| `-output <value>` | default event destination compiled into the binary (see [Where events go](#4-where-events-go)) |
| `-ldflags`, `-trimpath`, `-tags` | passed to `go build` |

`dynlog test [flags] -- <go test args>` runs `go test` against instrumented source, which is useful for benchmarks.

### Environment variables (read by the instrumented binary)

| Variable | Default | Meaning |
|---|---|---|
| `DYNLOG_ADDR` | unset: no control API | control API address, e.g. `127.0.0.1:6069`. Non-loopback needs TLS and authentication |
| `DYNLOG_TOKEN` | unset | one shared bearer token (identity `token`, role admin) |
| `DYNLOG_USERS_FILE` | unset | named users: `name role [token]` per line |
| `DYNLOG_TLS_CERT`, `DYNLOG_TLS_KEY` | unset | serve the control API over HTTPS |
| `DYNLOG_TLS_CLIENT_CA` | unset | require client certificates signed by this CA (mutual TLS) |
| `DYNLOG_REQUIRE_APPROVAL` | `false` | probe activations wait for a second admin's approval |
| `DYNLOG_AUDIT` | `stderr` | where audit records go: `stderr`, `stdout` or a file |
| `DYNLOG_OUTPUT_DIR` | unset | the only directory the API may send event files to |
| `DYNLOG_DEFAULT_TTL` | unset: no expiry | TTL for probes switched on without one, e.g. `30m` |
| `DYNLOG_INSTANCE` | host name | this copy's name, in every event and audit record |
| `DYNLOG_PROBES_SOURCE` | unset | the [centralised probe list](#the-centralised-probe-list-recommended): a file path or an `http(s)://` URL |
| `DYNLOG_PROBES_POLL` | `10s` | how often to re-read the probe list (at least `1s`) |
| `DYNLOG_PROBES_SOURCE_TOKEN` | unset | sent as `Authorization: Bearer <token>` when the list is a URL |
| `DYNLOG_OUTPUT` | build default, else `stderr` | event destination |
| `DYNLOG_RATE` | `100` | default events per second for each probe |
| `DYNLOG_GLOBAL_RATE` | `2000` | events per second across all probes |
| `DYNLOG_PROBES` | unset | comma-separated probe IDs to switch on at start-up, capturing all variables |

## Development

```bash
go vet ./...
go test ./...
go test -race ./...
bash ./scripts/smoke.sh      # end to end; needs curl and jq
```

DynLog has no third-party dependencies: the compiler uses the standard `go/*` packages, and the runtime uses only the standard library. CI runs all of the above on every push.

### Benchmarks

**On a real service, side by side:** [bench/](bench/README.md) runs a normal build and a DynLog build of your service at the same time under the same fixed-rate load, records the live latency dashboard to MP4, and produces an image of every metric (p50 to p99.9, CPU, memory, binary size, build time). The [published run](bench/results/2026-12-25-collegefest/) has the video, image and raw data.

**Microbenchmarks:** `scripts/benchmark.sh` compares three builds of `examples/payment`: plain, with only `ProcessPayment` instrumented, and with every function instrumented (all probes off). You can also run them by hand:

```bash
go test -run '^$' -bench '^BenchmarkProcessPayment$' -benchmem -count=10 ./examples/payment > baseline.txt
go run ./cmd/dynlog test -include '^ProcessPayment$' -- -run '^$' -bench '^BenchmarkProcessPayment$' -benchmem -count=10 ./examples/payment > selective.txt 2>&1
go run ./cmd/dynlog test -- -run '^$' -bench '^BenchmarkProcessPayment$' -benchmem -count=10 ./examples/payment > broad.txt 2>&1
benchstat baseline.txt selective.txt broad.txt   # go install golang.org/x/perf/cmd/benchstat@latest
```

The runtime has its own benchmarks for each cost level, from an inactive probe through to a full capture: `go test -bench . ./runtime`. Microbenchmarks are not enough to validate a service. Run it under representative concurrent load and compare throughput and p50/p95/p99 latency.

## Limitations

Known limitations, safety warnings and open issues are in **[LIMITATIONS.md](LIMITATIONS.md)**. The ones to know before you start:

- **Maps show only their size unless DynLog knows the read is safe.** `name!` overrides that, and if the map is shared, the process can crash.
- **Exported fields such as `Password` are captured as they are.** Always name the variables you want.
- **The control API is open on localhost by default.** For anything shared, use named users or mutual TLS, an audit log and TTLs (see [Securing the control API](#5-securing-the-control-api)).

## Roadmap

### v2

v2 covers three things that v1 cannot do. (The centralised probe list, once planned for v2, is available now: see [Running on many servers](#running-on-many-servers).)

#### 1. Dynamic conditional probing

Today a probe fires on every call that reaches its line, up to its rate limit. In v2 you will attach a condition when you switch a probe on, and the probe fires only when the condition is true:

```bash
dl on services/auth.go:71 user,email --when 'user.ID == 42'
dl on handlers/order.go:118 order --when 'order.Amount > 10000 && order.Status == "failed"'
```

The condition is sent to the running service like any other probe change, with no rebuild or restart, so you can capture one user's or one order's path through production traffic without logging everyone else's.

#### 2. Probes inside closures and inline handlers

v1 instruments named functions only. The bodies of function literals get no probes, and that includes inline route handlers and goroutine bodies:

```go
r.GET("/login", func(c *gin.Context) {   // v2: probes on every line in here
    ...
})
go func() { process(job) }()              // v2: and here
```

In v2, closures get the same two-copy treatment as named functions: a gate check and a traced copy. Variables captured from the surrounding function will be visible to their probes too.

#### 3. Probes inside third-party modules and the standard library (opt-in)

v1 instruments only your own module, so you can see what you pass to Gin or GORM and what comes back, but not what happens inside. In v2 you will be able to name extra modules to instrument:

```bash
dynlog build -include-module github.com/gin-gonic/gin \
             -include-module gorm.io/gorm \
             -o ./bin/api ./cmd/api
```

The standard library will be opt-in per package (for example `net/http`). Packages the DynLog runtime itself depends on (`sync`, `time`, `runtime` and others) can never be instrumented, because DynLog would then be probing its own code. Every extra module makes the binary larger, so this stays opt-in.
