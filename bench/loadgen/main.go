// Command loadgen sends the same fixed-rate HTTP load to several targets at
// the same time (for example a normal build and a DynLog build of one
// service), records every request, samples each target process's CPU and
// memory, and shows it all live on a dashboard.
//
//	go run ./bench/loadgen \
//	  -target normal=http://127.0.0.1:8081 -pid normal=1234 \
//	  -target dynlog=http://127.0.0.1:8082 -pid dynlog=1235 \
//	  -path /api/v1/events -header 'Authorization: Bearer …' -rate 400 \
//	  -warmup 15s -phase 'probes off=60s' -phase 'one probe on=60s=dl on …' \
//	  -out ./bench/results
//
// Latency is measured from the moment each request was scheduled to be sent,
// not from when it was actually sent, so a stalled server can't hide its
// delay by slowing the load down (coordinated omission).
//
// Output: results.json (per phase and target: count, errors, mean, p50 … p99.9,
// max, achieved rate, CPU, memory), timeline.json (per second) and
// requests.csv.gz (every request).
package main

import (
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ", ") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

type phase struct {
	Name     string        `json:"name"`
	Duration time.Duration `json:"-"`
	Seconds  float64       `json:"seconds"`
	Command  string        `json:"command,omitempty"`
	Warmup   bool          `json:"warmup,omitempty"`
}

type target struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	PID    int    `json:"pid,omitempty"`
	client *http.Client
}

// sample is one finished request.
type sample struct {
	target  int
	phase   int
	sent    time.Duration // scheduled send time, since the start
	latency time.Duration // from scheduled send to the end of the response body
	status  int           // 0: transport error
}

type second struct {
	T      int                   `json:"t"`
	Phase  string                `json:"phase"`
	PhaseT int                   `json:"phase_t"`
	Stats  map[string]*liveStats `json:"targets"`
}

type liveStats struct {
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"`
	P50      float64 `json:"p50_ms"`
	P90      float64 `json:"p90_ms"`
	P99      float64 `json:"p99_ms"`
	Max      float64 `json:"max_ms"`
	CPU      float64 `json:"cpu_pct"`
	RSS      float64 `json:"rss_mb"`
	// Running totals for the current phase.
	PhaseP50 float64 `json:"phase_p50_ms"`
	PhaseP99 float64 `json:"phase_p99_ms"`
}

type summary struct {
	Phase      string  `json:"phase"`
	Target     string  `json:"target"`
	Requests   int     `json:"requests"`
	Errors     int     `json:"errors"`
	RateAchved float64 `json:"achieved_rps"`
	Mean       float64 `json:"mean_ms"`
	Min        float64 `json:"min_ms"`
	P50        float64 `json:"p50_ms"`
	P75        float64 `json:"p75_ms"`
	P90        float64 `json:"p90_ms"`
	P95        float64 `json:"p95_ms"`
	P99        float64 `json:"p99_ms"`
	P999       float64 `json:"p999_ms"`
	Max        float64 `json:"max_ms"`
	CPUAvg     float64 `json:"cpu_avg_pct"`
	CPUPerKReq float64 `json:"cpu_ms_per_1k_requests"`
	RSSMax     float64 `json:"rss_max_mb"`
	RSSAvg     float64 `json:"rss_avg_mb"`
}

