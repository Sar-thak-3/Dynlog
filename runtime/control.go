package runtime

import (
	"bufio"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

// The control API switches probes on and off in a running process.
//
// Who may call it, and how:
//
//   - With no authentication configured, it listens on loopback only, and
//     every caller is "local" with the admin role (the v1 behaviour).
//   - DYNLOG_TOKEN: one shared bearer token, identity "token", role admin.
//   - DYNLOG_USERS_FILE: named users, one per line, "name role [token]".
//     Roles: viewer (read only), operator (switch probes on and off),
//     admin (also change the output and approve requests).
//   - DYNLOG_TLS_CERT and DYNLOG_TLS_KEY: serve HTTPS.
//   - DYNLOG_TLS_CLIENT_CA: also require a client certificate signed by this
//     CA (mutual TLS). The certificate's common name is the caller's identity;
//     its role comes from DYNLOG_USERS_FILE, or is admin if that file is unset.
//
// A non-loopback DYNLOG_ADDR is accepted only with TLS and authentication.
//
// DYNLOG_REQUIRE_APPROVAL=true makes every probe activation a request that a
// second person, with the admin role, must approve. Switching a probe off
// never needs approval.
//
// Every change, and every refused request, is written to the audit log
// (DYNLOG_AUDIT: stderr by default, or a file path).

type role int

const (
	roleNone role = iota
	roleViewer
	roleOperator
	roleAdmin
)

func (r role) String() string {
	switch r {
	case roleViewer:
		return "viewer"
	case roleOperator:
		return "operator"
	case roleAdmin:
		return "admin"
	}
	return "none"
}

func parseRole(s string) (role, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "viewer":
		return roleViewer, true
	case "operator":
		return roleOperator, true
	case "admin":
		return roleAdmin, true
	}
	return roleNone, false
}

type caller struct {
	name   string
	role   role
	remote string
}

type tokenUser struct {
	token []byte
	who   caller
}

type controlAPI struct {
	tokens          []tokenUser
	certRoles       map[string]role // certificate common name → role
	mtls            bool
	open            bool // no authentication: loopback only, everyone is "local" admin
	requireApproval bool
	outputDir       string // POST /v1/output may name files only inside this directory

	mu      sync.Mutex
	pending map[uint64]*approvalRequest // probe ID → request waiting for approval
}

