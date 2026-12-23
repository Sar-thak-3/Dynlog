package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer collects writer output; the writer goroutine and tests share it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var testOutput = &lockedBuffer{}

func TestMain(m *testing.M) {
	// before any probe starts the writer
	currentOutput.Store(&outputTarget{Spec: "test", Mode: "separate", w: testOutput})
	os.Exit(m.Run())
}

var nextID uint64 = 1_000_000

// newFunction registers a fake instrumented function with n probes.
func newFunction(n int) (*Gate, []uint64) {
	ids := make([]uint64, n)
	for i := range ids {
		nextID++
		ids[i] = nextID
	}
	nextID++
	return RegisterFunction(nextID, ids), ids
}

func TestFunctionGateTracksProbeActivation(t *testing.T) {
	gate, ids := newFunction(3)
	if gate.Enabled() || gate.Load() != nil {
		t.Fatal("gate should start disabled")
	}
	SetProbe(ids[1], true)
	if !gate.Enabled() {
		t.Fatal("gate should enable when one of its probes is active")
	}
	state := gate.Load()
	if state.Begin(0) != nil || state.Begin(2) != nil {
		t.Fatal("inactive probes in an active function must return nil")
	}
	if c := state.Begin(1); c == nil {
		t.Fatal("active probe should start a capture")
	} else {
		releaseCapture(c)
	}
	SetProbe(ids[1], false)
	if gate.Enabled() {
		t.Fatal("gate should disable after its last probe is disabled")
	}
	var nilState *FunctionState
	if nilState.Begin(0) != nil {
		t.Fatal("Begin on a nil state must return nil")
	}
}

func TestCaptureSelectsOnlyRequestedFields(t *testing.T) {
	gate, ids := newFunction(1)
	if err := SetProbeFields(ids[0], []string{"balance"}); err != nil {
		t.Fatal(err)
	}
	defer SetProbe(ids[0], false)
	c := gate.Load().Begin(0)
	if !c.Want("balance") || c.Want("req") {
		t.Fatal("only the selected field should be wanted")
	}
	releaseCapture(c)
}

func TestEventIsOneCleanJSONLine(t *testing.T) {
	gate, ids := newFunction(1)
	SetProbe(ids[0], true)
	defer SetProbe(ids[0], false)

	c := gate.Load().Begin(0)
	c.Add("balance", int64(4700))
	c.Add("note", "line\nbreak \"quoted\"")
	c.Emit()

	marker := `"probe_id":` + jsonNumber(ids[0])
	line := waitForLine(t, marker)
	var event struct {
		Type    string         `json:"type"`
		ProbeID uint64         `json:"probe_id"`
		Time    time.Time      `json:"time"`
		Fields  map[string]any `json:"fields"`
	}
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		t.Fatalf("event is not valid JSON: %v\n%s", err, line)
	}
	if event.Type != "dynlog_event" || event.ProbeID != ids[0] || event.Fields["balance"] != float64(4700) || event.Fields["note"] != "line\nbreak \"quoted\"" {
		t.Fatalf("unexpected event: %+v", event)
	}
	if !strings.HasPrefix(line, `{"type":"dynlog_event"`) {
		t.Fatalf("event line should start with the type marker: %s", line)
	}
}

func jsonNumber(n uint64) string { b, _ := json.Marshal(n); return string(b) }