func main() {
	var targetsF, pidsF, headersF, phasesF, metaF listFlag
	flag.Var(&targetsF, "target", "name=url, repeatable")
	flag.Var(&pidsF, "pid", "name=pid of the target's process, for CPU and memory, repeatable")
	flag.Var(&headersF, "header", "'Name: value' sent with every request, repeatable")
	flag.Var(&phasesF, "phase", "'name=duration[=shell command run when the phase starts]', repeatable")
	flag.Var(&metaF, "meta", "key=value shown on the dashboard and stored in results.json, repeatable")
	path := flag.String("path", "/", "request path")
	rate := flag.Float64("rate", 200, "requests per second, per target")
	warmup := flag.Duration("warmup", 10*time.Second, "warm-up before the first phase, left out of the results")
	listen := flag.String("listen", "127.0.0.1:9999", "dashboard address")
	out := flag.String("out", "./bench-results", "output directory")
	title := flag.String("title", "Latency under the same load, at the same time", "dashboard title")
	hold := flag.Duration("hold", 0, "keep the dashboard up this long after the last phase")
	startDelay := flag.Duration("start-delay", 0, "wait this long before the warm-up, e.g. for a recorder to attach")
	flag.Parse()

	if len(targetsF) == 0 || len(phasesF) == 0 {
		log.Fatal("need at least one -target and one -phase")
	}
	targets := parseTargets(targetsF, pidsF)
	phases := []phase{{Name: "warm-up", Duration: *warmup, Warmup: true}}
	for _, p := range phasesF {
		parts := strings.SplitN(p, "=", 3)
		if len(parts) < 2 {
			log.Fatalf("bad -phase %q", p)
		}
		d, err := time.ParseDuration(parts[1])
		if err != nil {
			log.Fatalf("bad -phase duration %q: %v", p, err)
		}
		ph := phase{Name: parts[0], Duration: d}
		if len(parts) == 3 {
			ph.Command = parts[2]
		}
		phases = append(phases, ph)
	}
	for i := range phases {
		phases[i].Seconds = phases[i].Duration.Seconds()
	}
	headers := http.Header{}
	for _, h := range headersF {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			log.Fatalf("bad -header %q", h)
		}
		headers.Add(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	meta := map[string]string{
		"path": *path, "rate_per_target": strconv.FormatFloat(*rate, 'f', -1, 64),
		"go": runtime.Version(), "os": runtime.GOOS + "/" + runtime.GOARCH,
		"started": time.Now().Format(time.RFC3339),
	}
	for _, m := range metaF {
		k, v, _ := strings.Cut(m, "=")
		meta[k] = v
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}

	hub := newHub()
	config := map[string]any{"title": *title, "targets": targets, "phases": phases, "meta": meta}
	go serveDashboard(*listen, hub, config)
	log.Printf("dashboard: http://%s", *listen)
	time.Sleep(*startDelay)

	run := &runState{targets: targets, phases: phases, hub: hub, headers: headers, path: *path, rate: *rate}
	run.execute()

	writeResults(*out, run, config)
	log.Printf("results written to %s", *out)
	hub.publish(map[string]any{"done": true})
	time.Sleep(*hold)
}

func parseTargets(targetsF, pidsF []string) []*target {
	pids := map[string]int{}
	for _, p := range pidsF {
		k, v, _ := strings.Cut(p, "=")
		n, err := strconv.Atoi(v)
		if err != nil {
			log.Fatalf("bad -pid %q", p)
		}
		pids[k] = n
	}
	var targets []*target
	for _, t := range targetsF {
		name, url, ok := strings.Cut(t, "=")
		if !ok {
			log.Fatalf("bad -target %q", t)
		}
		transport := &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:        4096,
			MaxIdleConnsPerHost: 4096,
			IdleConnTimeout:     90 * time.Second,
		}
		targets = append(targets, &target{Name: name, URL: strings.TrimRight(url, "/"), PID: pids[name],
			client: &http.Client{Transport: transport, Timeout: 10 * time.Second}})
	}
	return targets
}

type runState struct {
	targets []*target
	phases  []phase
	hub     *hub
	headers http.Header
	path    string
	rate    float64

	mu       sync.Mutex
	samples  []sample
	timeline []second
	start    time.Time
	resource map[int][]resourcePoint // phase → per-second points, per target index
}

type resourcePoint struct {
	target int
	cpu    float64 // percent of one core
	rss    float64 // MB
}

