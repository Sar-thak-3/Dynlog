package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// A centralised probe list lets every copy of a service (every pod, task or
// instance, including ones started later) run the same probes. Each copy
// reads the list at start-up and every DYNLOG_PROBES_POLL, and switches its
// probes on and off to match:
//
//	DYNLOG_PROBES_SOURCE=/etc/dynlog/probes.json        a file (e.g. a mounted Kubernetes ConfigMap)
//	DYNLOG_PROBES_SOURCE=http://localhost:2772/...      a URL (e.g. the AWS AppConfig Agent, S3)
//	DYNLOG_PROBES_POLL=10s
//
// The list:
//
//	{"probes": [
//	  {"id": 15977944886733033697, "build": "a1b2c3d4e5f6",
//	   "fields": ["user", "email"], "rate": 50,
//	   "expires_at": "2026-12-25T10:30:00Z",
//	   "location": "services/auth.go:71", "function": "SignIn"}
//	]}
//
//   - build: optional. If set, only binaries built with that build ID (see
//     the manifest's build_id) apply the entry, so during a rolling deploy old
//     and new pods never apply each other's probes.
//   - expires_at: optional absolute time. A copy that starts later runs the
//     probe only for the time left. Without it, the probe stays on while it is
//     listed (DYNLOG_DEFAULT_TTL does not apply to listed probes).
//   - location, function: for people reading the list; ignored here.
//
// If the list cannot be read, the probes stay as they are and the error is
// logged once; the next successful read reconciles again.

// buildID is set at build time (dynlog build adds -ldflags -X).
var buildID string

