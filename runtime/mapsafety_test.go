package runtime

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func encodeMode(v any, mode readMode) string {
	nodes := maxEventNodes
	return string(encodeValue(nil, v, maxValueBytes, &nodes, mode))
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	if !json.Valid([]byte(got)) {
		t.Fatalf("not valid JSON: %s", got)
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

// withTimeout fails the test instead of hanging when an encode deadlocks.
func withTimeout(t *testing.T, f func() string) string {
	t.Helper()
	done := make(chan string, 1)
	go func() { done <- f() }()
	select {
	case got := <-done:
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("encoding did not finish: deadlock")
		return ""
	}
}

type unguarded struct {
	Name  string
	Index map[string]int
}

type guarded struct {
	mu       sync.Mutex
	Name     string
	Count    int
	Sessions map[string]int
	Err      error
}

type rwGuarded struct {
	mu   sync.RWMutex
	Data map[string]int
}

func TestMapShowsOnlyItsSizeByDefault(t *testing.T) {
	m := map[string]int{"a": 1, "b": 2}
	mustContain(t, encodeMode(m, 0), `{"$map":2}`)
	mustContain(t, encodeMode(&unguarded{Name: "x", Index: m}, 0), `"Name":"x"`, `"Index":{"$map":2}`)
	if got := encodeMode(map[string]int(nil), 0); got != "null" {
		t.Fatalf("nil map: %s", got)
	}
}

func TestOwnedMapShowsItsOwnContentsOnly(t *testing.T) {
	mustContain(t, encodeMode(map[string]int{"a": 1}, modeOwnedTop), `{"a":1}`)
	// A map stored inside an owned map may be shared: only its size.
	nested := map[string]any{"inner": map[string]int{"x": 1}, "n": 3}
	mustContain(t, encodeMode(nested, modeOwnedTop), `"inner":{"$map":1}`, `"n":3`)
	// "Owned" is about the variable's own map; a struct reached from it is not owned.
	mustContain(t, encodeMode(&unguarded{Index: map[string]int{"k": 1}}, modeOwnedTop), `"Index":{"$map":1}`)
}

func TestTrustedVariableShowsEveryMap(t *testing.T) {
	nested := map[string]any{"inner": map[string]int{"x": 1}}
	mustContain(t, encodeMode(nested, modeTrusted), `"inner":{"x":1}`)
	mustContain(t, encodeMode(&unguarded{Index: map[string]int{"k": 1}}, modeTrusted), `"Index":{"k":1}`)
}

func TestTrustedFieldSelectionThroughProbe(t *testing.T) {
	gate, ids := newFunction(1)
	if err := setProbe(ids[0], []string{"params!", "other"}, true, 0); err != nil {
		t.Fatal(err)
	}
	defer SetProbe(ids[0], false)
	c := gate.Load().Begin(0)
	if c == nil {
		t.Fatal("probe not admitted")
	}
	c.Add("params", map[string]string{"device": "ios"})
	c.Add("other", map[string]string{"k": "v"})
	got := string(c.buf)
	releaseCapture(c)
	if !strings.Contains(got, `"params":{"device":"ios"}`) || !strings.Contains(got, `"other":{"$map":1}`) {
		t.Fatalf("params! should show contents, other only its size: %s", got)
	}
	if err := setProbe(ids[0], []string{"!"}, true, 0); err == nil {
		t.Fatal(`"!" alone must be rejected`)
	}
}

func TestSyncMapShowsContents(t *testing.T) {
	var sm sync.Map
	sm.Store("a", 1)
	sm.Store("inner", map[string]int{"x": 1})
	got := encodeMode(&sm, 0)
	if !syncMapRangeSafe {
		mustContain(t, got, `{"$sync_map":true}`)
		return
	}
	// The sync.Map is safe to read; the plain map stored inside it is not.
	mustContain(t, got, `"a":1`, `"inner":{"$map":1}`)
}

func TestStructWithFreeLockShowsMapsAndReleasesTheLock(t *testing.T) {
	g := &guarded{Name: "auth", Count: 2, Sessions: map[string]int{"u1": 1}}
	got := withTimeout(t, func() string { return encodeMode(g, 0) })
	mustContain(t, got, `"Name":"auth"`, `"Sessions":{"u1":1}`)
	if !g.mu.TryLock() {
		t.Fatal("DynLog did not release the application's lock")
	}
	g.mu.Unlock()
}

func TestStructWithBusyLockReadsOnlySafeValues(t *testing.T) {
	// The probe sits inside the application's locked section: TryLock fails,
	// and DynLog must neither wait (deadlock) nor read the maps.
	g := &guarded{Name: "auth", Count: 2, Sessions: map[string]int{"u1": 1}, Err: errors.New("x")}
	g.mu.Lock()
	defer g.mu.Unlock()
	got := withTimeout(t, func() string { return encodeMode(g, 0) })
	mustContain(t, got, `"Count":2`, `"Sessions":{"$map":1,"locked":true}`, `"Name":{"$len":4,"locked":true}`, `"Err":"<locked>"`)
}

func TestRWMutexLetsReadersShare(t *testing.T) {
	r := &rwGuarded{Data: map[string]int{"k": 1}}
	r.mu.RLock() // another reader: DynLog can read alongside it
	mustContain(t, withTimeout(t, func() string { return encodeMode(r, 0) }), `"Data":{"k":1}`)
	r.mu.RUnlock()
	r.mu.Lock() // a writer: DynLog must not read
	mustContain(t, withTimeout(t, func() string { return encodeMode(r, 0) }), `"Data":{"$map":1,"locked":true}`)
	r.mu.Unlock()
}

// selfLockingError takes its owner's lock in Error(), as application code may.
type selfLockingError struct{ owner *guarded }

func (e selfLockingError) Error() string {
	e.owner.mu.Lock()
	defer e.owner.mu.Unlock()
	return "locked error"
}

func TestNoApplicationCodeRunsWhileHoldingItsLock(t *testing.T) {
	g := &guarded{Sessions: map[string]int{}}
	g.Err = selfLockingError{owner: g}
	got := withTimeout(t, func() string { return encodeMode(g, 0) })
	mustContain(t, got, `"Err":"<runtime.selfLockingError>"`)
}

func TestPointerInsideLockedStructIsNotGuardedByThatLock(t *testing.T) {
	type holder struct {
		mu    sync.Mutex
		Child *unguarded
	}
	h := &holder{Child: &unguarded{Index: map[string]int{"k": 1}}}
	mustContain(t, withTimeout(t, func() string { return encodeMode(h, 0) }), `"Index":{"$map":1}`)
}
