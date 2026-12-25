#!/usr/bin/env python3
"""Builds the DynLog documentation site: docs/site/*.html.

Run from anywhere:  python3 docs/site/build.py

Each page's content is written below in a small Markdown subset:
  # / ## / ### headings, paragraphs, - and 1. lists (two levels),
  ``` code fences, | tables |, > [!NOTE] / [!TIP] / [!WARNING] callouts,
  inline `code`, **bold**, [links](page.html#anchor), and raw HTML blocks
  (lines starting with "<", up to the next blank line).
No dependencies beyond the Python standard library.
"""
import html
import os
import re

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = "https://github.com/Sar-thak-3/Dynlog"

# ---------------------------------------------------------------------------
# Minimal Markdown
# ---------------------------------------------------------------------------


def esc(text):
    return html.escape(text, quote=True)


def inline(text):
    # Code spans become placeholders first, so **bold `code`** and [`code`](x) work.
    codes = []

    def stash(m):
        codes.append("<code>" + esc(m.group(1)) + "</code>")
        return f"\x00{len(codes) - 1}\x00"

    text = esc(re.sub(r"`([^`]*)`", stash, text))
    text = re.sub(r"\*\*(.+?)\*\*", r"<strong>\1</strong>", text)
    text = re.sub(r"(?<![\w*])\*([^*\s][^*]*?)\*(?![\w*])", r"<em>\1</em>", text)
    text = re.sub(r"\[([^\]]+)\]\(([^)\s]+)\)", r'<a href="\2">\1</a>', text)
    return re.sub(r"\x00(\d+)\x00", lambda m: codes[int(m.group(1))], text)


def slug(text):
    text = re.sub(r"[`*]", "", text).lower()
    text = re.sub(r"[^a-z0-9 -]", "", text)
    return re.sub(r"[ ]+", "-", text.strip())


def codeblock(lang, code):
    label = f'<span class="lang">{esc(lang)}</span>' if lang else ""
    return (f'<div class="code">{label}<button class="copy" type="button">Copy</button>'
            f'<pre><code>{esc(code)}</code></pre></div>')


LIST_ITEM = re.compile(r"^(\s*)(- |\d+\. )(.*)$")


def render_list(lines):
    """Two-level lists: top-level items at column 0, nested items indented."""
    ordered = bool(re.match(r"\d+\. ", lines[0]))
    items = []  # [text, [subitems], sub_ordered]
    for line in lines:
        m = LIST_ITEM.match(line)
        if m and not m.group(1):
            items.append([m.group(3), [], False])
        elif m:
            items[-1][1].append(m.group(3))
            items[-1][2] = m.group(2) != "- "
        else:  # continuation line
            if items[-1][1]:
                items[-1][1][-1] += " " + line.strip()
            else:
                items[-1][0] += " " + line.strip()
    tag = "ol" if ordered else "ul"
    out = [f"<{tag}>"]
    for text, subs, sub_ordered in items:
        out.append("<li>" + inline(text))
        if subs:
            st = "ol" if sub_ordered else "ul"
            out.append(f"<{st}>" + "".join("<li>" + inline(s) + "</li>" for s in subs) + f"</{st}>")
        out.append("</li>")
    out.append(f"</{tag}>")
    return "".join(out)


def render_table(lines):
    # "\|" is a literal pipe inside a cell.
    rows = [[c.strip().replace("\x01", "|") for c in l.strip().replace("\\|", "\x01").strip("|").split("|")]
            for l in lines]
    head, body = rows[0], rows[2:]
    out = ['<div class="table"><table><thead><tr>']
    out += ["<th>" + inline(c) + "</th>" for c in head]
    out.append("</tr></thead><tbody>")
    for r in body:
        out.append("<tr>" + "".join("<td>" + inline(c) + "</td>" for c in r) + "</tr>")
    out.append("</tbody></table></div>")
    return "".join(out)


def md(src):
    lines = src.strip("\n").split("\n")
    out, i = [], 0

    def starts_block(l):
        return (l.startswith("```") or l.startswith("#") or l.startswith("|") or l.startswith("> ")
                or l.startswith("<") or bool(LIST_ITEM.match(l)))

    while i < len(lines):
        line = lines[i]
        if not line.strip():
            i += 1
            continue
        if line.startswith("```"):
            lang, buf = line[3:].strip(), []
            i += 1
            while not lines[i].startswith("```"):
                buf.append(lines[i])
                i += 1
            i += 1
            out.append(codeblock(lang, "\n".join(buf)))
            continue
        m = re.match(r"^(#{1,3}) (.+)$", line)
        if m:
            level, text = len(m.group(1)), m.group(2)
            out.append(f'<h{level} id="{slug(text)}">{inline(text)}</h{level}>')
            i += 1
            continue
        if line.startswith("|"):
            buf = []
            while i < len(lines) and lines[i].startswith("|"):
                buf.append(lines[i])
                i += 1
            out.append(render_table(buf))
            continue
        if line.startswith("> "):
            buf = []
            while i < len(lines) and lines[i].startswith(">"):
                buf.append(lines[i][1:].strip())
                i += 1
            kind = "note"
            km = re.match(r"\[!(NOTE|TIP|WARNING)\]", buf[0])
            if km:
                kind = km.group(1).lower()
                buf = buf[1:]
            title = {"note": "Note", "tip": "Tip", "warning": "Warning"}[kind]
            out.append(f'<div class="callout {kind}"><div class="callout-title">{title}</div>{md(chr(10).join(buf))}</div>')
            continue
        if line.startswith("<"):
            buf = []
            while i < len(lines) and lines[i].strip():
                buf.append(lines[i])
                i += 1
            out.append("\n".join(buf))
            continue
        if LIST_ITEM.match(line):
            buf = []
            while i < len(lines) and lines[i].strip() and (LIST_ITEM.match(lines[i]) or lines[i].startswith(" ")):
                buf.append(lines[i])
                i += 1
            out.append(render_list(buf))
            continue
        buf = []
        while i < len(lines) and lines[i].strip() and not starts_block(lines[i]):
            buf.append(lines[i].strip())
            i += 1
        out.append("<p>" + inline(" ".join(buf)) + "</p>")
    return "\n".join(out)


# ---------------------------------------------------------------------------
# Pages
# ---------------------------------------------------------------------------

PAGES = []  # (file, nav title, group, content)


def page(file, title, group, content):
    PAGES.append((file, title, group, content))


page("index.html", "Overview", "Introduction", r'''
# DynLog

**Turn on logging at any line of a running Go service and capture the variables in scope there: no log statements in your code, no redeploy.**

You build your service once with `dynlog build` instead of `go build`. While it runs, you pick a line, for example `dl on services/auth.go:71 user,email`, and DynLog starts writing that line's variables as JSON events. When you're done, you switch it off. Your source files are never modified.

> [!WARNING]
> DynLog is experimental. It works end to end and has been load-tested on a real service, but read [Limitations](limitations.html) before pointing it at production traffic or personal data.

<div class="cards">
<a class="card" href="getting-started.html"><strong>Getting started</strong><span>Install DynLog and capture your first variables in five minutes.</span></a>
<a class="card" href="architecture.html"><strong>How it works</strong><span>Build-time instrumentation, the hot path, the control path and output.</span></a>
<a class="card" href="dl.html"><strong>The dl helper</strong><span>Find probe lines, switch them on and off, read events.</span></a>
<a class="card" href="fleet.html"><strong>Many servers and AWS</strong><span>Every pod, including new ones, through one shared probe list.</span></a>
<a class="card" href="security.html"><strong>Security</strong><span>TLS, users and roles, approvals, audit log, TTLs.</span></a>
<a class="card" href="benchmarks.html"><strong>Benchmarks</strong><span>Normal vs DynLog build on a real service, side by side, with a video.</span></a>
<a class="card" href="reference.html"><strong>Reference</strong><span>Every flag, setting, endpoint and file format.</span></a>
</div>

## Why DynLog

When something goes wrong in production, the information you need is usually a variable at a specific line: the user that was loaded, the error that came back, the amount that was calculated. Normally you'd add a log statement, get it reviewed, deploy, wait for the problem to happen again, then remove the log statement and deploy again.

With DynLog the log statement is already there, switched off, at every line:

- **No code changes:** probes are added at build time, and your source files stay untouched.
- **No redeploy:** switching a probe on or off takes effect on the next call of that function.
- **Only what you ask for:** you name the variables to capture; nothing else is read or encoded.
- **Bounded cost:** rate limits, a bounded queue and size limits mean a probe can't flood your logs or slow your requests.
- **Your logs, your pipeline:** events are JSON lines on stderr or in a file, collected like any other log. No agent, no vendor.

## How it works, in one minute

1. **At build time**, DynLog rewrites a copy of each function and adds a *probe* before each statement: a tiny check that can capture the variables in scope at that point. It writes a *manifest* listing every probe (file, line, variables). The rewritten files reach the Go compiler through `go build -overlay`, so your files on disk stay untouched.
2. **At run time**, every probe starts switched off. A function with no active probe runs its original code, after one atomic load to check that.
3. **When you switch a probe on**, through a small HTTP API or a shared probe list, that function starts taking its instrumented path. At that one line, the selected variables are encoded as JSON and handed to a background writer. Your request never waits for output.

```bash
dl where services/auth.go               # which lines have probes, which variables
dl on services/auth.go:71 user,email --ttl 15m
dl tail                                 # events, pretty-printed
dl off services/auth.go:71
```

```json
{"type":"dynlog_event","time":"2026-12-25T10:15:42.123456Z","probe_id":15977944886733033697,"instance":"api-7d9f-x2k","fields":{"email":"you@example.com","user":{"ID":42,"Email":"you@example.com"}}}
```

## What it costs

A normal build and a DynLog build of a real Gin + GORM + PostgreSQL service ran side by side, each receiving 1,000 requests/s at the same time ([full results and video](benchmarks.html)):

| State of the DynLog build | p50 | p99 | CPU |
|---|---|---|---|
| all probes off | +0.0% | +0.4% | +0.0% |
| one probe on, capturing every request | +24 µs | +0.2% | +7.5% |
| all 9,588 probes on (stress test) | +0.4% | +187% | +15% |
| binary size, stripped | | | +0.6% for one area, +34.5% for every function |

Earlier optimization work on the same service, with **all 9,588 probes switched on** under maximum load:

| | Before optimization | Now |
|---|---|---|
| Throughput, all probes on | about 400 req/s (37× slower) | about 15,500 req/s (same as a normal build) |
| Encoding one event | 2,943 ns, 74 allocations | about 320 ns, 1 allocation |
| Inactive probe in a loop | | about 0.4 ns per iteration |
| Binary size (stripped, every function instrumented) | +52% | +34.5% |

See [What it costs](architecture.html#what-it-costs) for what each number means, and [Benchmarks](benchmarks.html) for a side-by-side latency test on a real service, with a video.
''')

