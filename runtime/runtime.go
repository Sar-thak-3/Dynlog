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
	"errors"
	"log"
	"os"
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
	// trusted holds the fields selected as "name!": the operator vouches that
	// no other goroutine writes them, so their maps are read in full.
	trusted map[string]struct{}
	rate    int64
	// ttl, if set, switches the probe off automatically after that long.
	ttl time.Duration
	// by names who switched the probe on, for the audit log and listings.
	by string
	// noDefaultTTL: DYNLOG_DEFAULT_TTL does not apply (probes from the
	// centralised list stay on while they are listed).
	noDefaultTTL bool
}

type probeState struct {
	id      uint64
	config  probeConfig
	limiter rateLimiter
	since   time.Time
	expires time.Time   // zero: no expiry
	timer   *time.Timer // fires at expires; stopped when the probe is replaced or switched off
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
	// defaultTTL (DYNLOG_DEFAULT_TTL) applies to probes switched on without
	// a ttl of their own. Zero: probes stay on until switched off.
	defaultTTL time.Duration
)

func init() {
	defaultRate.Store(envInt("DYNLOG_RATE", defaultProbeRate))
	globalRate.Store(envInt("DYNLOG_GLOBAL_RATE", defaultGlobalRate))
	if v := strings.TrimSpace(os.Getenv("DYNLOG_DEFAULT_TTL")); v != "" {
		if ttl, err := time.ParseDuration(v); err == nil && ttl > 0 {
			defaultTTL = ttl
		} else {
			log.Printf("DYNLOG: ignoring DYNLOG_DEFAULT_TTL=%q: want a positive duration such as 15m", v)
		}
	}
	clock.Store(time.Now().Unix())
	configureInstance()
	configureAudit()
	configureOutput()
	loadInitialProbes()
	configureSource()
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
	config, err := newProbeConfig(fields, fieldsGiven, rate, 0)
	if err != nil {
		return err
	}
	setProbeConfig(id, config)
	return nil
}

// newProbeConfig validates an activation request. Fields ending in "!" are
// trusted: their maps are read in full (see readMode).
func newProbeConfig(fields []string, fieldsGiven bool, rate int64, ttl time.Duration) (*probeConfig, error) {
	config := &probeConfig{allFields: !fieldsGiven, rate: rate, ttl: ttl}
	if fieldsGiven {
		if len(fields) == 0 {
			return nil, errors.New("at least one variable field must be selected")
		}
		config.fields = make(map[string]struct{}, len(fields))
		for _, field := range fields {
			field = strings.TrimSpace(field)
			name, trusted := strings.CutSuffix(field, "!")
			if name == "" {
				return nil, errors.New("variable field names cannot be empty")
			}
			config.fields[name] = struct{}{}
			if trusted {
				if config.trusted == nil {
					config.trusted = map[string]struct{}{}
				}
				config.trusted[name] = struct{}{}
			}
		}
	}
	if rate < 0 {
		return nil, errors.New("rate must be positive (events per second)")
	}
	if ttl < 0 {
		return nil, errors.New("ttl must be positive")
	}
	return config, nil
}

// probeInBinary reports whether a probe ID belongs to this binary. A probe ID
// from another build's manifest matches nothing here.
func probeInBinary(id uint64) bool {
	registryMu.Lock()
	defer registryMu.Unlock()
	return probeOwner[id] != nil
}

func setProbeConfig(id uint64, config *probeConfig) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if previous := active[id]; previous != nil && previous.timer != nil {
		previous.timer.Stop()
	}
	if config == nil {
		delete(active, id)
	} else {
		if config.rate == 0 {
			config.rate = defaultRate.Load()
		}
		if config.ttl == 0 && !config.noDefaultTTL {
			config.ttl = defaultTTL
		}
		state := &probeState{id: id, config: *config, since: time.Now()}
		if config.ttl > 0 {
			state.expires = state.since.Add(config.ttl)
			state.timer = time.AfterFunc(config.ttl, func() { expireProbe(state) })
		}
		active[id] = state
		startBackground()
	}
	if registration := probeOwner[id]; registration != nil {
		refreshGate(registration)
	}
}

// expireProbe switches a probe off when its TTL ends, unless it has been
// switched on again since (then the newer activation has its own timer).
func expireProbe(state *probeState) {
	registryMu.Lock()
	if active[state.id] != state {
		registryMu.Unlock()
		return
	}
	delete(active, state.id)
	if registration := probeOwner[state.id]; registration != nil {
		refreshGate(registration)
	}
	registryMu.Unlock()
	writeAudit(auditRecord{Action: "probe_expired", Who: "ttl", ProbeID: state.id, TTL: state.config.ttl.String()})
}

func stats() map[string]any {
	target := currentOutput.Load()
	out := map[string]any{
		"status":          "ok",
		"instance":        instanceName,
		"build_id":        buildID,
		"build":           buildInfo(),
		"output":          target.Spec,
		"output_mode":     target.Mode,
		"events_written":  eventsWritten.Load(),
		"dropped_events":  droppedQueue.Load(),
		"dropped_backoff": droppedBackoff.Load(),
		"rate_limited":    rateLimited.Load(),
		"probe_rate":      defaultRate.Load(),
		"global_rate":     globalRate.Load(),
	}
	if source := sourceStats(); source != nil {
		out["probe_list"] = source
	}
	return out
}