func (r *runState) execute() {
	r.start = time.Now()
	r.resource = map[int][]resourcePoint{}
	results := make(chan sample, 1<<16)
	var collect sync.WaitGroup
	collect.Add(1)
	pending := make([]sample, 0, 1024) // this second's samples, for the live view
	phaseSamples := map[int][]time.Duration{}
	go func() {
		defer collect.Done()
		for s := range results {
			r.mu.Lock()
			r.samples = append(r.samples, s)
			pending = append(pending, s)
			r.mu.Unlock()
		}
	}()

	// Phase timer: phase boundaries fall on whole seconds since the start.
	var phaseStarts []time.Duration
	var total time.Duration
	for _, p := range r.phases {
		phaseStarts = append(phaseStarts, total)
		total += p.Duration
	}
	phaseAt := func(d time.Duration) int {
		i := 0
		for j, s := range phaseStarts {
			if d >= s {
				i = j
			}
		}
		return i
	}

	ctx, cancel := context.WithTimeout(context.Background(), total)
	defer cancel()

	// Load: one scheduler per target. Each request is sent on its own goroutine
	// at its scheduled time, whether or not earlier requests have finished.
	var inflight sync.WaitGroup
	interval := time.Duration(float64(time.Second) / r.rate)
	for ti, t := range r.targets {
		go func(ti int, t *target) {
			// Stagger targets by half an interval so they don't fire in lockstep.
			next := time.Duration(ti) * interval / time.Duration(len(r.targets))
			for {
				wait := time.Until(r.start.Add(next))
				if wait > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(wait):
					}
				} else if ctx.Err() != nil {
					return
				}
				sent := next
				inflight.Add(1)
				go func() {
					defer inflight.Done()
					results <- r.request(ti, t, sent, phaseAt(sent))
				}()
				next += interval
			}
		}(ti, t)
	}

	// Phase commands and the per-second live view.
	lastCPU := map[int]float64{}
	for i, t := range r.targets {
		if t.PID > 0 {
			c, _, _ := processUsage(t.PID)
			lastCPU[i] = c
		}
	}
	current := -1
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	startPhase := func(i int) {
		current = i
		p := r.phases[i]
		log.Printf("phase %q (%s)", p.Name, p.Duration)
		r.hub.publish(map[string]any{"phase_start": p.Name, "index": i, "t": int(time.Since(r.start).Seconds())})
		if p.Command != "" {
			go func() {
				cmd := exec.Command("bash", "-c", p.Command)
				output, err := cmd.CombinedOutput()
				log.Printf("phase %q command: %s%v", p.Name, output, errOrEmpty(err))
				r.hub.publish(map[string]any{"command_output": strings.TrimSpace(string(output)), "phase": p.Name})
			}()
		}
	}
	startPhase(0)
	for sec := 1; ; sec++ {
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
		elapsed := time.Duration(sec) * time.Second
		r.mu.Lock()
		batch := pending
		pending = make([]sample, 0, cap(batch))
		r.mu.Unlock()

		view := second{T: sec, Phase: r.phases[current].Name,
			PhaseT: int((elapsed - phaseStarts[current]).Seconds()), Stats: map[string]*liveStats{}}
		for ti, t := range r.targets {
			var lat []time.Duration
			errors := 0
			for _, s := range batch {
				if s.target != ti {
					continue
				}
				if s.status < 200 || s.status >= 400 {
					errors++
				}
				lat = append(lat, s.latency)
				key := s.phase*64 + ti
				phaseSamples[key] = append(phaseSamples[key], s.latency)
			}
			sortDur(lat)
			ls := &liveStats{Requests: len(lat), Errors: errors,
				P50: pct(lat, 50), P90: pct(lat, 90), P99: pct(lat, 99), Max: pct(lat, 100)}
			ph := append([]time.Duration(nil), phaseSamples[current*64+ti]...)
			sortDur(ph)
			ls.PhaseP50, ls.PhaseP99 = pct(ph, 50), pct(ph, 99)
			if t.PID > 0 {
				if c, rss, err := processUsage(t.PID); err == nil {
					ls.CPU = (c - lastCPU[ti]) * 100
					lastCPU[ti] = c
					ls.RSS = rss
					r.resource[current] = append(r.resource[current], resourcePoint{target: ti, cpu: ls.CPU, rss: rss})
				}
			}
			view.Stats[t.Name] = ls
		}
		r.timeline = append(r.timeline, view)
		r.hub.publish(view)
		if ctx.Err() != nil {
			break
		}
		if next := phaseAt(elapsed); next != current {
			startPhase(next)
		}
	}
	inflight.Wait()
	close(results)
	collect.Wait()
}

func errOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return " (" + err.Error() + ")"
}

func (r *runState) request(ti int, t *target, sent time.Duration, ph int) sample {
	req, _ := http.NewRequest(http.MethodGet, t.URL+r.path, nil)
	req.Header = r.headers.Clone()
	resp, err := t.client.Do(req)
	status := 0
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		status = resp.StatusCode
	}
	return sample{target: ti, phase: ph, sent: sent, latency: time.Since(r.start.Add(sent)), status: status}
}

// processUsage returns cumulative CPU seconds and resident memory in MB.
func processUsage(pid int) (cpuSeconds, rssMB float64, err error) {
	out, err := exec.Command("ps", "-o", "time=,rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return 0, 0, fmt.Errorf("unexpected ps output %q", out)
	}
	cpuSeconds = parseCPUTime(fields[0])
	rssKB, _ := strconv.ParseFloat(fields[1], 64)
	return cpuSeconds, rssKB / 1024, nil
}