// approvalRequest is a probe activation waiting for a second person.
type approvalRequest struct {
	ProbeID   uint64    `json:"id"`
	By        string    `json:"requested_by"`
	At        time.Time `json:"requested_at"`
	Fields    []string  `json:"fields,omitempty"`
	Rate      int64     `json:"rate,omitempty"`
	TTL       string    `json:"ttl,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	config    *probeConfig
}

// A request not approved within this time is dropped.
const approvalWindow = 15 * time.Minute

func startControlServer() {
	addr := strings.TrimSpace(os.Getenv("DYNLOG_ADDR"))
	if addr == "" {
		return
	}
	api, tlsConfig, err := newControlAPI(addr)
	if err != nil {
		log.Printf("DYNLOG: control API not started: %v", err)
		return
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           http.TimeoutHandler(api.routes(), 5*time.Second, "DynLog request timeout"),
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		ErrorLog: log.New(io.Discard, "", 0), // failed TLS handshakes from scanners are not worth a log line
	}
	go func() {
		var err error
		if tlsConfig != nil {
			err = server.ListenAndServeTLS("", "")
		} else {
			err = server.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("DYNLOG: control server failed: %v", err)
		}
	}()
}

func newControlAPI(addr string) (*controlAPI, *tls.Config, error) {
	api := &controlAPI{pending: map[uint64]*approvalRequest{}, certRoles: map[string]role{}}
	if token := os.Getenv("DYNLOG_TOKEN"); token != "" {
		api.tokens = append(api.tokens, tokenUser{token: []byte(token), who: caller{name: "token", role: roleAdmin}})
	}
	users := 0
	if path := strings.TrimSpace(os.Getenv("DYNLOG_USERS_FILE")); path != "" {
		n, err := api.loadUsers(path)
		if err != nil {
			return nil, nil, err
		}
		users = n
	}

	var tlsConfig *tls.Config
	certFile, keyFile := os.Getenv("DYNLOG_TLS_CERT"), os.Getenv("DYNLOG_TLS_KEY")
	if (certFile == "") != (keyFile == "") {
		return nil, nil, errors.New("set both DYNLOG_TLS_CERT and DYNLOG_TLS_KEY, or neither")
	}
	if certFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
		if caFile := os.Getenv("DYNLOG_TLS_CLIENT_CA"); caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, nil, fmt.Errorf("client CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, nil, fmt.Errorf("client CA %s: no PEM certificates", caFile)
			}
			tlsConfig.ClientCAs = pool
			tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
			api.mtls = true
		}
	} else if os.Getenv("DYNLOG_TLS_CLIENT_CA") != "" {
		return nil, nil, errors.New("DYNLOG_TLS_CLIENT_CA needs DYNLOG_TLS_CERT and DYNLOG_TLS_KEY")
	}

	authenticated := len(api.tokens) > 0 || api.mtls
	api.open = !authenticated
	if !isLoopbackAddress(addr) {
		if tlsConfig == nil || !authenticated {
			return nil, nil, fmt.Errorf("%s is not a loopback address: that needs TLS (DYNLOG_TLS_CERT, DYNLOG_TLS_KEY) and authentication (DYNLOG_TLS_CLIENT_CA, DYNLOG_USERS_FILE or DYNLOG_TOKEN)", addr)
		}
	}

	switch strings.ToLower(strings.TrimSpace(os.Getenv("DYNLOG_REQUIRE_APPROVAL"))) {
	case "", "0", "false", "no":
	default:
		// Approval means a second, different person: one shared token or an
		// unauthenticated API cannot tell two people apart.
		if !api.mtls && users < 2 {
			return nil, nil, errors.New("DYNLOG_REQUIRE_APPROVAL needs named callers: DYNLOG_USERS_FILE with at least two users, or client certificates (DYNLOG_TLS_CLIENT_CA)")
		}
		api.requireApproval = true
	}

	if dir := strings.TrimSpace(os.Getenv("DYNLOG_OUTPUT_DIR")); dir != "" {
		abs, err := filepath.Abs(dir)
		if err == nil {
			abs, err = filepath.EvalSymlinks(abs)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("DYNLOG_OUTPUT_DIR: %w", err)
		}
		api.outputDir = abs
	}
	return api, tlsConfig, nil
}

// loadUsers reads "name role [token]" lines. A user without a token can
// only authenticate with a client certificate whose common name is name.
func (api *controlAPI) loadUsers(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("DYNLOG_USERS_FILE: %w", err)
	}
	defer f.Close()
	n := 0
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		parts := strings.Fields(text)
		if len(parts) < 2 || len(parts) > 3 {
			return 0, fmt.Errorf("%s:%d: want \"name role [token]\"", path, line)
		}
		r, ok := parseRole(parts[1])
		if !ok {
			return 0, fmt.Errorf("%s:%d: role %q: want viewer, operator or admin", path, line, parts[1])
		}
		api.certRoles[parts[0]] = r
		if len(parts) == 3 {
			api.tokens = append(api.tokens, tokenUser{token: []byte(parts[2]), who: caller{name: parts[0], role: r}})
		}
		n++
	}
	return n, scanner.Err()
}

// identify works out who is calling. It never says why a token failed.
func (api *controlAPI) identify(r *http.Request) (caller, bool) {
	remote := r.RemoteAddr
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.PeerCertificates) > 0 {
		name := r.TLS.PeerCertificates[0].Subject.CommonName
		if len(api.certRoles) == 0 {
			return caller{name: name, role: roleAdmin, remote: remote}, true // the CA is the whole policy
		}
		if role, ok := api.certRoles[name]; ok {
			return caller{name: name, role: role, remote: remote}, true
		}
		return caller{name: name, remote: remote}, false
	}
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		for _, user := range api.tokens {
			if subtle.ConstantTimeCompare([]byte(token), user.token) == 1 {
				who := user.who
				who.remote = remote
				return who, true
			}
		}
	}
	if api.open {
		return caller{name: "local", role: roleAdmin, remote: remote}, true
	}
	return caller{remote: remote}, false
}

// allow checks the caller's role, answers 401/403 itself, and audits refusals.
func (api *controlAPI) allow(w http.ResponseWriter, r *http.Request, need role) (caller, bool) {
	who, ok := api.identify(r)
	if !ok {
		writeAudit(auditRecord{Action: "denied", Who: who.name, Remote: who.remote, Request: r.Method + " " + r.URL.Path, Error: "not authenticated"})
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return who, false
	}
	if who.role < need {
		writeAudit(auditRecord{Action: "denied", Who: who.name, Role: who.role.String(), Remote: who.remote, Request: r.Method + " " + r.URL.Path, Error: "needs role " + need.String()})
		http.Error(w, fmt.Sprintf("forbidden: %s has role %s; this needs %s", who.name, who.role, need), http.StatusForbidden)
		return who, false
	}
	return who, true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into) == nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (api *controlAPI) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := api.allow(w, r, roleViewer); ok {
			writeJSON(w, http.StatusOK, stats())
		}
	})
	mux.HandleFunc("GET /v1/probes", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := api.allow(w, r, roleViewer); !ok {
			return
		}
		response := stats()
		response["active"] = activeProbes()
		response["pending"] = api.pendingList()
		response["require_approval"] = api.requireApproval
		writeJSON(w, http.StatusOK, response)
	})
	mux.HandleFunc("POST /v1/probes", api.postProbe)
	mux.HandleFunc("GET /v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := api.allow(w, r, roleViewer); ok {
			writeJSON(w, http.StatusOK, map[string]any{"pending": api.pendingList()})
		}
	})
	mux.HandleFunc("POST /v1/approvals", api.postApproval)
	mux.HandleFunc("GET /v1/output", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := api.allow(w, r, roleViewer); ok {
			writeJSON(w, http.StatusOK, currentOutput.Load())
		}
	})
	mux.HandleFunc("POST /v1/output", api.postOutput)
	return mux
}

func (api *controlAPI) postProbe(w http.ResponseWriter, r *http.Request) {
	who, ok := api.allow(w, r, roleOperator)
	if !ok {
		return
	}
	var request struct {
		ID      uint64   `json:"id"`
		Enabled bool     `json:"enabled"`
		Fields  []string `json:"fields"`
		Rate    int64    `json:"rate"`
		TTL     string   `json:"ttl"`
	}
	if !decodeJSON(w, r, &request) || request.ID == 0 {
		http.Error(w, `expected JSON {"id": <non-zero>, "enabled": true|false, "fields": ["name", "map!", ...], "rate": <events/sec>, "ttl": "15m"}`, http.StatusBadRequest)
		return
	}
	if !probeInBinary(request.ID) {
		// Usually a manifest from a different build than the one running here.
		http.Error(w, fmt.Sprintf("probe %d is not in this binary (instance %s): use the manifest built with the running version", request.ID, instanceName), http.StatusNotFound)
		return
	}
	record := auditRecord{Who: who.name, Role: who.role.String(), Remote: who.remote, ProbeID: request.ID}
	if !request.Enabled {
		api.mu.Lock()
		delete(api.pending, request.ID)
		api.mu.Unlock()
		setProbeConfig(request.ID, nil)
		record.Action = "probe_off"
		writeAudit(record)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var ttl time.Duration
	if request.TTL != "" {
		var err error
		if ttl, err = time.ParseDuration(request.TTL); err != nil || ttl <= 0 {
			http.Error(w, `ttl must be a positive duration such as "30s", "15m" or "2h"`, http.StatusBadRequest)
			return
		}
	}
	config, err := newProbeConfig(request.Fields, request.Fields != nil, request.Rate, ttl)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	config.by = who.name
	record.Fields, record.Rate, record.TTL = request.Fields, request.Rate, request.TTL

	if api.requireApproval {
		now := time.Now()
		pending := &approvalRequest{ProbeID: request.ID, By: who.name, At: now, Fields: request.Fields, Rate: request.Rate, TTL: request.TTL, ExpiresAt: now.Add(approvalWindow), config: config}
		api.mu.Lock()
		api.pending[request.ID] = pending // a newer request for the same probe replaces the older one
		api.mu.Unlock()
		record.Action = "probe_requested"
		writeAudit(record)
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "pending_approval", "request": pending})
		return
	}
	setProbeConfig(request.ID, config)
	record.Action = "probe_on"
	writeAudit(record)
	w.WriteHeader(http.StatusNoContent)
}

func (api *controlAPI) postApproval(w http.ResponseWriter, r *http.Request) {
	who, ok := api.allow(w, r, roleAdmin)
	if !ok {
		return
	}
	var request struct {
		ID      uint64 `json:"id"`
		Approve *bool  `json:"approve"`
	}
	if !decodeJSON(w, r, &request) || request.ID == 0 || request.Approve == nil {
		http.Error(w, `expected JSON {"id": <probe id>, "approve": true|false}`, http.StatusBadRequest)
		return
	}
	api.mu.Lock()
	pending := api.pending[request.ID]
	if pending != nil && time.Now().After(pending.ExpiresAt) {
		delete(api.pending, request.ID)
		pending = nil
	}
	if pending != nil && pending.By == who.name {
		api.mu.Unlock()
		writeAudit(auditRecord{Action: "denied", Who: who.name, Role: who.role.String(), Remote: who.remote, ProbeID: request.ID, Request: "approve", Error: "cannot approve own request"})
		http.Error(w, "a request must be approved by someone other than its requester", http.StatusForbidden)
		return
	}
	if pending != nil {
		delete(api.pending, request.ID)
	}
	api.mu.Unlock()
	if pending == nil {
		http.Error(w, fmt.Sprintf("no pending request for probe %d on instance %s (expired, already decided, or never made)", request.ID, instanceName), http.StatusNotFound)
		return
	}
	record := auditRecord{Who: who.name, Role: who.role.String(), Remote: who.remote, ProbeID: request.ID, RequestedBy: pending.By, Fields: pending.Fields, Rate: pending.Rate, TTL: pending.TTL}
	if *request.Approve {
		pending.config.by = pending.By + " (approved by " + who.name + ")"
		setProbeConfig(request.ID, pending.config)
		record.Action = "probe_approved"
	} else {
		record.Action = "probe_rejected"
	}
	writeAudit(record)
	w.WriteHeader(http.StatusNoContent)
}

func (api *controlAPI) postOutput(w http.ResponseWriter, r *http.Request) {
	who, ok := api.allow(w, r, roleAdmin)
	if !ok {
		return
	}
	var request struct {
		Output string `json:"output"`
	}
	if !decodeJSON(w, r, &request) || strings.TrimSpace(request.Output) == "" {
		http.Error(w, `expected JSON {"output": "stderr" | "stdout" | "separate" | "/path/to/events.jsonl"}`, http.StatusBadRequest)
		return
	}
	record := auditRecord{Action: "output", Who: who.name, Role: who.role.String(), Remote: who.remote, Output: request.Output}
	if err := api.outputAllowed(request.Output); err != nil {
		record.Action, record.Error = "denied", err.Error()
		writeAudit(record)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	target, err := SetOutput(request.Output)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeAudit(record)
	writeJSON(w, http.StatusOK, target)
}

// outputAllowed limits what the API may point events at. The named streams
// and the default file are always allowed; any other file only inside
// DYNLOG_OUTPUT_DIR. Without that, the API could make the process append to
// any file it can write. (Start-up settings, which come from whoever deploys
// the process, are not limited.)
func (api *controlAPI) outputAllowed(spec string) error {
	switch strings.TrimSpace(spec) {
	case "stderr", "stdout", "shared", "separate":
		return nil
	}
	if api.outputDir == "" {
		return errors.New("the control API can only choose stderr, stdout or separate; to allow files, start the service with DYNLOG_OUTPUT_DIR")
	}
	path, err := filepath.Abs(strings.TrimPrefix(strings.TrimSpace(spec), "file:"))
	if err != nil {
		return err
	}
	// Resolve symlinks in the directory part, so a link cannot lead outside.
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("output directory: %w", err)
	}
	if rel, err := filepath.Rel(api.outputDir, dir); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("output files must be inside %s", api.outputDir)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("output file must not be a symlink")
	}
	return nil
}

func (api *controlAPI) pendingList() []*approvalRequest {
	api.mu.Lock()
	defer api.mu.Unlock()
	now := time.Now()
	list := make([]*approvalRequest, 0, len(api.pending))
	for id, p := range api.pending {
		if now.After(p.ExpiresAt) {
			delete(api.pending, id)
			continue
		}
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].At.Before(list[j].At) })
	return list
}

func activeProbes() []map[string]any {
	registryMu.Lock()
	defer registryMu.Unlock()
	list := make([]map[string]any, 0, len(active))
	for id, state := range active {
		fields := make([]string, 0, len(state.config.fields))
		for name := range state.config.fields {
			if _, trusted := state.config.trusted[name]; trusted {
				name += "!"
			}
			fields = append(fields, name)
		}
		sort.Strings(fields)
		entry := map[string]any{"id": id, "all_fields": state.config.allFields, "fields": fields, "rate": state.config.rate, "since": state.since}
		if state.config.by != "" {
			entry["by"] = state.config.by
		}
		if !state.expires.IsZero() {
			entry["expires_at"] = state.expires
			entry["expires_in"] = time.Until(state.expires).Round(time.Second).String()
		}
		list = append(list, entry)
	}
	return list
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

// ---- instance identity -------------------------------------------------

// instanceName tells events and audit records from different servers apart:
// DYNLOG_INSTANCE, or the host name (in Kubernetes, the pod name).
var (
	instanceName  string
	instanceField []byte // `,"instance":"<name>"`, appended to every event
)

func configureInstance() {
	instanceName = strings.TrimSpace(os.Getenv("DYNLOG_INSTANCE"))
	if instanceName == "" {
		instanceName, _ = os.Hostname()
	}
	if instanceName == "" {
		instanceName = "unknown"
	}
	instanceField = appendQuoted(append([]byte(nil), `,"instance":`...), instanceName)
}

// buildInfo identifies the running build, so an operator can check that a
// manifest matches it.
func buildInfo() map[string]string {
	info := map[string]string{}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return info
	}
	info["go"] = bi.GoVersion
	info["module"] = bi.Main.Path
	info["version"] = bi.Main.Version
	for _, setting := range bi.Settings {
		switch setting.Key {
		case "vcs.revision":
			info["revision"] = setting.Value
		case "vcs.modified":
			info["modified"] = setting.Value
		}
	}
	return info
}

// ---- audit log ---------------------------------------------------------

type auditRecord struct {
	Type        string   `json:"type"`
	Time        string   `json:"time"`
	Instance    string   `json:"instance"`
	Action      string   `json:"action"`
	Who         string   `json:"who,omitempty"`
	Role        string   `json:"role,omitempty"`
	Remote      string   `json:"remote,omitempty"`
	ProbeID     uint64   `json:"probe_id,omitempty"`
	RequestedBy string   `json:"requested_by,omitempty"`
	Fields      []string `json:"fields,omitempty"`
	Rate        int64    `json:"rate,omitempty"`
	TTL         string   `json:"ttl,omitempty"`
	Output      string   `json:"output,omitempty"`
	Request     string   `json:"request,omitempty"`
	Error       string   `json:"error,omitempty"`
}

var (
	auditMu  sync.Mutex
	auditOut io.Writer = os.Stderr
)

// configureAudit picks where audit records go: DYNLOG_AUDIT is stderr
// (default), stdout, or a file path (appended, mode 0600). Audit records are
// written synchronously and never dropped; they happen only on changes.
func configureAudit() {
	spec := strings.TrimSpace(os.Getenv("DYNLOG_AUDIT"))
	switch spec {
	case "", "stderr":
		auditOut = os.Stderr
	case "stdout":
		auditOut = os.Stdout
	default:
		f, err := os.OpenFile(spec, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			log.Printf("DYNLOG: cannot open audit log %q (%v); writing audit records to stderr", spec, err)
			auditOut = os.Stderr
			return
		}
		auditOut = f
	}
}

func writeAudit(record auditRecord) {
	record.Type = "dynlog_audit"
	record.Time = time.Now().UTC().Format(time.RFC3339Nano)
	record.Instance = instanceName
	line, err := json.Marshal(record)
	if err != nil {
		return
	}
	line = append(line, '\n')
	auditMu.Lock()
	defer auditMu.Unlock()
	_, _ = auditOut.Write(line)
}
