//go:build !race

// These tests read maps while other goroutines write them, which is exactly
// what DynLog must survive. Reading a map's length is a race the race
// detector reports (correctly: the value may be stale), although it cannot
// crash, so the tests are left out of -race runs.

package runtime

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// Before map protection, each of these crashed the process within
// milliseconds with "fatal error: concurrent map iteration and map write".
func TestCaptureSurvivesConcurrentMapWrites(t *testing.T) {
	g := &guarded{Sessions: map[string]int{}}
	plain := &unguarded{Index: map[string]int{}}
	var sm sync.Map
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // other requests: write under the lock, as correct code does
		defer wg.Done()
		keys := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			g.mu.Lock()
			g.Sessions[keys[i%len(keys)]] = i
			g.mu.Unlock()
			plain.Index[keys[i%len(keys)]] = i // unguarded writes: still must not crash the reader
			sm.Store(keys[i%len(keys)], i)
		}
	}()

	shown, busy := 0, 0
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, v := range []any{g, g.Sessions, plain, plain.Index, &sm} {
			got := encodeMode(v, 0)
			if !json.Valid([]byte(got)) {
				t.Fatalf("invalid JSON: %s", got)
			}
		}
		if got := encodeMode(g, 0); strings.Contains(got, `"locked":true`) {
			busy++
		} else {
			shown++
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("guarded struct: contents shown %d times, lock busy %d times", shown, busy)
	if shown == 0 {
		t.Error("the lock was never free; expected to show contents at least once")
	}
}
