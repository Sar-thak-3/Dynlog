package runtime

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// captureAudit sends audit records to a buffer for the duration of a test.
func captureAudit(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	auditMu.Lock()
	previous := auditOut
	auditOut = buf
	auditMu.Unlock()
	t.Cleanup(func() {
		auditMu.Lock()
		auditOut = previous
		auditMu.Unlock()
	})
	return buf
}

func clearControlEnv(t *testing.T) {
	for _, key := range []string{"DYNLOG_TOKEN", "DYNLOG_USERS_FILE", "DYNLOG_TLS_CERT", "DYNLOG_TLS_KEY", "DYNLOG_TLS_CLIENT_CA", "DYNLOG_REQUIRE_APPROVAL", "DYNLOG_OUTPUT_DIR"} {
		t.Setenv(key, "")
	}
}

func usersFile(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "users")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestAPI(t *testing.T, addr string) *controlAPI {
	t.Helper()
	api, _, err := newControlAPI(addr)
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func call(t *testing.T, api *controlAPI, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	api.routes().ServeHTTP(w, r)
	return w
}

func isActive(id uint64) bool {
	registryMu.Lock()
	defer registryMu.Unlock()
	return active[id] != nil
}

func TestProbeTTLSwitchesItOff(t *testing.T) {
	audit := captureAudit(t)
	gate, ids := newFunction(1)
	config, err := newProbeConfig(nil, false, 0, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	setProbeConfig(ids[0], config)
	if !gate.Enabled() {
		t.Fatal("probe should be on")
	}
	deadline := time.Now().Add(2 * time.Second)
	for gate.Enabled() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if gate.Enabled() || isActive(ids[0]) {
		t.Fatal("probe still on after its TTL")
	}
	if !strings.Contains(audit.String(), `"action":"probe_expired"`) {
		t.Fatalf("no expiry audit record: %s", audit.String())
	}
}

func TestReenabledProbeKeepsItsNewTTL(t *testing.T) {
	captureAudit(t)
	_, ids := newFunction(1)
	short, _ := newProbeConfig(nil, false, 0, 30*time.Millisecond)
	setProbeConfig(ids[0], short)
	noTTL, _ := newProbeConfig(nil, false, 0, 0)
	setProbeConfig(ids[0], noTTL) // switched on again, without a TTL
	time.Sleep(100 * time.Millisecond)
	if !isActive(ids[0]) {
		t.Fatal("the old TTL switched off the newer activation")
	}
	SetProbe(ids[0], false)
}

func TestRolesLimitWhatCallersCanDo(t *testing.T) {
	clearControlEnv(t)
	audit := captureAudit(t)
	t.Setenv("DYNLOG_USERS_FILE", usersFile(t, "# name role token", "vera viewer v-token", "otto operator o-token", "ada admin a-token"))
	api := newTestAPI(t, "127.0.0.1:0")
	_, ids := newFunction(1)
	on := `{"id":` + jsonNumber(ids[0]) + `,"enabled":true,"fields":["x"],"ttl":"1m"}`

	if w := call(t, api, "GET", "/v1/probes", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", w.Code)
	}
	if w := call(t, api, "GET", "/v1/probes", "wrong", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", w.Code)
	}
	if w := call(t, api, "GET", "/v1/probes", "v-token", ""); w.Code != http.StatusOK {
		t.Errorf("viewer reading: %d", w.Code)
	}
	if w := call(t, api, "POST", "/v1/probes", "v-token", on); w.Code != http.StatusForbidden {
		t.Errorf("viewer switching a probe on: %d", w.Code)
	}
	if w := call(t, api, "POST", "/v1/probes", "o-token", on); w.Code != http.StatusNoContent {
		t.Errorf("operator switching a probe on: %d %s", w.Code, w.Body)
	}
	if w := call(t, api, "POST", "/v1/output", "o-token", `{"output":"stdout"}`); w.Code != http.StatusForbidden {
		t.Errorf("operator changing output: %d", w.Code)
	}
	w := call(t, api, "GET", "/v1/probes", "a-token", "")
	if !strings.Contains(w.Body.String(), `"by":"otto"`) || !strings.Contains(w.Body.String(), `"expires_in"`) {
		t.Errorf("listing should show who and when it expires: %s", w.Body)
	}
	if w := call(t, api, "POST", "/v1/probes", "o-token", `{"id":`+jsonNumber(ids[0])+`,"enabled":false}`); w.Code != http.StatusNoContent {
		t.Errorf("operator switching off: %d", w.Code)
	}
	log := audit.String()
	for _, want := range []string{`"action":"denied"`, `"action":"probe_on","who":"otto","role":"operator"`, `"ttl":"1m"`, `"action":"probe_off","who":"otto"`} {
		if !strings.Contains(log, want) {
			t.Errorf("audit log missing %s:\n%s", want, log)
		}
	}
}

func TestUnknownProbeIsReported(t *testing.T) {
	clearControlEnv(t)
	captureAudit(t)
	api := newTestAPI(t, "127.0.0.1:0")
	w := call(t, api, "POST", "/v1/probes", "", `{"id":424242,"enabled":true}`)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "not in this binary") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestApprovalNeedsASecondPerson(t *testing.T) {
	clearControlEnv(t)
	audit := captureAudit(t)
	t.Setenv("DYNLOG_USERS_FILE", usersFile(t, "otto operator o-token", "ada admin a-token", "bob admin b-token"))
	t.Setenv("DYNLOG_REQUIRE_APPROVAL", "true")
	api := newTestAPI(t, "127.0.0.1:0")
	gate, ids := newFunction(1)
	id := jsonNumber(ids[0])

	w := call(t, api, "POST", "/v1/probes", "a-token", `{"id":`+id+`,"enabled":true,"fields":["x"]}`)
	if w.Code != http.StatusAccepted || gate.Enabled() {
		t.Fatalf("request should wait for approval: %d %s", w.Code, w.Body)
	}
	if w := call(t, api, "POST", "/v1/approvals", "a-token", `{"id":`+id+`,"approve":true}`); w.Code != http.StatusForbidden {
		t.Errorf("approving your own request: %d", w.Code)
	}
	if w := call(t, api, "POST", "/v1/approvals", "o-token", `{"id":`+id+`,"approve":true}`); w.Code != http.StatusForbidden {
		t.Errorf("an operator approving: %d", w.Code)
	}
	if w := call(t, api, "POST", "/v1/approvals", "b-token", `{"id":`+id+`,"approve":true}`); w.Code != http.StatusNoContent {
		t.Fatalf("second admin approving: %d %s", w.Code, w.Body)
	}
	if !gate.Enabled() {
		t.Fatal("approved probe is not on")
	}
	if w := call(t, api, "POST", "/v1/approvals", "b-token", `{"id":`+id+`,"approve":true}`); w.Code != http.StatusNotFound {
		t.Errorf("approving twice: %d", w.Code)
	}
	// Switching off never waits for approval, and clears pending requests.
	call(t, api, "POST", "/v1/probes", "o-token", `{"id":`+id+`,"enabled":true}`)
	if w := call(t, api, "POST", "/v1/probes", "o-token", `{"id":`+id+`,"enabled":false}`); w.Code != http.StatusNoContent || gate.Enabled() {
		t.Fatalf("switch off: %d", w.Code)
	}
	if w := call(t, api, "GET", "/v1/approvals", "o-token", ""); !strings.Contains(w.Body.String(), `"pending":[]`) {
		t.Errorf("switching off should drop the pending request: %s", w.Body)
	}
	if !strings.Contains(audit.String(), `"action":"probe_approved","who":"bob"`) || !strings.Contains(audit.String(), `"requested_by":"ada"`) {
		t.Errorf("audit log: %s", audit.String())
	}
}

func TestApprovalRefusedWithoutNamedCallers(t *testing.T) {
	clearControlEnv(t)
	t.Setenv("DYNLOG_TOKEN", "shared")
	t.Setenv("DYNLOG_REQUIRE_APPROVAL", "true")
	if _, _, err := newControlAPI("127.0.0.1:0"); err == nil {
		t.Fatal("one shared token cannot tell two people apart; approval must be refused")
	}
}

func TestOutputPathsAreLimitedToTheOutputDir(t *testing.T) {
	clearControlEnv(t)
	captureAudit(t)
	api := newTestAPI(t, "127.0.0.1:0")
	outside := filepath.Join(t.TempDir(), "x.jsonl")
	if err := api.outputAllowed(outside); err == nil {
		t.Fatal("without DYNLOG_OUTPUT_DIR, file paths must be refused")
	}
	for _, mode := range []string{"stderr", "stdout", "separate"} {
		if err := api.outputAllowed(mode); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
	}

	dir := t.TempDir()
	t.Setenv("DYNLOG_OUTPUT_DIR", dir)
	api = newTestAPI(t, "127.0.0.1:0")
	if err := api.outputAllowed(filepath.Join(dir, "events.jsonl")); err != nil {
		t.Errorf("inside the dir: %v", err)
	}
	for _, bad := range []string{outside, filepath.Join(dir, "..", "escape.jsonl"), "/etc/passwd"} {
		if err := api.outputAllowed(bad); err == nil {
			t.Errorf("%s should be refused", bad)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Dir(outside), link); err == nil {
		if err := api.outputAllowed(filepath.Join(link, "x.jsonl")); err == nil {
			t.Error("a symlink leading outside the dir should be refused")
		}
	}
	if w := call(t, api, "POST", "/v1/output", "", `{"output":"`+outside+`"}`); w.Code != http.StatusForbidden {
		t.Errorf("API: %d %s", w.Code, w.Body)
	}
}

// ---- TLS ---------------------------------------------------------------

type testPKI struct {
	dir                          string
	ca                           *x509.Certificate
	caKey                        *ecdsa.PrivateKey
	serverCert, serverKey, caPEM string
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	p := &testPKI{dir: t.TempDir()}
	p.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &p.caKey.PublicKey, p.caKey)
	p.ca, _ = x509.ParseCertificate(der)
	p.caPEM = p.write(t, "ca.pem", "CERTIFICATE", der)
	p.serverCert, p.serverKey = p.issue(t, "server", x509.ExtKeyUsageServerAuth)
	return p
}

func (p *testPKI) write(t *testing.T, name, kind string, der []byte) string {
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (p *testPKI) issue(t *testing.T, cn string, usage x509.ExtKeyUsage) (certFile, keyFile string) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	return p.write(t, cn+".pem", "CERTIFICATE", der), p.write(t, cn+".key", "EC PRIVATE KEY", keyDER)
}

func TestNonLoopbackNeedsTLSAndAuth(t *testing.T) {
	clearControlEnv(t)
	pki := newTestPKI(t)
	if _, _, err := newControlAPI("0.0.0.0:6069"); err == nil {
		t.Error("plain HTTP on all interfaces must be refused")
	}
	t.Setenv("DYNLOG_TLS_CERT", pki.serverCert)
	t.Setenv("DYNLOG_TLS_KEY", pki.serverKey)
	if _, _, err := newControlAPI("0.0.0.0:6069"); err == nil {
		t.Error("TLS without authentication on all interfaces must be refused")
	}
	t.Setenv("DYNLOG_TOKEN", "secret")
	if _, _, err := newControlAPI("0.0.0.0:6069"); err != nil {
		t.Errorf("TLS + token should be accepted: %v", err)
	}
}

func TestMutualTLSIdentifiesCallerByCertificate(t *testing.T) {
	clearControlEnv(t)
	audit := captureAudit(t)
	pki := newTestPKI(t)
	t.Setenv("DYNLOG_TLS_CERT", pki.serverCert)
	t.Setenv("DYNLOG_TLS_KEY", pki.serverKey)
	t.Setenv("DYNLOG_TLS_CLIENT_CA", pki.caPEM)
	t.Setenv("DYNLOG_USERS_FILE", usersFile(t, "alice operator", "victor viewer"))
	api, tlsConfig, err := newControlAPI("0.0.0.0:6069")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(api.routes())
	server.TLS = tlsConfig
	server.StartTLS()
	defer server.Close()

	client := func(cn string) *http.Client {
		roots := x509.NewCertPool()
		roots.AddCert(pki.ca)
		config := &tls.Config{RootCAs: roots}
		if cn != "" {
			certFile, keyFile := pki.issue(t, cn, x509.ExtKeyUsageClientAuth)
			pair, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				t.Fatal(err)
			}
			config.Certificates = []tls.Certificate{pair}
		}
		return &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 5 * time.Second}
	}
	_, ids := newFunction(1)
	body := func() *bytes.Reader {
		return bytes.NewReader([]byte(`{"id":` + jsonNumber(ids[0]) + `,"enabled":true,"ttl":"1m"}`))
	}

	if _, err := client("").Get(server.URL + "/health"); err == nil {
		t.Error("a client without a certificate must be refused")
	}
	if resp, err := client("victor").Post(server.URL+"/v1/probes", "application/json", body()); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("viewer certificate switching a probe on: %v %v", resp, err)
	}
	resp, err := client("alice").Post(server.URL+"/v1/probes", "application/json", body())
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("operator certificate: %v %v", resp, err)
	}
	if resp, err := client("mallory").Get(server.URL + "/health"); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a valid certificate with no user entry: %v %v", resp, err)
	}
	if !strings.Contains(audit.String(), `"action":"probe_on","who":"alice","role":"operator"`) {
		t.Errorf("audit: %s", audit.String())
	}
	SetProbe(ids[0], false)
}

func TestEventsCarryTheInstanceName(t *testing.T) {
	gate, ids := newFunction(1)
	_ = setProbe(ids[0], []string{"x"}, true, 0)
	defer SetProbe(ids[0], false)
	c := gate.Load().Begin(0)
	if c == nil {
		t.Fatal("not admitted")
	}
	c.Add("x", 1)
	line := append(c.buf, "}}"...)
	var event struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(line, &event); err != nil || event.Instance != instanceName || event.Instance == "" {
		t.Fatalf("instance %q in %s (%v)", event.Instance, line, err)
	}
	releaseCapture(c)
}
