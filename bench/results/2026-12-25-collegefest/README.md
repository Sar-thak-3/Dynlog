# DynLog benchmark: collegefest-crm-backend (Gin + GORM + PostgreSQL)

GET `/api/v1/events`, 1000 requests/s to each build at the same time. Apple M4, 10 cores, 16 GB, macOS, go1.26.0. Run 2026-12-25T15:35:12+05:30.

- `latency-live.mp4`: real-time recording of the run (both builds side by side)
- `metrics.png`: every metric below as one image; `report.html` is its source
- `results.json`, `timeline.json`, `requests.csv.gz`: raw data, every request

## Latency and resources

### probes off

| metric | normal | dynlog | Δ |
|---|---:|---:|---:|
| requests | 60,000 | 60,000 |  |
| errors | 0 | 0 |  |
| mean (ms) | 0.583 | 0.582 | -0.2% |
| p50 (ms) | 0.473 | 0.473 | +0.0% |
| p75 (ms) | 0.534 | 0.534 | +0.0% |
| p90 (ms) | 0.687 | 0.683 | -0.6% |
| p95 (ms) | 0.839 | 0.840 | +0.1% |
| p99 (ms) | 1.367 | 1.373 | +0.4% |
| p99.9 (ms) | 18.71 | 18.42 | -1.5% |
| max (ms) | 39.33 | 38.23 | -2.8% |
| CPU (avg, % of one core) | 48.7 | 48.7 | +0.0% |
| CPU time per 1,000 requests (ms) | 488 | 487 | -0.1% |
| memory RSS (avg) (MB) | 72.4 | 71.1 | -1.8% |
| memory RSS (max) (MB) | 73.4 | 71.8 | -2.1% |

### 1 probe on

| metric | normal | dynlog | Δ |
|---|---:|---:|---:|
| requests | 60,000 | 60,000 |  |
| errors | 0 | 0 |  |
| mean (ms) | 0.577 | 0.601 | +4.2% |
| p50 (ms) | 0.469 | 0.493 | +5.1% |
| p75 (ms) | 0.540 | 0.554 | +2.6% |
| p90 (ms) | 0.700 | 0.708 | +1.1% |
| p95 (ms) | 0.852 | 0.881 | +3.4% |
| p99 (ms) | 1.465 | 1.468 | +0.2% |
| p99.9 (ms) | 14.71 | 16.82 | +14.3% |
| max (ms) | 26.36 | 30.95 | +17.4% |
| CPU (avg, % of one core) | 49.1 | 52.8 | +7.5% |
| CPU time per 1,000 requests (ms) | 490 | 528 | +7.6% |
| memory RSS (avg) (MB) | 73.6 | 73.7 | +0.1% |
| memory RSS (max) (MB) | 73.8 | 75.3 | +2.1% |

### all 9,588 probes on

| metric | normal | dynlog | Δ |
|---|---:|---:|---:|
| requests | 45,000 | 45,000 |  |
| errors | 0 | 0 |  |
| mean (ms) | 0.608 | 0.664 | +9.2% |
| p50 (ms) | 0.472 | 0.474 | +0.4% |
| p75 (ms) | 0.524 | 0.528 | +0.8% |
| p90 (ms) | 0.711 | 0.693 | -2.5% |
| p95 (ms) | 0.920 | 0.968 | +5.2% |
| p99 (ms) | 2.175 | 6.240 | +186.9% |
| p99.9 (ms) | 17.61 | 17.48 | -0.8% |
| max (ms) | 35.27 | 33.69 | -4.5% |
| CPU (avg, % of one core) | 49.1 | 56.4 | +14.9% |
| CPU time per 1,000 requests (ms) | 491 | 564 | +15.0% |
| memory RSS (avg) (MB) | 71.3 | 77.3 | +8.4% |
| memory RSS (max) (MB) | 75.0 | 87.2 | +16.3% |

### all off again

| metric | normal | dynlog | Δ |
|---|---:|---:|---:|
| requests | 30,001 | 30,000 |  |
| errors | 0 | 0 |  |
| mean (ms) | 0.586 | 0.584 | -0.3% |
| p50 (ms) | 0.475 | 0.474 | -0.2% |
| p75 (ms) | 0.532 | 0.529 | -0.6% |
| p90 (ms) | 0.692 | 0.681 | -1.6% |
| p95 (ms) | 0.832 | 0.813 | -2.3% |
| p99 (ms) | 1.361 | 1.356 | -0.4% |
| p99.9 (ms) | 21.08 | 20.37 | -3.4% |
| max (ms) | 36.93 | 39.60 | +7.2% |
| CPU (avg, % of one core) | 48.8 | 48.5 | -0.6% |
| CPU time per 1,000 requests (ms) | 488 | 485 | -0.5% |
| memory RSS (avg) (MB) | 72.5 | 83.1 | +14.6% |
| memory RSS (max) (MB) | 74.1 | 87.1 | +17.5% |

## Binary size and build time

| build | binary | Δ | stripped | Δ | functions | probes | manifest | build, empty cache | rebuild |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Normal go build | 41.4 MB | +0.0% | 28.4 MB | +0.0% | 0 | 0 | – | 10.1 s | 0.17 s |
| DynLog, one area (-include 'ListMyEvents|ListMine') | 41.7 MB | +0.6% | 28.6 MB | +0.6% | 2 | 24 | 22 KB | 11.1 s | 1.10 s |
| DynLog, every function in the module | 55.2 MB | +33.2% | 38.2 MB | +34.5% | 1,054 | 9,588 | 8.9 MB | 15.2 s | 1.82 s |

## How it was measured

- **Same machine, same moment:** both builds ran side by side against the same PostgreSQL and received the same load at the same time, so background noise hits both equally.
- **Fixed-rate load:** 1000 requests/s to each build, regardless of response times. Latency is measured from each request's scheduled send time, so a stall can't hide by slowing the load down.
- **The request:** GET /api/v1/events: JWT session check, two queries, 8.2 KB JSON (20 events). The probe at internal/services/events.go:62 captured out, role and p on every request in its phase.
- **DynLog's counters after the run:** 151,995 events written, 0 dropped, events to a separate file (1.15 GB).
- **p99.9 and max** come from rare database and OS pauses that hit both builds in the same seconds (see the video), so they vary between runs.
- **Rebuilds take longer** with DynLog because it parses and type-checks your code on every build; a build from an empty cache adds about 1–5 s.