page("getting-started.html", "Getting started", "Introduction", r'''
# Getting started

This page takes you from nothing to your first captured variables. Pick one of three routes:

| Route | Use it when |
|---|---|
| [Try the example](#try-the-example-in-this-repository) | you want to see DynLog work in two minutes |
| [Add DynLog to your service](#add-dynlog-to-your-service) | you're ready to use it on your own Go module |
| [Use dl build with a local checkout](#use-dl-build-without-touching-gomod) | you want to try it on a service without editing its `go.mod` |

## Requirements

- **Go 1.23 or newer.** `go get -tool` needs Go 1.24 or newer.
- **A Go module** for the service you want to instrument.
- **For the `dl` helper:** bash, `jq` and `curl`. For `--fleet` on Kubernetes, `kubectl`; for S3, the `aws` CLI.

## Try the example in this repository

```bash
git clone https://github.com/Sar-thak-3/Dynlog.git && cd Dynlog
go run ./cmd/dynlog build -o ./bin/payment -include '^ProcessPayment$' ./examples/payment
```

This writes two files:

| File | What it is |
|---|---|
| `bin/payment` | the instrumented program |
| `bin/payment.dynlog.json` | the manifest: every probe, its file and line, and the variables in scope |

**Terminal A:** start the program with its control API on. The demo delay leaves time to switch on a probe before `ProcessPayment` runs.

```bash
DYNLOG_ADDR=127.0.0.1:6069 DYNLOG_DEMO_DELAY=10s ./bin/payment
```

**Terminal B:** find a probe where `balance` is in scope, and capture only `balance`.

```bash
PROBE_ID=$(jq -r '.probes[]
  | select(.function == "ProcessPayment" and ([.variables[].name] | index("balance")))
  | .id' ./bin/payment.dynlog.json | head -n 1)

curl -X POST http://127.0.0.1:6069/v1/probes \
  -H 'Content-Type: application/json' \
  -d "{\"id\":${PROBE_ID},\"enabled\":true,\"fields\":[\"balance\"]}"
```

Terminal A prints an event. Only `balance` was read; no other variable was touched:

```text
{"type":"dynlog_event","time":"...","probe_id":11284641088239557528,"instance":"my-laptop","fields":{"balance":4700}}
```

## Add DynLog to your service

**1. Add the tool to your module.** From your service's directory:

```bash
go get -tool github.com/Sar-thak-3/Dynlog/cmd/dynlog@main
```

This downloads DynLog's source into the Go module cache (usually `~/go/pkg/mod`), not into your repository. It adds a `tool` line and a `require` line to your `go.mod`, so the generated code's import of `github.com/Sar-thak-3/Dynlog/runtime` resolves. `go tool dynlog` compiles the CLI the first time you use it.

**2. Build an instrumented binary.**

```bash
go tool dynlog build -o ./bin/api -output=separate -include '^(Handle|Process)' ./cmd/api
```

| Flag | Meaning |
|---|---|
| `-o ./bin/api` | the binary. The manifest goes next to it as `bin/api.dynlog.json` |
| `-output=separate` | events go to their own file (`./dynlog-events.jsonl`) instead of stderr |
| `-include '<regex>'` | instrument only matching functions. Leave it out to instrument every function in your module |

**3. Run it with the control API on.**

```bash
DYNLOG_ADDR=127.0.0.1:6069 ./bin/api
```

**4. Switch on a probe** with [the dl helper](dl.html) (next section) or `curl`.

> [!TIP]
> Start with `-include` on the packages you're investigating. Instrumenting everything works, but it makes the binary larger (+34.5% stripped when every function of a real service was instrumented, +0.6% for one area).

## Install the dl helper

`dl` is a bash script that turns `file:line` into probe IDs, calls the control API, and pretty-prints events. It lives in the DynLog repository:

```bash
git clone https://github.com/Sar-thak-3/Dynlog.git ~/src/dynlog
ln -s ~/src/dynlog/scripts/dl /usr/local/bin/dl
dl                      # prints help
```

Run `dl` from your service's directory. It finds the newest `./bin/*.dynlog.json` by itself; set `DYNLOG_MANIFEST` to use another.

## Use dl build without touching go.mod

`dl build` instruments a service using your local DynLog checkout and a temporary `go.work` file, so the service's `go.mod` and `go.sum` stay unchanged:

```bash
dl build ~/src/my-service ./cmd/server
# → ~/src/my-service/bin/server-dynlog
#   ~/src/my-service/bin/server-dynlog.dynlog.json
#   events: ~/src/my-service/bin/dynlog-events.jsonl
```

The arguments are `dl build [--output <mode>] <service-dir> [go-package] [include-regex]`. The package defaults to `./cmd/server`, and events default to a separate file in `bin/`.

## Your first probe

With the service running (`DYNLOG_ADDR=127.0.0.1:6069 ./bin/server-dynlog`), open a second terminal in the service's directory:

```bash
dl where                           # instrumented files
dl where services                  # functions under a folder
dl where services/auth.go          # probe lines in a file, with their variables
```

```text
services/auth.go:68   (*AuthService).SignIn   ctx, email, password, s
services/auth.go:71   (*AuthService).SignIn   ctx, email, password, s, user, err
```

Switch on the probe at line 71, capturing two variables, for 15 minutes:

```bash
dl on services/auth.go:71 user,err --ttl 15m
```

Watch events in a third terminal:

```bash
dl tail
```

```text
▶ services/auth.go:71 (*AuthService).SignIn  2026-12-25T10:15:42Z  @my-laptop
{"user":{"ID":42,"Email":"you@example.com","Name":"Asha"},"err":null}
```

Switch it off when you're done:

```bash
dl off services/auth.go:71
```

> [!WARNING]
> Name the variables you want. With no list, every variable in scope is captured, including parameters like `password`. See [Data safety](limitations.html#data-safety).

## Next steps

- [How it works](architecture.html): what the build did, and why switching a probe on is cheap.
- [What gets captured](capturing.html): probe placement, maps, limits and the event format.
- [Many servers and AWS](fleet.html): switching probes on in every pod.
''')

