# Side-by-side benchmark on a real service

These tools run a normal build and a DynLog build of the same service side by side, send both the same fixed-rate load at the same time, and produce:

| File | What it is |
|---|---|
| `latency-live.mp4` | a real-time recording of the live dashboard: both builds' p50 and p99, request rate, errors, CPU and memory, second by second |
| `metrics.png` (and `report.html`) | every metric per phase as one image, with binary sizes and build times |
| `README.md` | the same numbers as markdown tables |
| `results.json`, `timeline.json`, `requests.csv.gz` | raw data: per-phase summaries, per-second stats and every single request |

The published run is in [results/2026-12-25-collegefest](results/2026-12-25-collegefest/).

## Tools

| Tool | Does |
|---|---|
| `loadgen/` | Go, standard library only. Sends a fixed rate of requests to each target at once, measures latency from each request's *scheduled* send time (so a stalled server can't hide its delay), samples each process's CPU and memory with `ps`, runs a shell command at the start of each phase, and serves the live dashboard |
| `record.mjs` | Node 22+, no packages. Records a page in real time to MP4 with headless Chrome (DevTools protocol) and ffmpeg |
| `report.py` | Python 3, standard library only. Turns a results directory into `report.html`, `metrics.png` (headless Chrome) and `README.md` |

You need Go, Node 22+, Python 3, Chrome and ffmpeg. The `ps` output parsing is tested on macOS; on Linux, `ps -o time=,rss=` works the same way.

## Steps

**1. Build both binaries from the same source.**

```bash
cd ~/src/my-service
go build -o /tmp/bench/normal ./cmd/server
go build -ldflags='-s -w' -o /tmp/bench/normal-stripped ./cmd/server

# DynLog, without touching go.mod: a go.work that includes your DynLog checkout
printf 'go 1.24\n\nuse (\n\t%s\n\t%s\n)\n' "$PWD" ~/src/dynlog > /tmp/bench/go.work
(cd ~/src/dynlog && go build -o /tmp/bench/dynlog ./cmd/dynlog)
GOWORK=/tmp/bench/go.work /tmp/bench/dynlog build -o /tmp/bench/dynlog-full -output /tmp/bench/events.jsonl ./cmd/server
GOWORK=/tmp/bench/go.work /tmp/bench/dynlog build -o /tmp/bench/dynlog-full-stripped -ldflags='-s -w' -output /tmp/bench/events.jsonl ./cmd/server
```

Instrumenting every function is the worst case for both size and the cost when probes are off. Add an `-include` build to show the realistic case.

**2. Start both, side by side, with the same settings.** Point the DynLog build at a probe list file so a phase can switch every probe on:

```bash
echo '{"probes":[]}' > /tmp/bench/probes.json
HTTP_ADDR=127.0.0.1:8081 /tmp/bench/normal > /tmp/bench/normal.log 2>&1 &  echo $! > /tmp/bench/normal.pid
HTTP_ADDR=127.0.0.1:8082 DYNLOG_ADDR=127.0.0.1:6070 \
  DYNLOG_PROBES_SOURCE=/tmp/bench/probes.json DYNLOG_PROBES_POLL=1s \
  /tmp/bench/dynlog-full > /tmp/bench/dynlog.log 2>&1 &  echo $! > /tmp/bench/dynlog.pid
jq '{probes:[.probes[]|{id}]}' /tmp/bench/dynlog-full.dynlog.json > /tmp/bench/all-probes.json
```

**3. Find a sustainable rate.** Run short tests at increasing rates and pick one where the normal build's p99 is still flat (about half of the point where it starts climbing):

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
  -meta 'service=my-service' -meta 'label_normal=Normal go build' -meta 'label_dynlog=DynLog build' \
  -meta 'short_normal=normal' -meta 'short_dynlog=dynlog' -meta 'foot_machine=…' \
  -out bench/results/my-run &
node bench/record.mjs http://127.0.0.1:9999/ 224 bench/results/my-run/latency-live.mp4
```

Set the recording length to start delay + warm-up + every phase + hold. Give the probe a rate above the request rate (`2000` here) so it captures every request, not just 100 a second. That makes it a conservative test.

**5. Add sizes and DynLog's counters, then render the report.** `report.py` expects `sizes.json` (see the published run for the format: one entry per build with `binary_bytes`, `stripped_bytes`, `probes`, `functions`, `manifest_bytes`, `cold_s`, `warm_s`) and `dynlog-health.json` (`curl 127.0.0.1:6070/health`, plus `one_probe_event_avg_bytes` and `events_file_bytes`):

```bash
python3 bench/report.py bench/results/my-run
```

## Reading the results fairly

- **Both builds share the machine.** That's deliberate: background noise (database pauses, OS scheduling, GC in the load generator) hits both in the same seconds, which the video shows as spikes on both lines at once. The comparison is between the two lines, not against an idle machine.
- **p99.9 and max** come from those rare shared pauses, so they move between runs. Use p50 to p99 to compare builds.
- **Memory after a heavy phase** stays higher for a while, because Go returns freed memory to the OS slowly.
- **Absolute numbers depend on the machine.** Compare percentages.
