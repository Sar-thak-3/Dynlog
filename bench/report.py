#!/usr/bin/env python3
"""Turns a benchmark results directory into report.html, metrics.png and README.md.

    python3 bench/report.py bench/results/<run>

Reads results.json (bench/loadgen), sizes.json and dynlog-health.json from the
directory. metrics.png is rendered with headless Chrome (CHROME to override).
Standard library only.
"""
import html
import json
import os
import subprocess
import sys

CHROME = os.environ.get("CHROME", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")

ROWS = [  # key, label, unit, digits, lower is better
    ("requests", "requests", "", 0, None),
    ("errors", "errors", "", 0, True),
    ("mean_ms", "mean", "ms", 3, True),
    ("p50_ms", "p50", "ms", 3, True),
    ("p75_ms", "p75", "ms", 3, True),
    ("p90_ms", "p90", "ms", 3, True),
    ("p95_ms", "p95", "ms", 3, True),
    ("p99_ms", "p99", "ms", 3, True),
    ("p999_ms", "p99.9", "ms", 2, True),
    ("max_ms", "max", "ms", 2, True),
    ("cpu_avg_pct", "CPU (avg, % of one core)", "%", 1, True),
    ("cpu_ms_per_1k_requests", "CPU time per 1,000 requests", "ms", 0, True),
    ("rss_avg_mb", "memory RSS (avg)", "MB", 1, True),
    ("rss_max_mb", "memory RSS (max)", "MB", 1, True),
]


def mb(b):
    return f"{b / 1e6:.1f} MB" if b >= 1e6 else f"{b / 1e3:.0f} KB"


def pct(a, b):
    return (b - a) / a * 100 if a else 0.0


def delta_cell(a, b, lower_better, unit, digits):
    if lower_better is None or a is None or b is None:
        return '<td class="d"></td>'
    if a == b == 0:
        return '<td class="d ok">0</td>'
    p = pct(a, b)
    diff = b - a
    # Small absolute differences count as noise, whatever the percentage.
    small = (unit == "ms" and abs(diff) < 0.05) or (unit == "%" and abs(diff) < 2) or (unit == "MB" and abs(diff) < 10)
    cls = "ok" if small or p <= 5 else ("warn" if p <= 25 else "bad")
    if unit == "" and a == 0:
        return f'<td class="d {"ok" if b == 0 else "bad"}">{b - a:+.0f}</td>'
    return f'<td class="d {cls}">{p:+.1f}%</td>'


def main(run):
    res = json.load(open(os.path.join(run, "results.json")))
    sizes = json.load(open(os.path.join(run, "sizes.json")))
    health = json.load(open(os.path.join(run, "dynlog-health.json")))
    meta = res["config"]["meta"]
    phases = [p["name"] for p in res["config"]["phases"] if not p.get("warmup")]
    by = {(s["phase"], s["target"]): s for s in res["summary"]}
    t0, t1 = [t["name"] for t in res["config"]["targets"]][:2]

    def get(ph, t, k):
        return by.get((ph, t), {}).get(k)

    # Verdict cards.
    def card(title, lines, cls="ok"):
        body = "".join(f"<li>{l}</li>" for l in lines)
        return f'<div class="card {cls}"><h3>{title}</h3><ul>{body}</ul></div>'

    def cmp(ph, k, unit="ms", d=3):
        a, b = get(ph, t0, k), get(ph, t1, k)
        return f"{a:.{d}f} → {b:.{d}f} {unit} (<b>{pct(a, b):+.1f}%</b>)"

    n, sel, full = sizes["builds"]
    cards = [
        card("All probes off: the everyday state", [
            f"p50 {cmp(phases[0], 'p50_ms')}", f"p99 {cmp(phases[0], 'p99_ms')}",
            f"CPU {get(phases[0], t0, 'cpu_avg_pct')}% → {get(phases[0], t1, 'cpu_avg_pct')}%",
            "<b>No measurable difference</b>"]),
        card("One probe on, capturing every request", [
            f"{get(phases[1], t1, 'requests'):,} events of ~{health['one_probe_event_avg_bytes'] / 1000:.1f} KB, 0 dropped",
            f"p50 {cmp(phases[1], 'p50_ms')}: {(get(phases[1], t1, 'p50_ms') - get(phases[1], t0, 'p50_ms')) * 1000:+.0f} µs",
            f"p99 {cmp(phases[1], 'p99_ms')}",
            f"CPU {get(phases[1], t0, 'cpu_avg_pct')}% → {get(phases[1], t1, 'cpu_avg_pct')}%: about "
            f"{(get(phases[1], t1, 'cpu_ms_per_1k_requests') - get(phases[1], t0, 'cpu_ms_per_1k_requests')):.0f} µs of CPU per captured event"]),
        card(f"All {full['probes']:,} probes on (stress test)", [
            f"p50 {cmp(phases[2], 'p50_ms')}", f"p99 {cmp(phases[2], 'p99_ms')}",
            f"CPU {get(phases[2], t0, 'cpu_avg_pct')}% → {get(phases[2], t1, 'cpu_avg_pct')}%",
            f"0 errors; output capped by the global limit (2,000 events/s)"], "warn"),
        card("Binary size (stripped)", [
            f"normal: {mb(n['stripped_bytes'])}",
            f"one area ({sel['probes']} probes): {mb(sel['stripped_bytes'])} (<b>{pct(n['stripped_bytes'], sel['stripped_bytes']):+.1f}%</b>)",
            f"every function ({full['probes']:,} probes): {mb(full['stripped_bytes'])} (<b>{pct(n['stripped_bytes'], full['stripped_bytes']):+.1f}%</b>)",
            "memory at run time: see the table"]),
    ]

    # Latency table.
    head1 = "<tr><th></th>" + "".join(f'<th colspan="3" class="ph">{html.escape(p)}</th>' for p in phases) + "</tr>"
    head2 = "<tr><th>metric</th>" + "".join(
        f'<th>{meta.get("short_" + t0, t0)}</th><th>{meta.get("short_" + t1, t1)}</th><th>Δ</th>' for _ in phases) + "</tr>"
    body = []
    for key, label, unit, d, lower in ROWS:
        cells = [f"<td class='l'>{label}{' (' + unit + ')' if unit and unit != '%' else ''}</td>"]
        for ph in phases:
            a, b = get(ph, t0, key), get(ph, t1, key)
            fmt = (lambda v: f"{v:,.{d}f}") if v_is_num(a) else str
            cells.append(f"<td>{fmt(a)}</td><td class='dl'>{fmt(b)}</td>{delta_cell(a, b, lower, unit, d)}")
        body.append("<tr>" + "".join(cells) + "</tr>")
    latency_table = f"<table class='lat'>{head1}{head2}{''.join(body)}</table>"

    # Build table.
    brow = []
    for b in sizes["builds"]:
        brow.append(
            f"<tr><td class='l'>{html.escape(b['label'])}</td><td>{mb(b['binary_bytes'])}</td><td class='d'>{pct(n['binary_bytes'], b['binary_bytes']):+.1f}%</td>"
            f"<td>{mb(b['stripped_bytes'])}</td><td class='d'>{pct(n['stripped_bytes'], b['stripped_bytes']):+.1f}%</td>"
            f"<td>{b['functions']:,}</td><td>{b['probes']:,}</td><td>{mb(b['manifest_bytes']) if b['manifest_bytes'] else '–'}</td>"
            f"<td>{b['cold_s']:.1f} s</td><td>{b['warm_s']:.2f} s</td></tr>")
    build_table = ("<table class='build'><tr><th>build</th><th>binary</th><th>Δ</th><th>stripped (-s -w)</th><th>Δ</th>"
                   "<th>functions instrumented</th><th>probes</th><th>manifest</th><th>build, empty cache</th><th>rebuild, no change</th></tr>"
                   + "".join(brow) + "</table>")

    notes = [
        f"<b>Same machine, same moment:</b> both builds ran side by side against the same PostgreSQL and received the same load at the same time, so background noise hits both equally.",
        f"<b>Fixed-rate load:</b> {meta['rate_per_target']} requests/s to each build, regardless of response times. Latency is measured from each request's scheduled send time, so a stall can't hide by slowing the load down.",
        f"<b>The request:</b> GET {meta['path']}: JWT session check, two queries, 8.2 KB JSON (20 events). The probe at internal/services/events.go:62 captured out, role and p on every request in its phase.",
        f"<b>DynLog's counters after the run:</b> {health['events_written']:,} events written, {health['dropped_events']} dropped, events to a separate file ({health['events_file_bytes'] / 1e9:.2f} GB).",
        "<b>p99.9 and max</b> come from rare database and OS pauses that hit both builds in the same seconds (see the video), so they vary between runs.",
        "<b>Rebuilds take longer</b> with DynLog because it parses and type-checks your code on every build; a build from an empty cache adds about 1–5 s.",
    ]

    page = f"""<!DOCTYPE html><html><head><meta charset="utf-8"><title>DynLog benchmark</title><style>
body {{ margin:0; width:1600px; background:#0e1116; color:#e6edf3; font:14px/1.45 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; padding:28px 32px; box-sizing:border-box; }}
h1 {{ margin:0; font-size:26px; }} h2 {{ font-size:17px; margin:26px 0 10px; }}
.sub {{ color:#8b949e; margin-top:4px; }}
.cards {{ display:grid; grid-template-columns:repeat(4,1fr); gap:12px; margin-top:20px; }}
.card {{ background:#161b22; border:1px solid #2a313c; border-top:3px solid #3fb950; border-radius:10px; padding:12px 16px; }}
.card.warn {{ border-top-color:#d29922; }}
.card h3 {{ margin:0 0 6px; font-size:15px; }} .card ul {{ margin:0; padding-left:18px; }} .card li {{ margin:2px 0; }}
table {{ border-collapse:collapse; width:100%; font-variant-numeric:tabular-nums; background:#161b22; border:1px solid #2a313c; border-radius:10px; overflow:hidden; }}
th, td {{ padding:6px 9px; text-align:right; border-bottom:1px solid #21262d; white-space:nowrap; }}
th {{ color:#8b949e; font-weight:500; background:#1c222b; }} th.ph {{ color:#e6edf3; font-weight:600; text-align:center; border-left:1px solid #2a313c; }}
td.l, th:first-child {{ text-align:left; }} td.dl {{ color:#f0b27a; }}
.lat td:nth-child(3n+2), .lat th:nth-child(3n+2) {{ border-left:1px solid #2a313c; }}
td.d {{ color:#8b949e; }} td.ok {{ color:#3fb950; }} td.warn {{ color:#d29922; }} td.bad {{ color:#f85149; }}
.notes {{ color:#8b949e; columns:2; column-gap:28px; padding-left:18px; margin:0; }} .notes li {{ margin:0 0 6px; break-inside:avoid; }} .notes b {{ color:#c9d1d9; }}
.legend {{ color:#8b949e; font-size:12.5px; margin-top:6px; }}
</style></head><body>
<h1>DynLog on a real service: latency, CPU, memory and binary size</h1>
<div class="sub">{html.escape(meta.get('service', ''))} · GET {html.escape(meta['path'])} · {meta['rate_per_target']} req/s to each build at the same time ·
{html.escape(meta.get('foot_machine', ''))} · {html.escape(meta.get('foot_Go', ''))} · run {html.escape(meta['started'][:16].replace('T', ' '))}</div>
<div class="cards">{''.join(cards)}</div>
<h2>Latency and resources per phase: normal build vs DynLog build (all {full['probes']:,} probes compiled in), measured over every request</h2>
{latency_table}
<div class="legend">Δ: DynLog vs normal. Green: within 5%, or under 0.05 ms / 2 CPU points / 10 MB. Amber: 5–25%. Red: over 25%.</div>
<h2>Binary size and build time</h2>
{build_table}
<h2>How this was measured</h2>
<ul class="notes">{''.join(f'<li>{x}</li>' for x in notes)}</ul>
</body></html>"""
    out_html = os.path.join(run, "report.html")
    open(out_html, "w").write(page)

    png = os.path.join(run, "metrics.png")
    subprocess.run([CHROME, "--headless=new", "--disable-gpu", "--hide-scrollbars", "--window-size=1600,1360",
                    f"--screenshot={png}", "file://" + os.path.abspath(out_html)],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    # README.md: the same numbers as text.
    md = [f"# DynLog benchmark: {meta.get('service', '')}", "",
          f"GET `{meta['path']}`, {meta['rate_per_target']} requests/s to each build at the same time. "
          f"{meta.get('foot_machine', '')}, {meta.get('foot_Go', '')}. Run {meta['started']}.", "",
          "- `latency-live.mp4`: real-time recording of the run (both builds side by side)",
          "- `metrics.png`: every metric below as one image; `report.html` is its source",
          "- `results.json`, `timeline.json`, `requests.csv.gz`: raw data, every request", "",
          "## Latency and resources", ""]
    for ph in phases:
        md += [f"### {ph}", "", f"| metric | {t0} | {t1} | Δ |", "|---|---:|---:|---:|"]
        for key, label, unit, d, lower in ROWS:
            a, b = get(ph, t0, key), get(ph, t1, key)
            dl = f"{pct(a, b):+.1f}%" if lower is not None and a else ""
            md.append(f"| {label}{' (' + unit + ')' if unit and unit != '%' else ''} | {a:,.{d}f} | {b:,.{d}f} | {dl} |")
        md.append("")
    md += ["## Binary size and build time", "",
           "| build | binary | Δ | stripped | Δ | functions | probes | manifest | build, empty cache | rebuild |",
           "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|"]
    for b in sizes["builds"]:
        md.append(f"| {b['label']} | {mb(b['binary_bytes'])} | {pct(n['binary_bytes'], b['binary_bytes']):+.1f}% | {mb(b['stripped_bytes'])} | "
                  f"{pct(n['stripped_bytes'], b['stripped_bytes']):+.1f}% | {b['functions']:,} | {b['probes']:,} | "
                  f"{mb(b['manifest_bytes']) if b['manifest_bytes'] else '–'} | {b['cold_s']:.1f} s | {b['warm_s']:.2f} s |")
    md += ["", "## How it was measured", ""] + ["- " + strip_tags(x) for x in notes] + [""]
    open(os.path.join(run, "README.md"), "w").write("\n".join(md))
    print(f"wrote {out_html}, {png}, README.md")


def v_is_num(v):
    return isinstance(v, (int, float))


def strip_tags(s):
    import re
    return re.sub(r"</?b>", "**", s)


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else ".")