page("architecture.html", "How it works", "Introduction", r'''
# How it works

DynLog has three parts:

| Part | Where it lives | What it does |
|---|---|---|
| **The instrumenter** | `cmd/dynlog`, `compiler/` | builds your service with probes added, and writes the manifest |
| **The runtime** | `runtime/`, a library the generated code imports | gates, rate limits, encoding, output, control API, probe list |
| **The operator tools** | `scripts/dl`, or `curl` | find probes, switch them on and off, read events |

<figure><a href="../architecture.png"><img src="../architecture.png" alt="DynLog architecture diagram: build time, run time hot path and control path, operator tools"></a><figcaption>The three stages. Source: docs/architecture.drawio. The diagram predates the security and probe-list features, which are described below. Click to enlarge.</figcaption></figure>

## 1. Build time

`dynlog build` stands in for `go build`. It runs once per build of your service.

1. **Find the code to instrument.** `go list -deps` lists the root package and every package it imports. DynLog keeps the packages in your own module and skips the standard library and third-party modules. `-include '<regex>'` narrows it further to matching function names.
2. **Rewrite each file in memory.** `compiler.InstrumentFile` parses the file (`go/parser`), type-checks it (`go/types`) to name variable types, and changes the syntax tree (`go/ast`):
  - the original function keeps its body, and a **gate check** goes in at the top;
  - a **traced copy** of the function is generated, with a probe before each supported statement;
  - a package-level **gate variable** registers the function and its probe IDs with the runtime at start-up.
3. **Hand the copies to the Go compiler.** The rewritten files go to a temporary directory. An `overlay.json` maps each original path to its rewritten copy, and `go build -overlay` compiles as if the files had those contents. Your files on disk are never written.
4. **Write the manifest** next to the binary. For each probe it records the ID, function, file, line, column and the variables in scope.
5. **Stamp a build ID.** A hash of the probes goes into both the manifest (`build_id`) and the binary, so tools can tell which manifest belongs to which running build.

### What the generated code looks like

Given this function:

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
	if _dynlogGate_16640d466aa6f083.Enabled() {          // one atomic load
		return _dynlogTraced_16640d466aa6f083(email, password)
	}
	user, err := findUser(email)                         // original body, untouched
	if err != nil {
		return nil, err
	}
	return user, nil
}

func _dynlogTraced_16640d466aa6f083(email, password string) (*User, error) {
	_dynlogS := _dynlogGate_16640d466aa6f083.Load()      // this function's active probes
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
	// ... probes 2 and 3
	return user, nil
}

var _dynlogGate_16640d466aa6f083 = dynlogrt.RegisterFunction(
	1613429162593677443,                                   // function ID
	[]uint64{14714011718333616925, 14181677666123580370, // probe IDs, by index
		2925894531640808301, 3982904537571905596})
```

Three points about this design:

- **Two copies keep the common case fast.** The original body is what the Go compiler optimizes for normal traffic. The traced copy, with all its probes, runs only while one of that function's probes is on.
- **A probe sits before a statement**, so it sees the variables declared above it. To see `user` after `findUser`, use the probe on the next line.
- **Every probe is a fixed index.** `On(1)` means "slot 1 of this function's table": no hashing, no lookup by ID at run time.

**Probe IDs** are a 64-bit FNV-1a hash of `file|function|line|column`. They're stable for an unchanged file, but moving code changes them, so always use the manifest built with the binary you're running.

## 2. Run time: the hot path

Everything here runs in your own goroutines, inside your request handling. The rule is: **never block, and never allocate when off.**

| Step | Code | What happens | Cost |
|---|---|---|---|
| **Gate** | `gate.Enabled()` | each instrumented function has a `Gate`: an atomic pointer to a table of its active probes. `nil` means none, so the original body runs | one atomic load per call |
| **Load** | `gate.Load()` | the traced copy loads the table once on entry; a probe switched on mid-call takes effect on the next call | once per traced call |
| **On(i)** | `s.On(i)` | is probe *i* active, with rate budget left this second? One slot read and one flag compare; the Go compiler inlines it | well under 1 ns, even in loops |
| **Begin(i)** | `s.Begin(i)` | admission: per-probe rate limit (default 100 events/s), global limit (2,000/s) and queue space. If any check fails, **no variable is evaluated or encoded** | a few atomic operations |
| **Add** | `c.Add("x", x)` | if `x` was selected, it's encoded straight into a pooled buffer as JSON; unselected variables are skipped | about 320 ns for a typical struct |
| **Emit** | `c.Emit()` | puts the finished line on a buffered channel (1,024 events). If it's full, the event is dropped and counted. **It never waits** | one channel send |

How each check stays O(1):

```text
_dynlogGate_b252…   (package variable; its address is fixed when the program is linked)
┌──────────────────────┐
│ state: atomic pointer│──► nil                  ← no probe in this function is on
└──────────────────────┘
                       ──► FunctionState (exists only while a probe is on)
                           probes: [ nil | *probeState | nil | nil ]
                                     [0]       [1]       [2]   [3]
```

**The encoder** writes JSON in one pass, caching per-type field information so struct reflection happens once per type. See [What gets captured](capturing.html) for what it reads, how maps are kept safe, and its limits.

**The recursion guard.** Encoding an `error` calls its `Error()` method, which is your code and may itself be instrumented. While DynLog is inside such a call, every probe stands down, so an instrumented `Error()` can't recurse until the stack overflows. A panic inside `Error()` is caught and encoded as a placeholder.

## 3. Run time: the control path

This path runs only when something changes, so it can afford a mutex and an allocation.

```text
dl on auth.go:71 user,email
   │  looks up auth.go:71 in the manifest → probe ID 1597…
   ▼
POST 127.0.0.1:6069/v1/probes  {"id":1597…, "enabled":true, "fields":["user","email"], "ttl":"15m"}
   │  control server: authentication, role check, audit record
   ▼
probe registry: active[1597…] = {fields, rate, expiry}
   │  probeOwner[1597…] → the function that owns that probe
   ▼
refreshGate(): build a NEW table of that function's active probes,
   │           and atomically swap it into the function's Gate
   ▼
the next call of that function sees the table → takes the traced copy → probe fires
```

The hot path only ever reads a table and never takes a lock. A change builds a new table and swaps a pointer, so readers see either the old table or the new one, never a half-updated one.

Probes can be switched on from three places, all ending in the same registry:

| Source | How | Reaches |
|---|---|---|
| `DYNLOG_PROBES` | comma-separated IDs at start-up | this process |
| the control API | `POST /v1/probes`, `dl on` | the process you call |
| the [centralised probe list](fleet.html) | `DYNLOG_PROBES_SOURCE`, re-read every few seconds | every process that reads the list |

At start-up, the runtime package's `init` reads its settings, opens the event output and the audit log, reads the probe list, and starts the control server. A background clock updates the current second ten times a second, so rate checks never call `time.Now()`.

## 4. Where events go

A single writer goroutine takes events off the queue, writes them in batches through a 64 KB buffer, and flushes when the queue is momentarily empty. Under load, many events build up during one write, so the next flush writes them all with one system call.

```text
request goroutine                         writer goroutine (one; starts with the first probe)
─────────────────                         ───────────────────────────────────────────
encode → pooled buffer
Emit(): queue <- pointer  ─────────────►  take it, copy into a 64 KB buffer, return the buffer to the pool
        (full? drop and count)            take everything else already queued
                                          queue empty → one write() system call
                                                         │
                                                         ▼
                                     stderr / stdout (shared)   or   events.jsonl (separate)
```

| Output | Mode | Destination |
|---|---|---|
| `stderr` (default) or `shared` | shared | mixed into the application's stderr |
| `stdout` | shared | mixed into the application's stdout |
| `separate` | separate | `./dynlog-events.jsonl` in the working directory |
| a path, e.g. `/var/log/app/dynlog.jsonl` | separate | that file (append, mode 0600) |

The output is chosen at build time (`dynlog build -output=`), at start-up (`DYNLOG_OUTPUT`), or while running (`POST /v1/output`, `dl output`); each later choice overrides the earlier one.

> [!WARNING]
> **Prefer `separate` where something else reads your service's output.** DynLog itself never blocks, but a shared stream has one reader. If it falls behind, the pipe fills, and then your application's own log writes block. In testing, with stderr piped to a slow reader, a service fell from about 15,000 to 57 requests/s. In shared mode DynLog backs off (it pauses for a second after a flush slower than 50 ms), but it can't fix a reader that is slow for every line. In Kubernetes, the container runtime reads stderr quickly, so stderr is fine there.

`main.main` gets a deferred `Flush()`, so short-lived programs write their last events before exiting. `Flush` waits at most 2 seconds; `os.Exit` and `log.Fatal` skip deferred calls.

## What it costs

| Situation | Cost |
|---|---|
| Function with no active probe | one atomic load per call (about 0.4 ns) |
| Inactive probe inside a function with an active probe | an inlined slice index and compare, no call |
| Active probe over its rate limit, or a full queue | a few atomic loads; nothing evaluated or encoded |
| Active probe within its limit | the selected variables are encoded once (about 320 ns for a typical struct) |
| Binary size | +0.6% stripped for one area with `-include`; +34.5% with every function instrumented |

Measured on a real Gin + GORM + Postgres service with all 9,588 probes switched on: about 15,500 requests/s, the same as a normal build, because rate limits keep the output bounded. These numbers come from one machine and one service, not a guarantee. See [Benchmarks](benchmarks.html) for a side-by-side latency test with a video, and to measure your own.

## Repository layout

```text
cmd/dynlog/          CLI: dynlog build and dynlog test (package discovery, overlay, manifest, build ID)
compiler/            the instrumenter: AST rewrite, probe placement, owned-map analysis
runtime/             imported by instrumented code
  runtime.go         gates, probe registry, TTLs, start-up configuration
  capture.go         On / Begin / Add / Emit, rate limiters, clock
  encode.go          single-pass JSON encoder, safe map reading
  output.go          output modes, batching writer, backoff, Flush
  control.go         control API: TLS, users and roles, approvals, audit log
  source.go          centralised probe list: read, poll, reconcile
scripts/dl           operator helper (bash + jq + curl)
scripts/smoke.sh     end-to-end test
examples/            sample programs
docs/                README diagram and this site
```
''')

page("dl.html", "The dl helper", "Using DynLog", r'''
# The dl helper

`dl` wraps the manifest, the control API and the shared probe list, so you work with `file:line` instead of probe IDs. It's a bash script that needs `jq` and `curl`. Run it from your service's directory; `dl` with no arguments prints help.

## Finding probe lines: dl where

| Command | Shows |
|---|---|
| `dl where` | instrumented files |
| `dl where <folder>` | functions under a folder, with their probe line ranges |
| `dl where <file>` | every probe line in the file, with the variables in scope |
| `dl where <file>:<line>` | the probe at (or after) that line |
| `dl where <function-regex>` | probe lines of matching functions |

```text
$ dl where services/auth.go
services/auth.go:68   (*AuthService).SignIn   ctx, email, password, s
services/auth.go:71   (*AuthService).SignIn   ctx, email, password, s, user, err
services/auth.go:74   (*AuthService).SignIn   ctx, email, password, s, tags (owned), user, err
```

`(owned)` marks a map the compiler proved is local to the function, so its contents are captured in full. See [maps](capturing.html#maps-are-read-safely).

If a line has no probe (a blank line, a closing brace), `dl` uses the next probe in the file and tells you.

## Switching probes on and off

```bash
dl on <file>:<line> [var1,var2,...] [rate] [--ttl 15m] [--fleet]
dl off <file>:<line> [--fleet]
dl off-all [--fleet]
```

| Part | Meaning |
|---|---|
| `var1,var2` | variables to capture. They must be in scope at that line; `dl` checks against the manifest. Leave it out to capture everything (you'll get a warning) |
| `name!` | read every map inside that variable without protection. Only for values no other goroutine writes; see [maps](capturing.html#maps-are-read-safely) |
| `rate` | maximum events per second for this line (default 100) |
| `--ttl 15m` | switch it off automatically after that long (`30s`, `15m`, `2h`, `1h30m`) |
| `--fleet` | change the [shared probe list](fleet.html) instead of calling servers, which reaches every copy of the service, including ones started later |

```text
$ dl on services/auth.go:71 user,err --ttl 15m
ON  services/auth.go:71  (*AuthService).SignIn  capturing: user,err  rate: default  ttl: 15m
  ok        http://127.0.0.1:6069
```

## Seeing what's on: dl active

```text
$ dl active
pod-1  events written: 143  dropped (queue full): 0  rate-limit hits: 0
  services/auth.go:71  (*AuthService).SignIn  user,err  100/s  expires in 14m12s  otto
```

Each line shows the location, the captured variables, the rate, the time left and who switched it on. `dl active --fleet` shows the shared probe list instead.

## Reading events: dl tail and dl pretty

`dl tail` asks the running service which file it writes to, and follows it pretty-printed:

```text
$ dl tail
following /srv/api/bin/dynlog-events.jsonl
▶ services/auth.go:71 (*AuthService).SignIn  2026-12-25T10:15:42Z  @pod-1
{"user":{"ID":42,"Email":"you@example.com"},"err":null}
```

If events go to stderr (shared mode), pipe the service's output through `dl pretty` instead. It passes your application's own lines through unchanged and formats DynLog's:

```bash
./bin/server-dynlog 2>&1 | dl pretty
```

## Changing the output: dl output

```bash
dl output                    # where events go now
dl output separate           # switch to ./dynlog-events.jsonl, without restarting
dl output stderr
```

Through the control API, files are allowed only inside the service's `DYNLOG_OUTPUT_DIR`. See [Security](security.html#output-destinations).

## Approvals

When a service requires approval (`DYNLOG_REQUIRE_APPROVAL=true`), `dl on` answers `pending`, and a second admin decides:

| Command | Does |
|---|---|
| `dl pending` | lists requests waiting for approval |
| `dl approve <file>:<line>` | approves (must be an admin other than the requester) |
| `dl reject <file>:<line>` | rejects |

## Talking to several servers

`DYNLOG_URL` accepts a comma-separated list. Every command runs on each server and prints one line per server:

```text
$ DYNLOG_URL=https://10.0.1.12:6069,https://10.0.1.13:6069 dl on services/auth.go:71 user --ttl 15m
ON  services/auth.go:71  (*AuthService).SignIn  capturing: user  rate: default  ttl: 15m
  ok        https://10.0.1.12:6069
  FAILED    https://10.0.1.13:6069  HTTP 404: probe 1597… is not in this binary (instance api-old-x2k): …
```

This reaches the servers running now. To include servers started later, use `--fleet`; see [Many servers and AWS](fleet.html).

## Building: dl build

```bash
dl build [--output <mode>] <service-dir> [go-package] [include-regex]
```

Builds `<service-dir>/bin/<package-name>-dynlog` and its manifest using your local DynLog checkout and a temporary `go.work`, so the service's `go.mod` isn't touched. Events default to `<service-dir>/bin/dynlog-events.jsonl`.

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `DYNLOG_MANIFEST` | newest `./bin/*.dynlog.json` | the manifest to use |
| `DYNLOG_URL` | `http://127.0.0.1:6069` | control API address; comma-separated for several servers |
| `DYNLOG_TOKEN` | unset | bearer token |
| `DYNLOG_CACERT` | unset | CA certificate to verify an `https://` control API |
| `DYNLOG_CERT`, `DYNLOG_KEY` | unset | client certificate and key, for mutual TLS |
| `DYNLOG_EVENTS` | `./bin/dynlog-events.jsonl` | event file for `dl tail` when the service can't be asked |
| `DYNLOG_FLEET` | unset | the shared probe list for `--fleet`: `configmap:<namespace>/<name>`, `s3://<bucket>/<key>` or a file path |
''')

