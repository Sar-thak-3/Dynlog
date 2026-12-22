// Package runtime is the small runtime component inserted into instrumented
// applications by the DynLog compiler. It intentionally has no third-party
// dependencies.
//
// Cost model:
//   - Function with no active probe: one atomic load at entry (the gate).
//   - Inactive probe inside a function that has an active probe: a slice
//     index and a nil check (no hashing, no locks).
//   - Active probe over its rate limit, or with a full queue: a few atomic
//     loads; nothing is evaluated, encoded or allocated.
//   - Active probe within its limit: selected variables are encoded once,
//     straight into a pooled buffer, and handed to a batching writer.
package runtime

import (
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	queueSize         = 1024
	maxEventBytes     = 64 * 1024
	maxCapturedFields = 64
	maxDepth          = 5
	maxCollection     = 32
	maxStringLength   = 512
	maxEventNodes     = 2048
	maxValueBytes     = 16 * 1024

	defaultProbeRate  = 100  // events per second, per probe
	defaultGlobalRate = 2000 // events per second, all probes together
)

// probeConfig is what an operator asks for; probeState is its live form.
type probeConfig struct {
	allFields bool
	fields    map[string]struct{}
	rate      int64
}

type probeState struct {
	id      uint64
	config  probeConfig
	limiter rateLimiter
}

// Gate is the per-function switch the generated code checks on every call.
// Its state is nil while none of the function's probes is active.
type Gate struct{ state atomic.Pointer[FunctionState] }

// FunctionState is an immutable snapshot of a function's probes, indexed by
// the probe's position in the function. Nil entries are inactive probes.
type FunctionState struct{ probes []*probeState }

// Enabled reports whether any probe in the function is active.
func (g *Gate) Enabled() bool { return g != nil && g.state.Load() != nil }

// Load returns the current snapshot. The traced copy of a function calls it
// once on entry, so probe checks inside loops need no atomic operations.
func (g *Gate) Load() *FunctionState {
	if g == nil {
		return nil
	}
	return g.state.Load()
}

type functionRegistration struct {
	probeIDs []uint64
	gate     *Gate
}

var (
	registryMu sync.Mutex
	active     = map[uint64]*probeState{}           // guarded by registryMu
	functions  = map[uint64]*functionRegistration{} // guarded by registryMu
	probeOwner = map[uint64]*functionRegistration{} // probe ID → its function; guarded by registryMu

	defaultRate atomic.Int64
	globalRate  atomic.Int64
)

func init() {
	defaultRate.Store(envInt("DYNLOG_RATE", defaultProbeRate))
	globalRate.Store(envInt("DYNLOG_GLOBAL_RATE", defaultGlobalRate))
	clock.Store(time.Now().Unix())
	configureOutput()
	loadInitialProbes()
	startControlServer()
}

func envInt(key string, fallback int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(key)), 10, 64); err == nil && v > 0 {
		return v
	}
	return fallback
}

// RegisterFunction creates the gate for one instrumented function. probeIDs
// are in the order the generated code indexes them.
func RegisterFunction(functionID uint64, probeIDs []uint64) *Gate {
	registryMu.Lock()
	defer registryMu.Unlock()
	registration := &functionRegistration{probeIDs: append([]uint64(nil), probeIDs...), gate: &Gate{}}
	functions[functionID] = registration
	for _, id := range probeIDs {
		probeOwner[id] = registration
	}
	refreshGate(registration)
	return registration.gate
}

// refreshGate publishes a new snapshot for one function. Callers hold registryMu.
func refreshGate(registration *functionRegistration) {
	var probes []*probeState
	for i, id := range registration.probeIDs {
		if state := active[id]; state != nil {
			if probes == nil {
				probes = make([]*probeState, len(registration.probeIDs))
			}
			probes[i] = state
		}
	}
	if probes == nil {
		registration.gate.state.Store(nil)
		return
	}
	registration.gate.state.Store(&FunctionState{probes: probes})
}

func loadInitialProbes() {
	for _, item := range strings.Split(os.Getenv("DYNLOG_PROBES"), ",") {
		if id, err := strconv.ParseUint(strings.TrimSpace(item), 10, 64); err == nil && id != 0 {
			SetProbe(id, true)
		}
	}
}

// SetProbe enables a probe that captures every variable in scope, or
// disables it. It is also used by DYNLOG_PROBES.
func SetProbe(id uint64, enabled bool) {
	if enabled {
		setProbeConfig(id, &probeConfig{allFields: true})
		return
	}
	setProbeConfig(id, nil)
}