// parseCPUTime parses ps's [[dd-]hh:]mm:ss.cc.
func parseCPUTime(s string) float64 {
	days := 0.0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		days, _ = strconv.ParseFloat(d, 64)
		s = rest
	}
	parts := strings.Split(s, ":")
	total := 0.0
	for _, p := range parts {
		v, _ := strconv.ParseFloat(p, 64)
		total = total*60 + v
	}
	return days*86400 + total
}

func sortDur(d []time.Duration) { sort.Slice(d, func(i, j int) bool { return d[i] < d[j] }) }

// pct returns the p-th percentile in milliseconds (nearest rank).
func pct(sorted []time.Duration, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if rank < 0 {
		rank = 0
	}
	return ms(sorted[rank])
}

func ms(d time.Duration) float64 { return math.Round(float64(d)/1e3) / 1e3 }

func writeResults(dir string, r *runState, config map[string]any) {
	var summaries []summary
	for pi, p := range r.phases {
		if p.Warmup {
			continue
		}
		for ti, t := range r.targets {
			var lat []time.Duration
			errors := 0
			var sum time.Duration
			for _, s := range r.samples {
				if s.phase != pi || s.target != ti {
					continue
				}
				lat = append(lat, s.latency)
				sum += s.latency
				if s.status < 200 || s.status >= 400 {
					errors++
				}
			}
			sortDur(lat)
			sm := summary{Phase: p.Name, Target: t.Name, Requests: len(lat), Errors: errors,
				RateAchved: math.Round(float64(len(lat))/p.Duration.Seconds()*10) / 10,
				Min:        pct(lat, 0), P50: pct(lat, 50), P75: pct(lat, 75), P90: pct(lat, 90), P95: pct(lat, 95),
				P99: pct(lat, 99), P999: pct(lat, 99.9), Max: pct(lat, 100)}
			if len(lat) > 0 {
				sm.Mean = ms(sum / time.Duration(len(lat)))
			}
			var cpu, rssSum, n float64
			for _, rp := range r.resource[pi] {
				if rp.target != ti {
					continue
				}
				cpu += rp.cpu
				rssSum += rp.rss
				sm.RSSMax = math.Max(sm.RSSMax, rp.rss)
				n++
			}
			if n > 0 {
				sm.CPUAvg = math.Round(cpu/n*10) / 10
				sm.RSSAvg = math.Round(rssSum/n*10) / 10
				// CPU-seconds used in the phase, per 1,000 requests, in ms.
				if len(lat) > 0 {
					cpuSeconds := cpu / 100 // each point is one second at that percentage
					sm.CPUPerKReq = math.Round(cpuSeconds*1e6/float64(len(lat))*10) / 10
				}
			}
			summaries = append(summaries, sm)
		}
	}
	writeJSON(filepath.Join(dir, "results.json"), map[string]any{"config": config, "summary": summaries})
	writeJSON(filepath.Join(dir, "timeline.json"), r.timeline)

	f, err := os.Create(filepath.Join(dir, "requests.csv.gz"))
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	fmt.Fprintln(gz, "target,phase,scheduled_ms,latency_ms,status")
	sort.Slice(r.samples, func(i, j int) bool { return r.samples[i].sent < r.samples[j].sent })
	for _, s := range r.samples {
		fmt.Fprintf(gz, "%s,%s,%.3f,%.3f,%d\n", r.targets[s.target].Name, r.phases[s.phase].Name,
			float64(s.sent)/1e6, float64(s.latency)/1e6, s.status)
	}
}

func writeJSON(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
}

// hub fans live updates out to dashboard viewers (server-sent events).
type hub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
	history [][]byte
}

func newHub() *hub { return &hub{clients: map[chan []byte]struct{}{}} }

func (h *hub) publish(v any) {
	b, _ := json.Marshal(v)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.history = append(h.history, b)
	for c := range h.clients {
		select {
		case c <- b:
		default:
		}
	}
}

func serveDashboard(addr string, h *hub, config map[string]any) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(dashboardHTML)
	})
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(config)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		c := make(chan []byte, 256)
		h.mu.Lock()
		for _, b := range h.history { // a late viewer catches up first
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		h.clients[c] = struct{}{}
		h.mu.Unlock()
		flusher.Flush()
		defer func() { h.mu.Lock(); delete(h.clients, c); h.mu.Unlock() }()
		for {
			select {
			case <-r.Context().Done():
				return
			case b := <-c:
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
	})
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