page("capturing.html", "What gets captured", "Using DynLog", r'''
# What gets captured

## Where probes are

- **Before each statement.** A probe sits immediately before a supported statement: an assignment, a call, an `if`, a `return`. You can't probe inside an expression.
- **It sees the state before its statement.** A probe on `user, err := findUser(email)` sees `email` but not `user`. Use the next line to see the result.
- **Variables in scope.** Parameters, named results, the receiver, and locals declared above the probe in the same or an enclosing block, including `if`, `for`, `switch` and `select` variables.

```go
user, err := findUser(email)   // line 10: probe runs BEFORE this → no user, no err yet
if err != nil {                // line 11: probe here → user and err are set
```

**Not instrumented:**

- closures and function literals, including inline handlers like `r.GET("/x", func(c *gin.Context) {…})` (planned for [v2](roadmap.html));
- `init` functions;
- functions with `//go:linkname`, `//go:nosplit`, `//go:systemstack` or `//go:wasmexport`;
- cgo files;
- code outside your own module: the standard library and third-party modules (opt-in planned for v2).

## What the encoder reads

| Value | Shown as |
|---|---|
| numbers, booleans, strings | as they are (strings cut at 512 characters) |
| structs | exported fields only. Unexported fields are skipped |
| pointers | followed (cycles become `"<cycle>"`) |
| slices, arrays | up to 32 elements |
| maps | contents only when DynLog knows reading is safe; otherwise their size. See below |
| `time.Time`, `time.Duration` | readable strings |
| `error` | its `Error()` text (or its type name while DynLog holds one of your locks) |
| `context.Context` | `"<context>"` |
| channels, functions, `sync`, `sync/atomic`, `reflect`, `unsafe` types | placeholders |
| `sync.Map` | its contents (Go 1.24 and newer) |

Limits per event: depth 5, 32 elements per collection, 2,048 nodes, 16 KB per value, 64 KB per event, 64 variables. A variable that would push the event past its size limit is left out.

> [!WARNING]
> **Exported fields are captured as they are.** A `Password` or `Token` field on a struct ends up in the event, and capturing with no variable list includes every parameter. DynLog has no redaction yet: always name the variables you want, and don't probe authentication or payment code with real user data.

## Maps are read safely

If one goroutine reads a Go map while another writes it, the Go runtime stops the whole process (`fatal error: concurrent map iteration and map write`), and `recover()` can't catch it. DynLog doesn't take your application's locks, so it reads a map's contents only when it knows that's safe:

| Case | Example | Event shows |
|---|---|---|
| **Default** | a parameter `params map[string]string`, a map in a struct with no mutex | `{"$map": 2}`: the size only, which is always safe to read |
| **Owned** (decided at build time) | `tags := map[string]int{}`, then only `tags[k] = v`, `len(tags)`, `range tags` | full contents. The manifest and `dl where` mark it `owned` |
| **Guarded**: a field of a struct that has a `sync.Mutex` or `sync.RWMutex`, reached through a pointer | `s *Service{mu sync.Mutex; Sessions map[...]}` | DynLog calls `TryLock()` (or `TryRLock()`), which never waits. Free: full contents, then it unlocks. Busy: `{"$map": 1200, "locked": true}`, and the struct's other strings and slices become their lengths |
| **`sync.Map`** | `var cache sync.Map` | full contents (Go 1.24+) |
| **You vouch for it** | `dl on auth.go:12 params!` | full contents, including maps nested inside. If you're wrong, the process can crash |

**When is a local map "owned"?** It's declared once in the function, created there (`make`, a literal, or `var m map[K]V`), and only used through element access, `len`, `delete`, `clear`, `range`, comparisons or `return`. Passing it to a function, assigning it, storing it in a struct, taking its address or using it in a closure all make it not owned.

**Why never wait for a lock?** A probe often sits inside the locked section (`s.mu.Lock(); …probe…`). Go mutexes can't be locked twice by the same goroutine, so waiting would hang that request forever. With `TryLock`, a busy lock just means a summary for that event. Inside a locked section, `s!` is safe: no one else can write while this goroutine holds the lock.

**When a map shows only its size:**

| Situation | Fix |
|---|---|
| it's a parameter | `name!` if you know it's per-request |
| a local map passed to a function, assigned or captured by a closure | `name!`, or probe inside the function it was passed to |
| a map returned by a function call | `name!` |
| a map inside an owned map | `outer!` |
| a map field of a struct with no mutex | `name!` |
| the struct's lock is held right now (always the case inside its locked section) | `name!` inside the section; otherwise the next event usually gets the lock |
| the guarding mutex is elsewhere (package-level, or in a parent struct) | `name!` on a line that holds that lock |
| the struct was captured by value, so its mutex is a copy | capture a pointer, or `name!` |
| a `sync.Map` on Go 1.23 | build with Go 1.24+ |

## The event format

One JSON object per line:

```json
{"type":"dynlog_event","time":"2026-12-25T10:15:42.123456Z","probe_id":15977944886733033697,"instance":"api-7d9f-x2k","fields":{"user":{"ID":42,"Email":"you@example.com","Tags":{"$map":3}},"err":null}}
```

| Field | Meaning |
|---|---|
| `type` | always `dynlog_event`, so you can filter events out of mixed logs |
| `time` | UTC, RFC 3339 with nanoseconds |
| `probe_id` | look it up in the manifest for file, line and function (`dl tail` does this) |
| `instance` | `DYNLOG_INSTANCE`, or the host name (the pod name in Kubernetes) |
| `fields` | the captured variables |

Placeholders you may see: `"<cycle>"`, `"<max-depth>"`, `"<max-items>"`, `"<max-bytes>"`, `"<truncated>"`, `"<locked>"`, `"<capture-error>"`, `{"$map": N}`, `{"$len": N, "locked": true}`, `{"$sync_map": true}`.
''')

