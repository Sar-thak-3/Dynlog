package runtime

import (
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// clock holds the current Unix second. A background ticker updates it, so
	// rate checks read one atomic value instead of calling time.Now.
	clock atomic.Int64

	globalLimiter rateLimiter
	rateLimited   atomic.Uint64 // times a probe or the global budget filled up for a second
	droppedQueue  atomic.Uint64 // events lost because the writer queue was full

	backgroundOnce sync.Once
)

// startBackground starts the clock ticker and the writer the first time a
// probe is enabled, so a process with no active probes runs no extra goroutines.
func startBackground() {
	backgroundOnce.Do(func() {
		clock.Store(time.Now().Unix())
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for now := range ticker.C {
				clock.Store(now.Unix())
			}
		}()
		writerStarted.Store(true)
		go writeEvents()
	})
}

// rateLimiter admits up to limit events per clock second. Once a second's
// budget is used, further checks in that second only read the full flag:
// they write nothing, so busy probes do not contend on a shared counter.
type rateLimiter struct {
	window atomic.Int64
	count  atomic.Int64
	full   atomic.Int64
}

func (r *rateLimiter) allow(now, limit int64) bool {
	if r.full.Load() == now {
		return false
	}
	if r.window.Load() != now {
		r.window.Store(now)
		r.count.Store(0)
	}
	if r.count.Add(1) > limit {
		r.full.Store(now)
		rateLimited.Add(1)
		return false
	}
	return true
}

// On reports whether the function's probe at index is active and still has
// budget this second. It makes no calls, so the Go compiler inlines it: an
// inactive or rate-limited probe inside a loop costs a few loads and
// compares, with no function call.
func (s *FunctionState) On(index int) bool {
	if s == nil || uint(index) >= uint(len(s.probes)) {
		return false
	}
	probe := s.probes[index]
	return probe != nil && probe.limiter.full.Load() != clock.Load()
}

// Begin starts one capture for the function's probe at index, or returns nil
// when that probe is inactive, over its rate, or the writer is backed up. A
// nil result means the generated code evaluates and encodes nothing.
// Generated code calls it only after On returns true.
func (s *FunctionState) Begin(index int) *Capture {
	if s != nil && uint(index) < uint(len(s.probes)) {
		if probe := s.probes[index]; probe != nil {
			return probe.begin()
		}
	}
	return nil
}

func (probe *probeState) begin() *Capture {
	if inUserCode.Load() != 0 {
		return nil // an application method is running for DynLog; see safeError
	}
	now := clock.Load()
	if !probe.limiter.allow(now, probe.config.rate) || !globalLimiter.allow(now, globalRate.Load()) {
		return nil
	}
	if len(eventQueue) >= cap(eventQueue) {
		droppedQueue.Add(1)
		return nil
	}
	capture := capturePool.Get().(*Capture)
	capture.start(probe)
	return capture
}

// Capture accumulates one event directly as JSON.
type Capture struct {
	probe  *probeState
	buf    []byte
	fields int
	nodes  int
	full   bool
}

var capturePool = sync.Pool{New: func() any { return &Capture{buf: make([]byte, 0, 2048)} }}

func (c *Capture) start(probe *probeState) {
	c.probe = probe
	c.fields = 0
	c.nodes = maxEventNodes
	c.full = false
	c.buf = append(c.buf[:0], `{"type":"dynlog_event","time":"`...)
	c.buf = time.Now().UTC().AppendFormat(c.buf, time.RFC3339Nano)
	c.buf = append(c.buf, `","probe_id":`...)
	c.buf = strconv.AppendUint(c.buf, probe.id, 10)
	c.buf = append(c.buf, instanceField...)
	c.buf = append(c.buf, `,"fields":{`...)
}

func releaseCapture(c *Capture) {
	c.probe = nil
	if cap(c.buf) > 2*maxEventBytes {
		return // let an unusually large buffer be collected
	}
	capturePool.Put(c)
}

// Want reports whether the operator selected this variable. The generated
// code calls it before evaluating the variable, so unselected values are
// never touched.
func (c *Capture) Want(name string) bool {
	if c.full || c.fields >= maxCapturedFields {
		return false
	}
	if c.probe.config.allFields {
		return true
	}
	_, ok := c.probe.config.fields[name]
	return ok
}

// Add encodes one variable into the event if the operator selected it.
func (c *Capture) Add(name string, value any) { c.add(name, value, 0) }

// AddOwned is Add for a variable the compiler proved is a map (or other
// value) created in this call and never handed to anything else, so no other
// goroutine can be writing it: its top-level map is encoded in full.
func (c *Capture) AddOwned(name string, value any) { c.add(name, value, modeOwnedTop) }

func (c *Capture) add(name string, value any, mode readMode) {
	if !c.Want(name) {
		return
	}
	if c.probe.config.trusted != nil {
		if _, ok := c.probe.config.trusted[name]; ok {
			mode |= modeTrusted
		}
	}
	start := len(c.buf)
	if c.fields > 0 {
		c.buf = append(c.buf, ',')
	}
	c.buf = appendQuoted(c.buf, name)
	c.buf = append(c.buf, ':')
	valueStart := len(c.buf)
	limit := valueStart + maxValueBytes
	if eventLimit := maxEventBytes - 16; limit > eventLimit {
		limit = eventLimit
	}
	c.buf = encodeValue(c.buf, value, limit, &c.nodes, mode)
	if len(c.buf) > maxEventBytes-16 {
		c.buf = c.buf[:start]
		c.full = true
		return
	}
	c.fields++
}

// Emit hands the finished event to the writer. It never blocks.
func (c *Capture) Emit() {
	c.buf = append(c.buf, "}}\n"...)
	select {
	case eventQueue <- c:
	default:
		droppedQueue.Add(1)
		releaseCapture(c)
	}
}
