package runtime

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testSource(t *testing.T, location string) *probeSource {
	t.Helper()
	captureAudit(t)
	return &probeSource{location: location, poll: time.Second, client: &http.Client{Timeout: time.Second}, applied: map[uint64]string{}}
}

func writeList(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func activeConfig(id uint64) *probeState {
	registryMu.Lock()
	defer registryMu.Unlock()
	return active[id]
}

func withBuildID(t *testing.T, id string) {
	previous := buildID
	buildID = id
	t.Cleanup(func() { buildID = previous })
}

func TestProbeListSwitchesProbesOnAndOff(t *testing.T) {
	withBuildID(t, "build-a")
	path := filepath.Join(t.TempDir(), "probes.json")
	src := testSource(t, path)
	gate, ids := newFunction(4)
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	writeList(t, path, fmt.Sprintf(`{"probes":[
		{"id":%d,"fields":["user","email"],"rate":7,"expires_at":%q,"location":"auth.go:71"},
		{"id":%d,"build":"build-a"},
		{"id":%d,"build":"build-b"},
		{"id":%d,"expires_at":%q}
	]}`, ids[0], future, ids[1], ids[2], ids[3], past))
	src.reconcile(0)

	first := activeConfig(ids[0])
	if first == nil || first.config.rate != 7 || len(first.config.fields) != 2 || first.config.by != sourceBy {
		t.Fatalf("entry 0 not applied as listed: %+v", first)
	}
	if first.expires.IsZero() || time.Until(first.expires) < 59*time.Minute {
		t.Errorf("entry 0 should expire at its expires_at, got %v", first.expires)
	}
	if activeConfig(ids[1]) == nil {
		t.Error("an entry for this build should be on")
	}
	if activeConfig(ids[2]) != nil {
		t.Error("an entry for another build must be ignored")
	}
	if activeConfig(ids[3]) != nil {
		t.Error("an expired entry must be ignored")
	}
	if !gate.Enabled() {
		t.Fatal("gate should be open")
	}

	// Removing entries from the list switches them off.
	writeList(t, path, `{"probes":[]}`)
	src.reconcile(0)
	if activeConfig(ids[0]) != nil || activeConfig(ids[1]) != nil || gate.Enabled() {
		t.Fatal("probes removed from the list are still on")
	}
}

func TestProbeListDoesNotTouchProbesSwitchedOnThroughTheAPI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probes.json")
	src := testSource(t, path)
	_, ids := newFunction(1)
	writeList(t, path, fmt.Sprintf(`{"probes":[{"id":%d}]}`, ids[0]))
	src.reconcile(0)
	// An operator takes the probe over through the API ...
	config, _ := newProbeConfig([]string{"x"}, true, 0, 0)
	config.by = "otto"
	setProbeConfig(ids[0], config)
	// ... then it is removed from the list: the operator's probe stays.
	writeList(t, path, `{"probes":[]}`)
	src.reconcile(0)
	if state := activeConfig(ids[0]); state == nil || state.config.by != "otto" {
		t.Fatalf("an API probe was switched off by the list: %+v", state)
	}
	SetProbe(ids[0], false)
}

func TestProbeListChangesAreApplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probes.json")
	src := testSource(t, path)
	_, ids := newFunction(1)
	writeList(t, path, fmt.Sprintf(`{"probes":[{"id":%d,"fields":["a"]}]}`, ids[0]))
	src.reconcile(0)
	writeList(t, path, fmt.Sprintf(`{"probes":[{"id":%d,"fields":["a","b"],"rate":3}]}`, ids[0]))
	src.reconcile(0)
	state := activeConfig(ids[0])
	if state == nil || len(state.config.fields) != 2 || state.config.rate != 3 {
		t.Fatalf("change not applied: %+v", state)
	}
	// A listed probe switched off by hand comes back on the next read: the list wins.
	SetProbe(ids[0], false)
	src.reconcile(0)
	if activeConfig(ids[0]) == nil {
		t.Fatal("a listed probe should be switched on again")
	}
	writeList(t, path, `{"probes":[]}`)
	src.reconcile(0)
}

func TestUnreadableProbeListKeepsCurrentProbes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probes.json")
	src := testSource(t, path)
	_, ids := newFunction(1)
	writeList(t, path, fmt.Sprintf(`{"probes":[{"id":%d}]}`, ids[0]))
	src.reconcile(0)
	writeList(t, path, `{"probes":[ broken`)
	src.reconcile(0)
	if activeConfig(ids[0]) == nil {
		t.Fatal("a broken list must not switch probes off")
	}
	if stats := sourceStatsFor(src); !strings.Contains(fmt.Sprint(stats["error"]), "not valid JSON") {
		t.Errorf("the error should be reported: %v", stats)
	}
	os.Remove(path)
	src.reconcile(0)
	if activeConfig(ids[0]) == nil {
		t.Fatal("a missing list must not switch probes off")
	}
	SetProbe(ids[0], false)
}

func sourceStatsFor(s *probeSource) map[string]any {
	previous := currentSource
	currentSource = s
	defer func() { currentSource = previous }()
	return sourceStats()
}

func TestListedProbeWithoutExpiryIgnoresDefaultTTL(t *testing.T) {
	previous := defaultTTL
	defaultTTL = 50 * time.Millisecond
	defer func() { defaultTTL = previous }()
	path := filepath.Join(t.TempDir(), "probes.json")
	src := testSource(t, path)
	_, ids := newFunction(1)
	writeList(t, path, fmt.Sprintf(`{"probes":[{"id":%d}]}`, ids[0]))
	src.reconcile(0)
	time.Sleep(120 * time.Millisecond)
	if activeConfig(ids[0]) == nil {
		t.Fatal("a listed probe without expires_at must stay on while listed")
	}
	writeList(t, path, `{"probes":[]}`)
	src.reconcile(0)
}

func TestProbeListOverHTTP(t *testing.T) {
	var body atomic.Value
	body.Store(`{"probes":[]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, body.Load())
	}))
	defer server.Close()
	src := testSource(t, server.URL+"/probes.json")
	_, ids := newFunction(1)
	body.Store(fmt.Sprintf(`{"probes":[{"id":%d}]}`, ids[0]))

	src.reconcile(0)
	if activeConfig(ids[0]) != nil {
		t.Fatal("without the token the list must not be applied")
	}
	src.token = "s3cret"
	src.reconcile(0)
	if activeConfig(ids[0]) == nil {
		t.Fatal("HTTP list not applied")
	}
	body.Store(`{"probes":[]}`)
	src.reconcile(0)
	if activeConfig(ids[0]) != nil {
		t.Fatal("HTTP list removal not applied")
	}
}

// A new pod reads the list during start-up, before its instrumented
// functions register; they must start with the listed probes on.
func TestFunctionsRegisteredAfterTheListGetItsProbes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probes.json")
	src := testSource(t, path)
	id := uint64(time.Now().UnixNano())
	writeList(t, path, fmt.Sprintf(`{"probes":[{"id":%d}]}`, id))
	src.reconcile(0)
	gate := RegisterFunction(id+1, []uint64{id})
	if !gate.Enabled() {
		t.Fatal("a function registered after the list was read does not have its probe")
	}
	writeList(t, path, `{"probes":[]}`)
	src.reconcile(0)
	if gate.Enabled() {
		t.Fatal("not switched off after removal")
	}
}