page("fleet.html", "Many servers and AWS", "Using DynLog", r'''
# Many servers and AWS

A service usually runs as several copies: pods in Kubernetes, ECS tasks, EC2 instances. The copies share an image and configuration, but **each is a separate process with its own probes and its own events**. A request reaches only one copy, so a probe has to be on in all of them, including copies started later by autoscaling, restarts or deploys.

```text
                   ┌──► pod A   ← each copy decides for itself
user requests ──►  ├──► pod B      whether a probe is on
                   └──► pod C
```

DynLog has two ways to reach them all:

| | The centralised probe list | Fan-out |
|---|---|---|
| How | every copy reads one shared list | `dl` calls each copy's control API |
| Copies started later | ✅ read the list at start-up | ❌ |
| Survives restarts | ✅ | ❌ |
| Speed | up to about a minute (Kubernetes ConfigMap), plus the poll interval | instant |
| Inbound port on each copy | none | the control API must be reachable |
| Use it for | "log this everywhere for 30 minutes" | a quick one-off |

## The centralised probe list

Every copy reads one shared list at start-up and again every `DYNLOG_PROBES_POLL` (default `10s`), and switches its probes on and off to match. You change the list once, with `dl … --fleet`.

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

### The list format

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
| `build` | optional. Only binaries with this build ID apply the entry, so during a rolling deploy old and new pods never apply each other's probes |
| `fields`, `rate` | as in `dl on`. `name!` works too |
| `expires_at` | optional absolute time. A copy that starts later runs the probe only for the time left. Without it, the probe stays on while it's listed |
| `location`, `function` | for people reading the list; DynLog ignores them |

`dl on … --fleet` fills all of these in from the manifest for you.

### How the list behaves

- **New copies are covered.** A copy reads the list during start-up, before its first request.
- **The list wins for the probes it lists.** A listed probe that someone switches off through the API comes back on at the next read. To stop it everywhere, remove it from the list.
- **Probes switched on through the API that aren't in the list are left alone.**
- **A missing or broken list changes nothing.** The copy keeps its current probes, logs the error once, and shows it in `/health` under `probe_list`.
- **Every change is audited.** Each copy writes `probe_on` and `probe_off` with `"who":"probe list"`.
- **Pods only read the list.** The API never writes to it, and pods have no permission to change it. Only `dl --fleet` (or whoever edits the list) changes it.

## On AWS EKS: a ConfigMap

A ConfigMap isn't a pod or a service: it's a small piece of data stored in the cluster's own database (etcd), which AWS runs for you on EKS. The **kubelet**, Kubernetes' agent that already runs on every node, copies it into each pod as a file and keeps that file up to date. Nothing new runs in your cluster.

```text
EKS control plane (run by AWS)          EC2 worker nodes
  API server ── etcd                      kubelet ──writes file──► pod A: /etc/dynlog/probes.json
                 └─ ConfigMap  ──watch──► kubelet ──writes file──► pod B: /etc/dynlog/probes.json
                    "dynlog-probes"                                  │
                                                     DynLog re-reads it every 10s
```

### Step 1: connect kubectl

```bash
aws eks update-kubeconfig --region ap-south-1 --name my-cluster
kubectl get pods -n prod
```

### Step 2: allow the right people to edit the list

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: { name: dynlog-probes-editor, namespace: prod }
rules:
  - apiGroups: [""]
    resources: [configmaps]
    resourceNames: [dynlog-probes]
    verbs: [get, update, patch]
  - apiGroups: [""]
    resources: [configmaps]
    verbs: [create]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: { name: dynlog-probes-editors, namespace: prod }
subjects:
  - { kind: Group, name: dynlog-operators, apiGroup: rbac.authorization.k8s.io }
roleRef: { kind: Role, name: dynlog-probes-editor, apiGroup: rbac.authorization.k8s.io }
```

Link your developers' IAM role to that group with an EKS access entry (or the older `aws-auth` ConfigMap):

```bash
aws eks create-access-entry --cluster-name my-cluster \
  --principal-arn arn:aws:iam::123456789012:role/Developers \
  --kubernetes-groups dynlog-operators
```

### Step 3: mount the list in your Deployment

```yaml
spec:
  containers:
    - name: api
      image: …/api:1.4.2-dynlog                 # built with dynlog build
      env:
        - { name: DYNLOG_PROBES_SOURCE, value: /etc/dynlog/probes.json }
        - { name: DYNLOG_INSTANCE, valueFrom: { fieldRef: { fieldPath: metadata.name } } }
      volumeMounts:
        - { name: dynlog, mountPath: /etc/dynlog }       # a directory: NOT subPath
  volumes:
    - name: dynlog
      configMap: { name: dynlog-probes, optional: true } # pods start before the first dl --fleet
```

> [!WARNING]
> Mount the ConfigMap as a directory. Kubernetes never updates `subPath` mounts or environment variables taken from a ConfigMap, so pods would never see changes.

### Step 4: keep the manifest of each image

`dl` needs the manifest from the same `dynlog build` as the running image. Have CI upload it next to the image tag (for example `s3://builds/api/1.4.2/api.dynlog.json`), or copy it into the image and fetch it with `kubectl cp`.

### Step 5: switch probes on and off

```bash
export DYNLOG_FLEET=configmap:prod/dynlog-probes DYNLOG_MANIFEST=./api.dynlog.json
dl on services/auth.go:71 user,email --ttl 30m --fleet   # every pod, now and future
dl active --fleet                                         # what the list says
dl off services/auth.go:71 --fleet
dl off-all --fleet
```

`dl` reads the ConfigMap, adds or removes your entry, and writes it back with `kubectl apply`. The first write creates the ConfigMap. You can also edit it directly with `kubectl edit configmap dynlog-probes -n prod`, or keep it in Git and let Argo CD or Flux apply it (then pick one way per environment: Argo CD with self-heal reverts direct edits).

### Step 6: check that it arrived

```bash
kubectl get configmap dynlog-probes -n prod -o jsonpath='{.data.probes\.json}'   # stored (immediately)
kubectl exec -n prod deploy/api -- cat /etc/dynlog/probes.json                     # in a pod (within about a minute)
kubectl port-forward -n prod deploy/api 6069:6069 &                                # needs DYNLOG_ADDR=127.0.0.1:6069
curl -s localhost:6069/health | jq .probe_list                                     # applied (within the poll interval)
```

| Step | Typical time |
|---|---|
| `dl … --fleet` → stored in etcd | under a second |
| etcd → kubelet → file in every pod | seconds, up to about 1–2 minutes |
| DynLog notices | up to the poll interval (10s) |

> [!NOTE]
> Two people editing the list at the same moment: the last write wins. Run `dl active --fleet` afterwards to check. With EKS control-plane audit logging on, every ConfigMap change is recorded in CloudWatch with the editor's IAM identity.

## On ECS or EC2

There's no kubelet, so something else delivers the list:

- **AWS AppConfig:** run the AppConfig Agent as a sidecar and point DynLog at it: `DYNLOG_PROBES_SOURCE=http://localhost:2772/applications/<app>/environments/<env>/configurations/<profile>`. Publish the list as a new AppConfig version.
- **S3:** `DYNLOG_FLEET=s3://bucket/dynlog/probes.json` for `dl` (it uses the `aws` CLI), and give each copy a URL it can read.
- **Your own HTTPS endpoint:** set `DYNLOG_PROBES_SOURCE_TOKEN` to send `Authorization: Bearer <token>`.

DynLog reads files and plain HTTP itself, so it needs no AWS SDK.

## Fan-out to the copies running now

For a one-off, send each command to every copy's control API:

```bash
export DYNLOG_URL=https://10.0.1.12:6069,https://10.0.1.13:6069
export DYNLOG_CACERT=ca.pem DYNLOG_CERT=me.pem DYNLOG_KEY=me.key
dl on services/auth.go:71 user,email --ttl 15m
```

On EKS you can also keep the control API on loopback and reach each pod with `kubectl port-forward`. Access is then controlled by your IAM role and the `pods/portforward` permission, and the API is never on the network:

```bash
for p in $(kubectl get pods -n prod -l app=api -o name); do
  port=$((port + 1)); kubectl port-forward -n prod "$p" "$((16000 + port)):6069" >/dev/null &
  urls+="http://127.0.0.1:$((16000 + port)),"
done
sleep 2; DYNLOG_URL="${urls%,}" dl on services/auth.go:71 user --ttl 15m
```

A `404 probe … is not in this binary` from one copy usually means it still runs an older build. `GET /health` shows each copy's `build_id`.

## Collecting events

Every event carries `instance`, so all copies can be searched together.

- **Shared mode:** events go to stderr, which your log pipeline already ships (Fluent Bit or Container Insights → CloudWatch Logs).
- **Separate mode:** point the shipper at the event file.

```text
fields @timestamp, instance, fields.user.ID
| filter type = "dynlog_event" and probe_id = 15977944886733033697
| sort @timestamp desc
```
''')

page("api.html", "Control API", "Operating", r'''
# Control API

Each instrumented process can serve a small HTTP API to switch probes on and off. It starts only when `DYNLOG_ADDR` is set, for example `DYNLOG_ADDR=127.0.0.1:6069`. Who may call it is covered in [Security](security.html).

## Endpoints

| Method and path | Role | Does |
|---|---|---|
| `GET /health` | viewer | counters, output, instance, build and probe-list status |
| `GET /v1/probes` | viewer | the same, plus active probes and pending requests |
| `POST /v1/probes` | operator | switch a probe on or off |
| `GET /v1/approvals` | viewer | requests waiting for approval |
| `POST /v1/approvals` | admin | approve or reject a request |
| `GET /v1/output` | viewer | current event destination |
| `POST /v1/output` | admin | switch the event destination |

Requests and responses are JSON. Request bodies are limited to 4 KB, unknown fields are rejected, and each request times out after 5 seconds.

## Switching a probe on

```bash
curl -X POST http://127.0.0.1:6069/v1/probes -H 'Content-Type: application/json' \
  -d '{"id":15977944886733033697,"enabled":true,"fields":["user","err"],"rate":50,"ttl":"15m"}'
```

| Field | Required | Meaning |
|---|---|---|
| `id` | yes | probe ID from the manifest |
| `enabled` | yes | `true` to switch on |
| `fields` | no | variables to capture. Leave it out for every variable. A trailing `!` reads that variable's maps in full |
| `rate` | no | events per second (default `DYNLOG_RATE`, 100) |
| `ttl` | no | Go duration (`30s`, `15m`, `2h`). Without it, `DYNLOG_DEFAULT_TTL` applies, or no expiry |

| Response | Meaning |
|---|---|
| `204 No Content` | switched on |
| `202 Accepted` | waiting for approval (with `DYNLOG_REQUIRE_APPROVAL`) |
| `400` | invalid request (the body explains) |
| `401`, `403` | not authenticated, or the role isn't enough |
| `404` | the probe isn't in this binary, usually a manifest from another build |

## Switching a probe off

```bash
curl -X POST http://127.0.0.1:6069/v1/probes -d '{"id":15977944886733033697,"enabled":false}'
```

Switching off never needs approval, and it drops any pending request for that probe.

## Listing probes

```bash
curl -s http://127.0.0.1:6069/v1/probes | jq
```

```json
{
  "status": "ok", "instance": "pod-1", "build_id": "5fc0bd4f6ef1",
  "events_written": 143, "dropped_events": 0, "dropped_backoff": 0, "rate_limited": 0,
  "output": "/srv/api/events.jsonl", "output_mode": "separate",
  "probe_rate": 100, "global_rate": 2000,
  "active": [
    {"id": 15977944886733033697, "fields": ["err", "user"], "all_fields": false, "rate": 50,
     "since": "2026-12-25T10:00:00Z", "by": "otto (approved by bob)",
     "expires_at": "2026-12-25T10:15:00Z", "expires_in": "14m12s"}
  ],
  "pending": [], "require_approval": false
}
```

## Approvals

```bash
curl -X POST https://pod-1:6069/v1/approvals -d '{"id":15977944886733033697,"approve":true}'
```

The approver must be an admin other than the requester. Requests expire after 15 minutes.

## Event output

```bash
curl -s http://127.0.0.1:6069/v1/output
curl -X POST http://127.0.0.1:6069/v1/output -d '{"output":"separate"}'
```

Allowed values through the API: `stderr`, `stdout`, `separate`, or a file inside `DYNLOG_OUTPUT_DIR`. Events already queued go to the old destination first.

## Health fields

| Field | Meaning |
|---|---|
| `instance` | this copy's name |
| `build_id` | the build ID compiled in by `dynlog build`; matches the manifest's `build_id` |
| `build` | Go version, module, version and VCS revision from the binary |
| `events_written` | events written so far |
| `dropped_events` | events dropped because the queue was full |
| `dropped_backoff` | events skipped while backing off a slow shared stream |
| `rate_limited` | times a probe or the global budget filled up for a second |
| `probe_rate`, `global_rate` | default per-probe rate and global rate |
| `output`, `output_mode` | event destination, `shared` or `separate` |
| `probe_list` | when `DYNLOG_PROBES_SOURCE` is set: `source`, `poll`, `probes` (entries for this build), `last_read`, `error` |
''')