type sourceEntry struct {
	ID        uint64    `json:"id"`
	Build     string    `json:"build,omitempty"`
	Fields    []string  `json:"fields,omitempty"`
	Rate      int64     `json:"rate,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Location  string    `json:"location,omitempty"`
	Function  string    `json:"function,omitempty"`
}

type sourceList struct {
	Probes []sourceEntry `json:"probes"`
}

// sourceBy marks probes this file switched on, so reconciliation only ever
// switches off what it switched on itself.
const sourceBy = "probe list"

const maxSourceBytes = 1 << 20 // the Kubernetes ConfigMap limit

type probeSource struct {
	location string
	poll     time.Duration
	client   *http.Client
	token    string

	mu        sync.Mutex
	applied   map[uint64]string // probe ID → fingerprint of the entry applied
	lastRead  time.Time
	lastError string
	listed    int // entries for this build, after the last successful read
}

var currentSource *probeSource

func configureSource() {
	location := strings.TrimSpace(os.Getenv("DYNLOG_PROBES_SOURCE"))
	if location == "" {
		return
	}
	poll := 10 * time.Second
	if v := strings.TrimSpace(os.Getenv("DYNLOG_PROBES_POLL")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Second {
			poll = d
		} else {
			log.Printf("DYNLOG: ignoring DYNLOG_PROBES_POLL=%q: want a duration of at least 1s", v)
		}
	}
	src := &probeSource{
		location: location,
		poll:     poll,
		client:   &http.Client{Timeout: 5 * time.Second},
		token:    os.Getenv("DYNLOG_PROBES_SOURCE_TOKEN"),
		applied:  map[uint64]string{},
	}
	currentSource = src
	// The first read happens now, during start-up, so a new pod has its
	// probes before it serves its first request. Functions register after
	// this package's init and pick up the probes then.
	src.reconcile(2 * time.Second)
	go func() {
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		for range ticker.C {
			src.reconcile(0)
		}
	}()
}

func (s *probeSource) read(timeout time.Duration) ([]byte, error) {
	if !strings.HasPrefix(s.location, "http://") && !strings.HasPrefix(s.location, "https://") {
		data, err := os.ReadFile(s.location)
		if err != nil {
			return nil, err
		}
		if len(data) > maxSourceBytes {
			return nil, fmt.Errorf("probe list is larger than %d bytes", maxSourceBytes)
		}
		return data, nil
	}
	client := s.client
	if timeout > 0 {
		client = &http.Client{Timeout: timeout}
	}
	req, err := http.NewRequest(http.MethodGet, s.location, nil)
	if err != nil {
		return nil, err
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", s.location, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSourceBytes {
		return nil, fmt.Errorf("probe list is larger than %d bytes", maxSourceBytes)
	}
	return data, nil
}

func parseSource(data []byte) (sourceList, error) {
	var list sourceList
	if len(strings.TrimSpace(string(data))) == 0 {
		return list, nil // an empty file or ConfigMap key: no probes
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return list, fmt.Errorf("probe list is not valid JSON: %w", err)
	}
	for _, e := range list.Probes {
		if e.ID == 0 {
			return list, errors.New("probe list entry without an id")
		}
	}
	return list, nil
}

// reconcile reads the list once and makes this process's probes match it.
func (s *probeSource) reconcile(timeout time.Duration) {
	data, err := s.read(timeout)
	var list sourceList
	if err == nil {
		list, err = parseSource(data)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.lastError != err.Error() {
			log.Printf("DYNLOG: cannot read probe list %s (keeping current probes): %v", s.location, err)
		}
		s.lastError = err.Error()
		return
	}
	if s.lastError != "" {
		log.Printf("DYNLOG: probe list %s is readable again", s.location)
	}
	s.lastError = ""
	s.lastRead = time.Now()

	now := time.Now()
	desired := map[uint64]sourceEntry{}
	for _, e := range list.Probes {
		if e.Build != "" && e.Build != buildID {
			continue // another build's probe: its ID means nothing here
		}
		if !e.ExpiresAt.IsZero() && !e.ExpiresAt.After(now) {
			continue
		}
		desired[e.ID] = e
	}
	s.listed = len(desired)

	for id, e := range desired {
		fingerprint := entryFingerprint(e)
		if s.applied[id] == fingerprint && listedProbeActive(id) {
			continue
		}
		var ttl time.Duration
		if !e.ExpiresAt.IsZero() {
			ttl = time.Until(e.ExpiresAt)
		}
		config, err := newProbeConfig(e.Fields, len(e.Fields) > 0, e.Rate, ttl)
		if err != nil {
			log.Printf("DYNLOG: probe list entry %d: %v", id, err)
			continue
		}
		config.by = sourceBy
		config.noDefaultTTL = true // a listed probe stays on while listed
		setProbeConfig(id, config)
		s.applied[id] = fingerprint
		writeAudit(auditRecord{Action: "probe_on", Who: sourceBy, ProbeID: id, Fields: e.Fields, Rate: e.Rate, TTL: ttlText(e.ExpiresAt), Request: s.location})
	}
	for id := range s.applied {
		if _, still := desired[id]; still {
			continue
		}
		delete(s.applied, id)
		if switchOffIfListed(id) {
			writeAudit(auditRecord{Action: "probe_off", Who: sourceBy, ProbeID: id, Request: s.location})
		}
	}
}

func entryFingerprint(e sourceEntry) string {
	fields := append([]string(nil), e.Fields...)
	sort.Strings(fields)
	return fmt.Sprintf("%v|%d|%s", fields, e.Rate, e.ExpiresAt.UTC().Format(time.RFC3339Nano))
}

func ttlText(expires time.Time) string {
	if expires.IsZero() {
		return ""
	}
	return "until " + expires.UTC().Format(time.RFC3339)
}

// listedProbeActive reports whether the probe is on and still the list's.
func listedProbeActive(id uint64) bool {
	registryMu.Lock()
	defer registryMu.Unlock()
	state := active[id]
	return state != nil && state.config.by == sourceBy
}

// switchOffIfListed switches a probe off only if the list switched it on.
// A probe an operator switched on through the API is left alone.
func switchOffIfListed(id uint64) bool {
	registryMu.Lock()
	state := active[id]
	registryMu.Unlock()
	if state == nil || state.config.by != sourceBy {
		return false
	}
	setProbeConfig(id, nil)
	return true
}

func sourceStats() map[string]any {
	s := currentSource
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{"source": s.location, "poll": s.poll.String(), "probes": s.listed}
	if !s.lastRead.IsZero() {
		out["last_read"] = s.lastRead.UTC().Format(time.RFC3339)
	}
	if s.lastError != "" {
		out["error"] = s.lastError
	}
	return out
}