// SetProbeFields enables a probe and restricts capture to the selected names.
// The generated code does not evaluate or encode unselected variables.
func SetProbeFields(id uint64, fields []string) error {
	return setProbe(id, fields, true, 0)
}

func setProbe(id uint64, fields []string, fieldsGiven bool, rate int64) error {
	config := probeConfig{allFields: !fieldsGiven, rate: rate}
	if fieldsGiven {
		if len(fields) == 0 {
			return errors.New("at least one variable field must be selected")
		}
		config.fields = make(map[string]struct{}, len(fields))
		for _, field := range fields {
			field = strings.TrimSpace(field)
			if field == "" {
				return errors.New("variable field names cannot be empty")
			}
			config.fields[field] = struct{}{}
		}
	}
	if rate < 0 {
		return errors.New("rate must be positive (events per second)")
	}
	setProbeConfig(id, &config)
	return nil
}

func setProbeConfig(id uint64, config *probeConfig) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if config == nil {
		delete(active, id)
	} else {
		if config.rate == 0 {
			config.rate = defaultRate.Load()
		}
		active[id] = &probeState{id: id, config: *config}
		startBackground()
	}
	if registration := probeOwner[id]; registration != nil {
		refreshGate(registration)
	}
}

func startControlServer() {
	addr := strings.TrimSpace(os.Getenv("DYNLOG_ADDR"))
	if addr == "" {
		return
	}
	// The MVP has no TLS or mTLS. Never expose its control API on a
	// non-loopback interface, even when a bearer token is configured.
	if !isLoopbackAddress(addr) {
		log.Printf("DYNLOG: refusing non-loopback control listener; MVP control API is localhost-only")
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(stats())
	})
	mux.HandleFunc("GET /v1/probes", func(w http.ResponseWriter, _ *http.Request) {
		registryMu.Lock()
		list := make([]map[string]any, 0, len(active))
		for id, state := range active {
			fields := make([]string, 0, len(state.config.fields))
			for name := range state.config.fields {
				fields = append(fields, name)
			}
			sort.Strings(fields)
			list = append(list, map[string]any{"id": id, "all_fields": state.config.allFields, "fields": fields, "rate": state.config.rate})
		}
		registryMu.Unlock()
		response := stats()
		response["active"] = list
		_ = json.NewEncoder(w).Encode(response)
	})
	mux.HandleFunc("POST /v1/probes", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID      uint64   `json:"id"`
			Enabled bool     `json:"enabled"`
			Fields  []string `json:"fields"`
			Rate    int64    `json:"rate"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil || request.ID == 0 {
			http.Error(w, "expected JSON {\"id\": <non-zero>, \"enabled\": true|false, \"fields\": [...], \"rate\": <events/sec>}", http.StatusBadRequest)
			return
		}
		if !request.Enabled {
			SetProbe(request.ID, false)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := setProbe(request.ID, request.Fields, request.Fields != nil, request.Rate); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /v1/output", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(currentOutput.Load())
	})
	mux.HandleFunc("POST /v1/output", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Output string `json:"output"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil || strings.TrimSpace(request.Output) == "" {
			http.Error(w, "expected JSON {\"output\": \"stderr\" | \"stdout\" | \"separate\" | \"/path/to/events.jsonl\"}", http.StatusBadRequest)
			return
		}
		target, err := SetOutput(request.Output)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(target)
	})

	handler := http.Handler(mux)
	if token := os.Getenv("DYNLOG_TOKEN"); token != "" {
		handler = tokenAuth(token, handler)
	}
	server := &http.Server{Addr: addr, Handler: http.TimeoutHandler(handler, 5*time.Second, "DynLog request timeout"), ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("DYNLOG: control server failed: %v", err)
		}
	}()
}

func stats() map[string]any {
	target := currentOutput.Load()
	return map[string]any{
		"status":          "ok",
		"output":          target.Spec,
		"output_mode":     target.Mode,
		"events_written":  eventsWritten.Load(),
		"dropped_events":  droppedQueue.Load(),
		"dropped_backoff": droppedBackoff.Load(),
		"rate_limited":    rateLimited.Load(),
		"probe_rate":      defaultRate.Load(),
		"global_rate":     globalRate.Load(),
	}
}

func tokenAuth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