page("security.html", "Security", "Operating", r'''
# Security

The control API can switch on capture of any variable, and the probe list can do that in every copy of your service, so who may change them matters.

## Access modes

| Setup | Settings | Who is the caller | Beyond loopback? |
|---|---|---|---|
| **Local, open** (default) | `DYNLOG_ADDR=127.0.0.1:6069` | everyone on the machine is `local`, an admin | no |
| **One shared token** | `+ DYNLOG_TOKEN=…` | `token`, an admin | only with TLS |
| **Named users** | `+ DYNLOG_USERS_FILE=/etc/dynlog/users` | the user whose token matches | only with TLS |
| **Mutual TLS** | `+ DYNLOG_TLS_CERT`, `DYNLOG_TLS_KEY`, `DYNLOG_TLS_CLIENT_CA` | the client certificate's common name | yes |

A non-loopback address (for example `DYNLOG_ADDR=0.0.0.0:6069`) requires TLS **and** authentication. Otherwise the control API refuses to start and logs why.

## TLS and mutual TLS

```bash
DYNLOG_ADDR=0.0.0.0:6069 \
DYNLOG_TLS_CERT=/etc/dynlog/server.pem DYNLOG_TLS_KEY=/etc/dynlog/server.key \
DYNLOG_TLS_CLIENT_CA=/etc/dynlog/clients-ca.pem \
DYNLOG_USERS_FILE=/etc/dynlog/users \
./bin/api
```

- `DYNLOG_TLS_CERT` and `DYNLOG_TLS_KEY` serve HTTPS (TLS 1.2 or newer).
- `DYNLOG_TLS_CLIENT_CA` makes every client present a certificate signed by that CA. The certificate's common name is the caller's identity.
- With mutual TLS and no users file, every certificate the CA signed is an admin.

From `dl`:

```bash
export DYNLOG_URL=https://10.0.1.12:6069 DYNLOG_CACERT=ca.pem DYNLOG_CERT=me.pem DYNLOG_KEY=me.key
dl active
```

## Users and roles

```text
# /etc/dynlog/users: name role [token]
otto    operator  9f8c2e…
ada     admin     41be7a…
bob     admin                # no token: can only sign in with a client certificate named "bob"
```

| Role | Can |
|---|---|
| `viewer` | read: health, probes, approvals, output |
| `operator` | also switch probes on and off |
| `admin` | also change the output and approve requests |

Tokens are compared in constant time. Keep the users file readable only by the service's user; tokens are stored as they are, not hashed.

## Approval

With `DYNLOG_REQUIRE_APPROVAL=true`, switching a probe on becomes a request (`202`). It takes effect only when an admin other than the requester approves it:

```text
$ dl on main.go:14 order,total --ttl 3s          # otto, operator
  pending   http://127.0.0.1:6071  (waiting for approval: a second admin runs 'dl approve')
$ dl approve main.go:14                           # bob, admin
  ok        http://127.0.0.1:6071
```

- Unapproved requests expire after 15 minutes.
- Switching off never needs approval.
- DynLog refuses to start the API with approval on unless it can tell people apart: a users file with at least two users, or mutual TLS.

## Audit log

Every change, and every refused request, is written as one JSON line to `DYNLOG_AUDIT` (stderr by default, or a file). It's written synchronously and never dropped.

```json
{"type":"dynlog_audit","time":"2026-12-25T10:00:01Z","instance":"pod-1","action":"probe_approved","who":"bob","role":"admin","remote":"10.0.3.7:51122","probe_id":1827156547057047225,"requested_by":"otto","fields":["order","total"],"ttl":"3s"}
```

| Action | When |
|---|---|
| `probe_on`, `probe_off` | a probe switched on or off (through the API or the probe list) |
| `probe_requested`, `probe_approved`, `probe_rejected` | the approval flow |
| `probe_expired` | a TTL ran out |
| `output` | the event destination changed |
| `denied` | a refused request: not authenticated, wrong role, own approval, or a disallowed output |

## TTLs

- `dl on … --ttl 15m` (or `"ttl":"15m"`) switches a probe off after 15 minutes.
- `DYNLOG_DEFAULT_TTL=30m` gives every probe without its own TTL a default. Probes from the centralised list use their `expires_at` instead.
- Without either, a probe stays on until it's switched off or the process restarts.

## Output destinations

Through the API, events can go to `stderr`, `stdout`, `separate`, or a file **inside `DYNLOG_OUTPUT_DIR`**. Paths that leave the directory, including through symlinks, are refused. Without `DYNLOG_OUTPUT_DIR`, the API can't name files at all. Start-up settings (`DYNLOG_OUTPUT`, `-output`) aren't limited, because they come from whoever deploys the service.

## The centralised probe list

Anyone who can edit the list can switch on capture in every copy. Protect it where it lives: Kubernetes permissions on the ConfigMap (mapped from IAM on EKS), IAM on the S3 object or AppConfig profile. The list has no approval step of its own; if you need one, keep it in Git and change it through pull requests.

## Recommended setups

| Environment | Recommendation |
|---|---|
| your laptop | the default: loopback, open |
| a shared host | named users, `DYNLOG_DEFAULT_TTL`, an audit file |
| Kubernetes | loopback API plus `kubectl port-forward` (IAM decides access), or the centralised probe list; `DYNLOG_DEFAULT_TTL` |
| across a network | mutual TLS with short-lived client certificates, named users, approval for production |
''')

page("reference.html", "Reference", "Reference", r'''
# Reference

## dynlog build

```bash
dynlog build [flags] <single-go-package>
```

| Flag | Meaning |
|---|---|
| `-o <path>` | output binary (default `./dynlog-app`). The manifest goes next to it as `<path>.dynlog.json` |
| `-manifest <path>` | write the manifest somewhere else |
| `-include <regex>` | instrument only functions whose names match (default: all) |
| `-output <value>` | default event destination compiled into the binary: `stderr`, `stdout`, `separate` or a file path |
| `-ldflags`, `-trimpath`, `-tags` | passed to `go build` |
| `-runtime-import <path>` | runtime import path (default `github.com/Sar-thak-3/Dynlog/runtime`) |

## dynlog test

```bash
dynlog test [-include <regex>] [-tags …] [-manifest …] -- <go test flags> <single-go-package>
```

Runs `go test` against instrumented source, for example to benchmark the overhead.

## Environment variables

Read by the instrumented binary at start-up.

| Variable | Default | Meaning |
|---|---|---|
| `DYNLOG_ADDR` | unset: no control API | control API address. Non-loopback needs TLS and authentication |
| `DYNLOG_TOKEN` | unset | one shared bearer token (identity `token`, role admin) |
| `DYNLOG_USERS_FILE` | unset | named users: `name role [token]` per line |
| `DYNLOG_TLS_CERT`, `DYNLOG_TLS_KEY` | unset | serve the control API over HTTPS |
| `DYNLOG_TLS_CLIENT_CA` | unset | require client certificates signed by this CA |
| `DYNLOG_REQUIRE_APPROVAL` | `false` | probe activations wait for a second admin |
| `DYNLOG_AUDIT` | `stderr` | where audit records go: `stderr`, `stdout` or a file |
| `DYNLOG_OUTPUT` | build default, else `stderr` | event destination |
| `DYNLOG_OUTPUT_DIR` | unset | the only directory the API may send event files to |
| `DYNLOG_RATE` | `100` | default events per second for each probe |
| `DYNLOG_GLOBAL_RATE` | `2000` | events per second across all probes |
| `DYNLOG_DEFAULT_TTL` | unset: no expiry | TTL for probes switched on without one |
| `DYNLOG_PROBES` | unset | comma-separated probe IDs to switch on at start-up, capturing everything |
| `DYNLOG_PROBES_SOURCE` | unset | the centralised probe list: a file path or an `http(s)://` URL |
| `DYNLOG_PROBES_POLL` | `10s` | how often to re-read the list (at least `1s`) |
| `DYNLOG_PROBES_SOURCE_TOKEN` | unset | bearer token sent when the list is a URL |
| `DYNLOG_INSTANCE` | host name | this copy's name, in every event and audit record |

## Manifest format

`dynlog build` writes `<binary>.dynlog.json`:

```json
{
  "schema_version": 1,
  "generator": "dynlog-mvp",
  "build_id": "5fc0bd4f6ef1",
  "package": "example.com/api/cmd/api",
  "packages": ["example.com/api/cmd/api", "example.com/api/services"],
  "build_mode": "statement-boundary",
  "probes": [
    {"id": 15977944886733033697, "function": "(*AuthService).SignIn",
     "file": "services/auth.go", "line": 71, "column": 2, "boundary": "before_statement",
     "variables": [{"name": "email", "type": "string"}, {"name": "tags", "type": "map[string]int", "owned": true}]}
  ]
}
```

Type names are best effort: each file is type-checked on its own, so some types may be missing or shown as `invalid type`.

## Formats

| Format | Where documented |
|---|---|
| events | [The event format](capturing.html#the-event-format) |
| audit records | [Audit log](security.html#audit-log) |
| the centralised probe list | [The list format](fleet.html#the-list-format) |
| health and probe listings | [Control API](api.html#health-fields) |
| users file | [Users and roles](security.html#users-and-roles) |

## Limits and timings

| Limit | Value |
|---|---|
| event queue | 1,024 events (full: dropped and counted) |
| per event | 64 KB, 64 variables, 2,048 nodes |
| per value | 16 KB, depth 5, 32 elements per collection, 512 characters per string |
| writer buffer | 64 KB; shared-mode backoff pauses 1 s after a flush slower than 50 ms |
| `Flush()` at exit | waits at most 2 s |
| control API | 4 KB request bodies, 5 s timeout |
| approval requests | expire after 15 minutes |
| probe list | 1 MiB; first read during start-up (2 s timeout for URLs), then every poll (5 s timeout) |

## Benchmarks

**On your own service:** see [Benchmarks](benchmarks.html#run-it-on-your-service). The tools in `bench/` run a normal and a DynLog build side by side, record the live latency dashboard to MP4, and render every metric as an image.

**Tests and microbenchmarks:**

```bash
go test ./... && go test -race ./... && go vet ./...
bash ./scripts/smoke.sh          # end to end; needs curl and jq
bash ./scripts/benchmark.sh      # plain vs. instrumented builds of examples/payment
go test -bench . ./runtime       # each cost level, from an inactive probe to a full capture
```

To compare by hand with `benchstat`:

```bash
go test -run '^$' -bench '^BenchmarkProcessPayment$' -benchmem -count=10 ./examples/payment > baseline.txt
go run ./cmd/dynlog test -include '^ProcessPayment$' -- -run '^$' -bench '^BenchmarkProcessPayment$' -benchmem -count=10 ./examples/payment > selective.txt 2>&1
benchstat baseline.txt selective.txt
```

Microbenchmarks aren't enough to validate a service: run it under representative concurrent load and compare throughput and p50/p95/p99 latency.
''')