func waitForLine(t *testing.T, contains string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(testOutput.String(), "\n") {
			if strings.Contains(line, contains) {
				return line
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no event line containing %s in output:\n%s", contains, testOutput.String())
	return ""
}

func TestRateLimitSkipsWorkOverBudget(t *testing.T) {
	gate, ids := newFunction(1)
	if err := setProbe(ids[0], nil, false, 5); err != nil {
		t.Fatal(err)
	}
	defer SetProbe(ids[0], false)
	clock.Store(time.Now().Unix() + 1000) // a fresh second, independent of the ticker
	admitted := 0
	for i := 0; i < 100; i++ {
		if c := gate.Load().Begin(0); c != nil {
			admitted++
			releaseCapture(c)
		}
	}
	if admitted != 5 {
		t.Fatalf("admitted %d events in one second, want 5", admitted)
	}
	clock.Add(1)
	if c := gate.Load().Begin(0); c == nil {
		t.Fatal("budget should refill in the next second")
	} else {
		releaseCapture(c)
	}
}

type account struct {
	ID        int64
	Name      string
	CreatedAt time.Time
	Err       error
	Tags      map[string]int
	Next      *account
	password  string // unexported: must not be captured
}

func encodeForTest(v any) string {
	nodes := maxEventNodes
	return string(encodeValue(nil, v, maxValueBytes, &nodes, 0))
}

func TestEncodeValue(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	a := &account{ID: 7, Name: "alice", CreatedAt: created, Err: errors.New("boom"), Tags: map[string]int{"x": 1}, password: "secret"}
	a.Next = a // cycle
	got := encodeForTest(a)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, got)
	}
	if strings.Contains(got, "secret") || strings.Contains(got, "password") {
		t.Fatalf("unexported field leaked: %s", got)
	}
	for _, want := range []string{`"ID":7`, `"Name":"alice"`, `"CreatedAt":"2026-01-02T03:04:05Z"`, `"Err":"boom"`, `"Tags":{"$map":1}`, `"Next":"<cycle>"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

func TestEncodeStaysValidUnderLimits(t *testing.T) {
	type node struct {
		Children [32]*node
		Value    string
	}
	root := &node{Value: strings.Repeat("é", 2000)}
	for i := range root.Children {
		root.Children[i] = &node{}
		for j := range root.Children[i].Children {
			root.Children[i].Children[j] = &node{Value: strings.Repeat("x", 600)}
		}
	}
	got := encodeForTest(root)
	if !json.Valid([]byte(got)) {
		t.Fatalf("output is not valid JSON:\n%.400s", got)
	}
	if len(got) > maxValueBytes+maxStringLength+64 {
		t.Fatalf("value size %d exceeds the per-value budget", len(got))
	}
	if !strings.Contains(got, "<max-") || !strings.Contains(got, "<truncated>") {
		t.Fatalf("expected limit markers in %.300s", got)
	}
}

func TestEncodePanicBecomesPlaceholder(t *testing.T) {
	got := encodeForTest(panicky{})
	if got != `"<error: Error() panicked>"` {
		t.Fatalf("got %s", got)
	}
}

// recursiveError's Error method fires a probe that captures the error itself,
// like an instrumented Error() method capturing its receiver.
type recursiveError struct{ state *FunctionState }

func (e recursiveError) Error() string {
	if c := e.state.Begin(0); c != nil {
		c.Add("e", e)
		c.Emit()
	}
	return "recursive"
}

func TestInstrumentedErrorMethodDoesNotRecurse(t *testing.T) {
	gate, ids := newFunction(1)
	SetProbe(ids[0], true)
	defer SetProbe(ids[0], false)
	clock.Store(time.Now().Unix() + 2000)
	got := encodeForTest(recursiveError{state: gate.Load()})
	if got != `"recursive"` {
		t.Fatalf("got %s", got)
	}
}

type panicky struct{}

func (panicky) Error() string { panic("bad") }

// --- Benchmarks: the cost of each path the generated code can take. ---

// A function with no active probe: the per-call gate check.
func BenchmarkGateDisabled(b *testing.B) {
	gate, _ := newFunction(4)
	for i := 0; i < b.N; i++ {
		if gate.Enabled() {
			b.Fatal("unexpected")
		}
	}
}

// Another probe in the same function is on; this one is off (e.g. in a loop).
func BenchmarkProbeInactiveInActiveFunction(b *testing.B) {
	gate, ids := newFunction(4)
	SetProbe(ids[0], true)
	defer SetProbe(ids[0], false)
	state := gate.Load()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if state.Begin(2) != nil {
			b.Fatal("unexpected")
		}
	}
}

// The probe is on but has used its budget for this second.
func BenchmarkProbeRateLimited(b *testing.B) {
	gate, ids := newFunction(1)
	_ = setProbe(ids[0], nil, false, 1)
	defer SetProbe(ids[0], false)
	state := gate.Load()
	if c := state.Begin(0); c != nil {
		releaseCapture(c)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if c := state.Begin(0); c != nil {
				releaseCapture(c)
			}
		}
	})
}

// Encoding a realistic record into an event (the admitted path).
func BenchmarkCaptureEncode(b *testing.B) {
	gate, ids := newFunction(1)
	_ = setProbe(ids[0], nil, false, 1<<40)
	defer SetProbe(ids[0], false)
	previous := globalRate.Swap(1 << 40)
	defer globalRate.Store(previous)
	user := &account{ID: 42, Name: "user-42", CreatedAt: time.Now(), Tags: map[string]int{"a": 1, "b": 2}}
	state := gate.Load()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c := state.Begin(0)
		if c == nil {
			continue
		}
		c.Add("user", user)
		c.Add("balance", int64(4700))
		releaseCapture(c)
	}
}

// slowWriter stands in for a shared stream whose reader has fallen behind.
type slowWriter struct {
	lockedBuffer
	delay time.Duration
}

func (s *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.lockedBuffer.Write(p)
}

func TestSetOutputSwitchesDestination(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/events.jsonl"
	target, err := SetOutput(path)
	if err != nil || target.Mode != "separate" || target.Path != path {
		t.Fatalf("SetOutput(file) = %+v, %v", target, err)
	}
	defer SetOutput("stderr")
	gate, ids := newFunction(1)
	SetProbe(ids[0], true)
	defer SetProbe(ids[0], false)
	clock.Store(time.Now().Unix() + 3000)
	c := gate.Load().Begin(0)
	c.Add("x", 1)
	c.Emit()
	Flush()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"fields":{"x":1}`) {
		t.Fatalf("event not written to the new file: %q", data)
	}
	if _, err := SetOutput(dir + "/missing/dir/events.jsonl"); err == nil {
		t.Fatal("an unopenable path should be rejected")
	}
}

func TestSharedOutputBacksOffWhenReaderIsSlow(t *testing.T) {
	slow := &slowWriter{delay: 80 * time.Millisecond}
	done := make(chan struct{})
	outputRequests <- outputRequest{target: &outputTarget{Spec: "stderr", Mode: "shared", w: slow}, done: done}
	<-done
	defer SetOutput("stderr")
	gate, ids := newFunction(1)
	_ = setProbe(ids[0], nil, false, 1<<40)
	defer SetProbe(ids[0], false)
	clock.Store(time.Now().Unix() + 4000)
	before := droppedBackoff.Load()
	for i := 0; i < 50; i++ {
		if c := gate.Load().Begin(0); c != nil {
			c.Add("i", i)
			c.Emit()
		}
		time.Sleep(2 * time.Millisecond)
	}
	Flush()
	if droppedBackoff.Load() == before {
		t.Fatal("expected DynLog to back off a slow shared stream")
	}
}