page("benchmarks.html", "Benchmarks", "Reference", r'''
# Benchmarks

A normal build and a DynLog build of the same real service ran **side by side, at the same time**, each receiving the same 1,000 requests per second. The DynLog build had every function instrumented (9,588 probes compiled in), the worst case for the cost when probes are off.

| | |
|---|---|
| Service | collegefest-crm-backend: Gin, GORM, PostgreSQL |
| Request | `GET /api/v1/events`: JWT session check, two queries, an 8.2 KB JSON response (20 events) |
| Machine | Apple M4, 10 cores, 16 GB, macOS; Go 1.26.0; local PostgreSQL |
| Load | 1,000 requests/s to each build at a fixed rate; latency measured from each request's scheduled send time |
| Requests | 450,000 in total, 0 errors |

## The recording

Real time, 3 minutes 44 seconds. Blue is the normal build, orange the DynLog build. The bar at the top shows the phase; the log on the right shows the command that started it.

<video controls preload="metadata" poster="benchmarks/poster.jpg" src="benchmarks/latency-live.mp4" style="width:100%;border:1px solid var(--border);border-radius:8px"></video>

## Results

| Phase (60 s / 60 s / 45 s) | p50 | p99 | CPU | Memory |
|---|---|---|---|---|
| **All probes off** | 0.473 → 0.473 ms (+0.0%) | 1.367 → 1.373 ms (+0.4%) | 48.7% → 48.7% | 72 → 71 MB |
| **One probe on, capturing every request** (60,000 events of 8.7 KB) | 0.469 → 0.493 ms (+24 µs) | 1.465 → 1.468 ms (+0.2%) | 49.1% → 52.8% | 74 → 74 MB |
| **All 9,588 probes on** (stress test) | 0.472 → 0.474 ms (+0.4%) | 2.175 → 6.240 ms (+187%) | 49.1% → 56.4% | 71 → 77 MB |

- **Probes off, the state a service spends almost all its time in, costs nothing measurable.**
- **One probe capturing every request** adds about 24 µs per request and 37 µs of CPU per captured 8.7 KB event. At the default rate limit (100 events/s), that's under 0.4% of one core.
- **Every probe on at once** is a stress test, not a way to use DynLog: every function on the request path takes its instrumented copy and the output runs at the global limit of 2,000 events/s. The median stays the same, the tail grows, and nothing fails.
- After the stress phase, both builds return to identical latency. The DynLog process keeps about 10 MB more memory for a while, as Go returns freed memory to the OS slowly.

<figure><a href="benchmarks/metrics.png"><img src="benchmarks/metrics.png" alt="Every metric per phase for the normal and DynLog builds: requests, errors, mean, p50, p75, p90, p95, p99, p99.9, max, CPU and memory; plus binary size and build time"></a><figcaption>Every metric per phase, plus binary size and build time. Click to enlarge.</figcaption></figure>

## Binary size and build time

| Build | Binary | Stripped (`-s -w`) | Probes | Manifest | Build, empty cache | Rebuild, no change |
|---|---|---|---|---|---|---|
| Normal `go build` | 41.4 MB | 28.4 MB | | | 10.1 s | 0.17 s |
| DynLog, one area (`-include 'ListMyEvents\|ListMine'`) | 41.7 MB (+0.6%) | 28.6 MB (+0.6%) | 24 | 22 KB | 11.1 s | 1.10 s |
| DynLog, every function (1,054 functions) | 55.2 MB (+33.2%) | 38.2 MB (+34.5%) | 9,588 | 8.9 MB | 15.2 s | 1.82 s |

Rebuilds take longer because DynLog parses and type-checks your code on every build. The compiled packages themselves are cached as usual.

## How to read it

- **Both builds shared the machine on purpose.** Database pauses and OS scheduling hit both in the same seconds; in the video they show as spikes on both lines at once. The comparison is between the two lines.
- **p99.9 and max** come from those shared pauses, so they vary from run to run. Compare builds on p50 to p99.
- **Absolute numbers depend on the machine.** Compare percentages.

## Run it on your service

The tools live in [bench/](https://github.com/Sar-thak-3/Dynlog/tree/main/bench) and need Go, Node 22+, Python 3, Chrome and ffmpeg. None of them needs extra packages.

| Tool | Does |
|---|---|
| `bench/loadgen` | sends a fixed rate of requests to each build at once, measures latency from each request's scheduled send time, samples CPU and memory, runs a command when each phase starts, and serves the live dashboard on `127.0.0.1:9999` |
| `bench/record.mjs` | records that dashboard to MP4 in real time with headless Chrome and ffmpeg |
| `bench/report.py` | turns the results into `metrics.png`, `report.html` and `README.md` |

**1. Build both binaries from the same source.** A `go.work` file that includes your DynLog checkout means the service's `go.mod` isn't touched:

```bash
cd ~/src/my-service
go build -o /tmp/bench/normal ./cmd/server
printf 'go 1.24\n\nuse (\n\t%s\n\t%s\n)\n' "$PWD" ~/src/dynlog > /tmp/bench/go.work
(cd ~/src/dynlog && go build -o /tmp/bench/dynlog ./cmd/dynlog)
GOWORK=/tmp/bench/go.work /tmp/bench/dynlog build -o /tmp/bench/dynlog-full -output /tmp/bench/events.jsonl ./cmd/server
```

Add `-ldflags='-s -w'` builds for stripped sizes, and an `-include` build for the one-area case.

**2. Start both side by side** with the same settings. The DynLog build reads a probe list file, so a phase can switch every probe on at once:

```bash
echo '{"probes":[]}' > /tmp/bench/probes.json
jq '{probes:[.probes[]|{id}]}' /tmp/bench/dynlog-full.dynlog.json > /tmp/bench/all-probes.json
HTTP_ADDR=127.0.0.1:8081 /tmp/bench/normal > /tmp/bench/normal.log 2>&1 & echo $! > /tmp/bench/normal.pid
HTTP_ADDR=127.0.0.1:8082 DYNLOG_ADDR=127.0.0.1:6070 \
  DYNLOG_PROBES_SOURCE=/tmp/bench/probes.json DYNLOG_PROBES_POLL=1s \
  /tmp/bench/dynlog-full > /tmp/bench/dynlog.log 2>&1 & echo $! > /tmp/bench/dynlog.pid
```

**3. Find a sustainable rate.** Run 10-second tests at rising rates and pick about half the rate where the normal build's p99 starts to climb:

```bash
go run ./bench/loadgen -target normal=http://127.0.0.1:8081 -target dynlog=http://127.0.0.1:8082 \
  -path /api/v1/things -header "Authorization: Bearer $TOKEN" -rate 1000 -warmup 3s -phase 'probe=10s' -out /tmp/bench/probe
jq '.summary[] | {target, p50_ms, p99_ms, errors}' /tmp/bench/probe/results.json
```

**4. Run the phases while recording.** Each `-phase` is `name=duration[=command run when it starts]`:

```bash
DL="cd ~/src/my-service && DYNLOG_URL=http://127.0.0.1:6070 DYNLOG_MANIFEST=/tmp/bench/dynlog-full.dynlog.json ~/src/dynlog/scripts/dl"
go run ./bench/loadgen -start-delay 6s -hold 12s -rate 1000 -warmup 15s \
  -target normal=http://127.0.0.1:8081 -pid normal=$(cat /tmp/bench/normal.pid) \
  -target dynlog=http://127.0.0.1:8082 -pid dynlog=$(cat /tmp/bench/dynlog.pid) \
  -path /api/v1/things -header "Authorization: Bearer $TOKEN" \
  -phase 'probes off=60s' \
  -phase "1 probe on=60s=$DL on internal/things/list.go:42 out 2000" \
  -phase "all probes on=45s=cp /tmp/bench/all-probes.json /tmp/bench/probes.json" \
  -phase "all off again=30s=echo '{\"probes\":[]}' > /tmp/bench/probes.json" \
  -meta 'service=my-service' -meta 'short_normal=normal' -meta 'short_dynlog=dynlog' \
  -out bench/results/my-run &
node bench/record.mjs http://127.0.0.1:9999/ 224 bench/results/my-run/latency-live.mp4
```

| Flag | Meaning |
|---|---|
| `-rate` | requests per second, sent to each target whatever its response times |
| `-warmup` | run first and left out of the results |
| `-pid name=pid` | the process to sample for CPU and memory |
| `-meta key=value` | labels for the dashboard: `label_<target>`, `detail_<target>`, `short_<target>`, and `foot_<name>` for the footer |
| `-start-delay`, `-hold` | time for the recorder to attach, and to keep the final frame on screen |

Set the recording length to start delay + warm-up + every phase + hold. Give the probe a rate above the request rate (`2000` here) so it captures every request: a conservative test.

**5. Render the report.** Add `sizes.json` (binary sizes, probes and build times for each build; see the published run for the format) and `dynlog-health.json` (the output of `curl 127.0.0.1:6070/health`), then:

```bash
python3 bench/report.py bench/results/my-run
```

The output directory then holds `latency-live.mp4`, `metrics.png`, `report.html`, `README.md`, `results.json`, `timeline.json` and `requests.csv.gz` (every request). [bench/README.md](https://github.com/Sar-thak-3/Dynlog/blob/main/bench/README.md) has more detail, and the raw data for the run above is in [bench/results/2026-12-25-collegefest](https://github.com/Sar-thak-3/Dynlog/tree/main/bench/results/2026-12-25-collegefest).
''')

page("limitations.html", "Limitations", "Reference", r'''
# Limitations

DynLog is experimental. This page lists what it can't do yet and what can go wrong. Items marked *planned* are on the [roadmap](roadmap.html).

## Before you use it: the short list

1. **Use `name!` only for values no other goroutine writes.** It turns off map protection, and a wrong `!` can crash the process.
2. **Always name the variables you want.** Without a list, every variable in scope is captured, secrets included.
3. **Keep the control API on localhost, or secure it** with named users or mutual TLS, and set `DYNLOG_DEFAULT_TTL`.
4. **Use `separate` output** wherever something slow reads your service's stdout or stderr.
5. **Use the manifest built with the binary you're running.** Probe IDs change when code moves.

## Process safety

- **Maps are protected by default** (see [maps](capturing.html#maps-are-read-safely)), but the process can still crash if you write `name!` for a map that's shared, or if a struct's mutex doesn't actually guard its map (code writes it without the lock, which is already a data race).
- **Other values can be read while they change.** Strings, slices and struct fields read during a concurrent write may be stale or half-updated. In structs with a mutex, DynLog reads under the lock or reads only single-word values. In structs without one, values are read as they are.
- **Your `Error()` methods run during capture.** Panics are recovered, recursion is prevented, and `Error()` isn't called while DynLog holds one of your locks. One deadlock remains possible: a probe inside a locked section that captures an `error` variable whose `Error()` takes the same lock. Leave `err` out on such lines.
- **`os.Exit` and `log.Fatal` lose the last events**, because they skip deferred calls.

## Data safety

- **No redaction yet.** Unexported struct fields are skipped, but exported ones (`Password`, `Token`) are captured as they are, and capturing with no list includes every parameter.
- **Values are truncated** at the limits in the [Reference](reference.html#limits-and-timings).

## Control API and probe list

- **Open by default on loopback:** anyone on the machine is an admin until you configure users or mutual TLS.
- **Tokens are plain text** in the users file. Mutual TLS keeps no secrets on the server.
- **No certificate revocation:** use short-lived client certificates.
- **The probe list is only as protected as where it lives,** and has no approval step of its own. Changes take up to about a minute (ConfigMap) plus the poll interval to arrive.
- **The list wins** for the probes it lists; remove a probe from the list to stop it everywhere.
- **The audit log is local** to each copy: ship it with your normal logs.
- **No per-user quotas;** the global rate limit caps total output.
- **No conditional probes** (`only when user.ID == 42`), *planned*.

## What can and can't be probed

- **Statement boundaries only:** not inside expressions.
- **A probe sees the state before its statement.**
- **Not instrumented:** closures and inline handlers (*planned*), `init` functions, functions with `//go:linkname`, `//go:nosplit`, `//go:systemstack` or `//go:wasmexport`, cgo files.
- **Only your own module:** not the standard library or third-party modules (opt-in *planned*).
- **One root package per build.** Multi-module workspaces and unusual build systems are lightly tested.
- **New lines need a rebuild:** probes are compiled in.

## Behaviour you might not expect

- **A probe switched on doesn't affect calls already running.** A long-running function, like a worker loop, sees it only on its next call.
- **Stack traces show shifted line numbers** in instrumented functions, because DynLog doesn't emit `//line` directives yet. While probes are active, `_dynlogTraced_…` frames appear too.
- **Type names in the manifest are best effort.**

## Performance and resources

- **Binary size grows:** +34.5% stripped with every function of a real service instrumented, +0.6% for one area. Use `-include`.
- **Compiler optimizations can change.** The gate check and traced copy can affect inlining. Measure under real load.
- **Rate limits refill on whole-second boundaries,** so a probe can emit its full budget at the end of one second and again at the start of the next.
- **Queue memory:** up to about 64 MB in the worst case (1,024 events of 64 KB); typical events are a few hundred bytes.
- **Dropped events are counted, not reported:** check `/health`.

## Output and operations

- **A shared stream couples you to its reader:** a slow reader blocks your application's own logging.
- **The event file is never rotated.** External `logrotate` must use `copytruncate`.

## Build and tooling

- **Go 1.23+** (Go 1.24+ for `go get -tool`).
- **Tested mainly on macOS and Linux.** Windows hasn't been tested.
- **`dl` needs bash, `jq` and `curl`;** `--fleet` needs `kubectl` or the `aws` CLI.
''')

page("roadmap.html", "Roadmap and comparison", "Reference", r'''
# Roadmap and comparison

## v2

### 1. Conditional probes

Attach a condition when you switch a probe on, and it fires only when the condition is true:

```bash
dl on services/auth.go:71 user,email --when 'user.ID == 42'
dl on handlers/order.go:118 order --when 'order.Amount > 10000 && order.Status == "failed"'
```

The condition is sent to the running service like any other probe change, so you can follow one user's or one order's path through production traffic.

### 2. Probes inside closures and inline handlers

Function literals, including inline route handlers and goroutine bodies, will get the same gate check and traced copy as named functions:

```go
r.GET("/login", func(c *gin.Context) {   // v2: probes on every line in here
    ...
})
```

### 3. Probes inside third-party modules and the standard library (opt-in)

```bash
dynlog build -include-module github.com/gin-gonic/gin -include-module gorm.io/gorm -o ./bin/api ./cmd/api
```

Packages the DynLog runtime itself depends on (`sync`, `time`, `runtime` and others) can never be instrumented.

> [!NOTE]
> `--when` and `-include-module` are planned designs: they don't exist yet. The centralised probe list, once planned for v2, is [available now](fleet.html).

## Compared with Datadog Live Debugger

Both let you switch on logging at a line of a running Go service and capture variables without writing log statements. They differ in how probes get in, where data goes, and maturity.

| | Datadog Live Debugger (Go) | DynLog |
|---|---|---|
| How probes get in | the Agent's `system-probe` attaches to the running binary; needs the Agent on the host and Linux 5.17+ (most likely eBPF uprobes) | compiled in by `dynlog build` |
| Rebuild needed | no, beyond Datadog's Go SDK | yes, once |
| Cost when nothing is on | nothing added to your code | about 0.4 ns per function call, larger binary |
| Where it runs | Linux hosts with the Agent; not serverless | anywhere Go runs, including Fargate, macOS, Windows |
| Every instance, including new ones | Remote Configuration (pull, through the node Agent) | the centralised probe list (pull, through a ConfigMap, AppConfig or S3) |
| Conditions | yes | planned for v2 |
| Sensitive-data redaction | built in | not yet |
| Interface | web UI on your source code | CLI and JSON lines |
| Where data goes | Datadog's logs, billed as usage | your own stderr or file and log pipeline |
| Access control | Datadog organisation permissions | users and roles, two-person approval, local audit log |
| Status | commercial, supported | open source, experimental |

The Datadog column comes from Datadog's public documentation as of December 2026, which doesn't describe Go's internal mechanism or capture limits; check their current docs before relying on it.

- [Datadog Live Debugger: enabling for Go](https://docs.datadoghq.com/dynamic_instrumentation/enabling/go)
- [Datadog: How Remote Configuration works](https://docs.datadoghq.com/agent/guide/how_rc_works/)
''')

# ---------------------------------------------------------------------------
# Layout
# ---------------------------------------------------------------------------

GROUPS = ["Introduction", "Using DynLog", "Operating", "Reference"]


def nav(current):
    out = []
    for group in GROUPS:
        out.append(f'<div class="nav-group"><div class="nav-title">{group}</div>')
        for file, title, g, _ in PAGES:
            if g == group:
                cls = ' class="active" aria-current="page"' if file == current else ""
                out.append(f'<a href="{file}"{cls}>{esc(title)}</a>')
        out.append("</div>")
    return "\n".join(out)


def pager(index):
    prev_link = next_link = ""
    if index > 0:
        f, t, _, _ = PAGES[index - 1]
        prev_link = f'<a class="prev" href="{f}"><span>Previous</span>{esc(t)}</a>'
    if index < len(PAGES) - 1:
        f, t, _, _ = PAGES[index + 1]
        next_link = f'<a class="next" href="{f}"><span>Next</span>{esc(t)}</a>'
    return f'<nav class="pager">{prev_link}{next_link}</nav>'


TEMPLATE = """<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{title} · DynLog documentation</title>
<meta name="description" content="DynLog: turn on logging at any line of a running Go service, with no log statements and no redeploy.">
<link rel="stylesheet" href="style.css">
</head>
<body>
<header class="topbar">
  <button class="menu" type="button" aria-label="Show navigation" aria-expanded="false">&#9776;</button>
  <a class="brand" href="index.html">DynLog <span>docs</span></a>
  <a class="repo" href="{repo}">GitHub</a>
</header>
<div class="layout">
  <nav class="sidebar" aria-label="Documentation">
{nav}
  </nav>
  <main class="content">
    <article>
{body}
    </article>
{pager}
    <footer>DynLog is open source: <a href="{repo}">{repo_short}</a>. These pages are generated by <code>docs/site/build.py</code>.</footer>
  </main>
  <aside class="toc" aria-label="On this page"><div class="toc-title">On this page</div><ul id="toc"></ul></aside>
</div>
<script src="site.js"></script>
</body>
</html>
"""


def build():
    for index, (file, title, _, content) in enumerate(PAGES):
        page_html = TEMPLATE.format(title=esc(title), repo=REPO, repo_short=REPO.replace("https://", ""),
                                    nav=nav(file), body=md(content), pager=pager(index))
        with open(os.path.join(HERE, file), "w", encoding="utf-8") as f:
            f.write(page_html)
    print(f"wrote {len(PAGES)} pages to {HERE}")


if __name__ == "__main__":
    build()
