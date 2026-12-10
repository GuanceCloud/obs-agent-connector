package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testToken = "local-test-token-32-characters-long"
const testTrace = "11111111111111111111111111111111"

func nativeRequest(includeChat bool) []byte {
	attr := func(k string, v any) map[string]any {
		kind := "stringValue"
		switch v.(type) {
		case int:
			kind = "intValue"
		}
		return map[string]any{"key": k, "value": map[string]any{kind: v}}
	}
	span := func(id, parent, op string, start, end int, attrs ...map[string]any) map[string]any {
		attrs = append(attrs, attr("gen_ai.operation.name", op))
		return map[string]any{"traceId": testTrace, "spanId": id, "parentSpanId": parent, "name": op, "startTimeUnixNano": fmt.Sprint(1700000000000000000 + start), "endTimeUnixNano": fmt.Sprint(1700000000000000000 + end), "attributes": attrs}
	}
	spans := []any{span("bbbbbbbbbbbbbbbb", "", "invoke_agent", 0, 1000, attr("gen_ai.conversation.id", "session-1"), attr("github.copilot.turn_count", 1))}
	if includeChat {
		spans = append(spans,
			span("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", 100, 500, attr("gen_ai.request.model", "offline-test-model"), attr("gen_ai.provider.name", "local"), attr("gen_ai.usage.input_tokens", 11), attr("gen_ai.usage.output_tokens", 7), attr("gen_ai.input.messages", `[{"role":"user","parts":[{"type":"text","content":"hello"}]}]`)),
			span("dddddddddddddddd", "cccccccccccccccc", "execute_tool", 600, 800, attr("gen_ai.tool.name", "read_file"), attr("gen_ai.tool.call.id", "call-1"), attr("gen_ai.tool.call.arguments", `{"path":"test.txt","password":"private"}`)))
	}
	return encoded(map[string]any{"resourceSpans": []any{map[string]any{"resource": map[string]any{"attributes": []any{attr("service.name", "copilot-cli")}}, "scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "github.copilot", "version": "offline-test"}, "spans": spans}}}}})
}

func openTest(t *testing.T, o Options) *Receiver {
	t.Helper()
	if o.StateDir == "" {
		o.StateDir = t.TempDir()
	}
	o.Config.Enabled = true
	o.Config.Receiver.Enabled = true
	o.Config.Receiver.Token = testToken
	o.SettleDelay = -1
	r, e := Open(o)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}
func post(t *testing.T, r *Receiver, path string, body []byte, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Obs-Copilot-Token", token)
	req.Header.Set("X-Obs-Copilot-Entrypoint", "vscode")
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, req)
	return w
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func fakeConfig() config.Config {
	return config.Config{Transport: transport.Config{Endpoint: "http://localhost.invalid", TracePath: "v1/traces", MetricsPath: "v1/metrics"}}
}

func TestMemoryProtobufDedupAndNoRestartRecovery(t *testing.T) {
	var traceCalls, metricCalls int
	var ids []string
	tokenMetric := false
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		g, e := gzip.NewReader(req.Body)
		if e != nil {
			t.Fatal(e)
		}
		body, e := io.ReadAll(g)
		_ = g.Close()
		if e != nil {
			t.Fatal(e)
		}
		if strings.HasSuffix(req.URL.Path, "traces") {
			traceCalls++
			decoded, e := proto.DecodeExportTraceServiceRequest(body)
			if e != nil {
				t.Fatal(e)
			}
			for _, rs := range decoded.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						ids = append(ids, hex.EncodeToString(s.SpanID))
					}
				}
			}
			if strings.Contains(string(body), "private") {
				t.Fatal("secret reached protobuf")
			}
		} else {
			metricCalls++
			decoded, e := proto.DecodeExportMetricsServiceRequest(body)
			if e != nil {
				t.Fatal(e)
			}
			for _, rm := range decoded.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					for _, m := range sm.Metrics {
						tokenMetric = tokenMetric || m.Name == "gen_ai.client.token.usage"
					}
				}
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
	})}
	r := openTest(t, Options{HTTPClient: client, Config: fakeConfig()})
	body := nativeRequest(true)
	for i := 0; i < 2; i++ {
		if w := post(t, r, "/v1/traces", body, testToken); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if e := r.ProcessOnce(); e != nil {
		t.Fatal(e)
	}
	if e := r.ProcessOnce(); e != nil {
		t.Fatal(e)
	}
	if traceCalls != 1 || metricCalls != 1 || !tokenMetric {
		t.Fatal(traceCalls, metricCalls, tokenMetric)
	}
	for _, id := range []string{"bbbbbbbbbbbbbbbb", "cccccccccccccccc", "dddddddddddddddd"} {
		if !strings.Contains(strings.Join(ids, ","), id) {
			t.Fatal("missing stable native ID", id, ids)
		}
	}
	if len(r.batches) != 0 || len(r.traces) != 0 || r.stats.Duplicates.Load() != 3 {
		t.Fatal("completed memory state not released")
	}
	entries, e := os.ReadDir(r.o.StateDir)
	if e != nil {
		t.Fatal(e)
	}
	for _, entry := range entries {
		if entry.Name() != "receiver.lock" {
			t.Fatal("business data written to disk", entry.Name())
		}
	}
	state := r.o.StateDir
	_ = r.Close()
	r = openTest(t, Options{StateDir: state, HTTPClient: client, Config: fakeConfig()})
	if len(r.seen) != 0 || r.used != 0 {
		t.Fatal("unexpected restart recovery")
	}
	if e := r.ProcessOnce(); e != nil {
		t.Fatal(e)
	}
	if traceCalls != 1 {
		t.Fatal("restart replayed previous records")
	}
}
func TestSignalRetriesAreFiniteAndSuccessIsNotReplayed(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var traces, metrics int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status := 200
		if strings.HasSuffix(req.URL.Path, "traces") {
			traces++
		} else {
			metrics++
			status = 503
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})}
	r := openTest(t, Options{HTTPClient: client, Config: fakeConfig(), Now: func() time.Time { return now }})
	if w := post(t, r, "/v1/traces", nativeRequest(true), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	for i := 0; i < 5; i++ {
		if e := r.ProcessOnce(); e != nil {
			t.Fatal(e)
		}
		now = now.Add(3 * time.Second)
	}
	if traces != 1 || metrics != 3 || len(r.batches) != 0 || r.stats.DroppedMetricBatches.Load() != 1 || r.stats.DroppedTraceBatches.Load() != 0 {
		t.Fatal("unbounded or repeated successful signal", traces, metrics)
	}
	if r.stats.DroppedSpans.Load() != 0 {
		t.Fatal("metric failure counted as lost spans")
	}
}
func TestBatchDeadlineDropsWithoutAnExtraAttempt(t *testing.T) {
	now := time.Unix(1800000000, 0)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { calls++; return nil, fmt.Errorf("offline") })}
	r := openTest(t, Options{HTTPClient: client, Config: fakeConfig(), Now: func() time.Time { return now }})
	if w := post(t, r, "/v1/traces", nativeRequest(true), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	now = now.Add(31 * time.Second)
	if _, e := r.uploadOne(); e != nil {
		t.Fatal(e)
	}
	if calls != 0 || len(r.batches) != 0 || r.stats.DroppedSpans.Load() != 3 {
		t.Fatal("expired batch was sent or retained", calls)
	}
}
func TestCapacityIncompleteTTLAndBoundedDedup(t *testing.T) {
	r := openTest(t, Options{MemoryMaxBytes: 100})
	if w := post(t, r, "/v1/traces", nativeRequest(true), testToken); w.Code != 503 {
		t.Fatal(w.Code)
	}
	if r.used != 0 || len(r.seen) != 0 {
		t.Fatal("refused memory request took ownership")
	}
	if w := post(t, r, "/v1/traces", nativeRequest(true), "wrong"); w.Code != 401 {
		t.Fatal(w.Code)
	}
	now := time.Unix(1800000000, 0)
	r = openTest(t, Options{IncompleteTTL: time.Second, DedupTTL: time.Second, Now: func() time.Time { return now }})
	if w := post(t, r, "/v1/traces", nativeRequest(false), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	now = now.Add(2 * time.Second)
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	if len(r.traces) != 0 || r.stats.IncompleteSpans.Load() != 1 || r.stats.DroppedSpans.Load() != 1 {
		t.Fatal("incomplete data not dropped after TTL")
	}
	now = now.Add(2 * time.Second)
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	if len(r.seen) != 0 || r.used != 0 {
		t.Fatal("dedup did not expire")
	}
}
func TestPartialSuccessIsNotReplayed(t *testing.T) {
	traces := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := "{}"
		if strings.HasSuffix(req.URL.Path, "traces") {
			traces++
			body = `{"partialSuccess":{"rejectedSpans":"1"}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	r := openTest(t, Options{HTTPClient: client, Config: fakeConfig()})
	if w := post(t, r, "/v1/traces", nativeRequest(true), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	for i := 0; i < 3; i++ {
		if e := r.ProcessOnce(); e != nil {
			t.Fatal(e)
		}
	}
	if traces != 1 || r.stats.DroppedTraceBatches.Load() != 1 {
		t.Fatal("partial acceptance replayed")
	}
	for _, tc := range []struct {
		body []byte
		want uint64
		bad  bool
	}{{nil, 0, false}, {[]byte{10, 2, 8, 3}, 3, false}, {[]byte{10, 2, 8}, 0, true}, {[]byte(`{"partialSuccess":{"rejectedDataPoints":2}}`), 2, false}} {
		n, e := rejectedCount(tc.body, "")
		if n != tc.want || (e != nil) != tc.bad {
			t.Fatal(tc, n, e)
		}
	}
}
func TestNewTurnSurvivesOldSessionAnchorTTL(t *testing.T) {
	now := time.Unix(1800000000, 0)
	r := openTest(t, Options{IncompleteTTL: time.Minute, Now: func() time.Time { return now }})
	var request map[string]any
	_ = json.Unmarshal(nativeRequest(true), &request)
	rs := request["resourceSpans"].([]any)[0].(map[string]any)
	scope := rs["scopeSpans"].([]any)[0].(map[string]any)
	spans := scope["spans"].([]any)
	root := spans[0].(map[string]any)
	anchor := map[string]any{"traceId": testTrace, "spanId": "aaaaaaaaaaaaaaaa", "name": "vscode.agent_host.session", "startTimeUnixNano": "1700000000000000000", "endTimeUnixNano": "1700000000000000001"}
	scope["spans"] = []any{anchor}
	if w := post(t, r, "/v1/traces", encoded(request), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	now = now.Add(2 * time.Minute)
	root["parentSpanId"] = "aaaaaaaaaaaaaaaa"
	scope["spans"] = spans
	if w := post(t, r, "/v1/traces", encoded(request), testToken); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	if len(r.batches) != 1 || r.stats.IncompleteSpans.Load() != 0 {
		t.Fatal("old session anchor expired a fresh complete turn")
	}
}
func TestConfigDisableAndDeletionFailClosed(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	write := func(enabled bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"enabled": enabled, "captureContent": "none", "receiver": map[string]any{"token": testToken, "enabled": true}})
		if e := os.WriteFile(file, body, 0600); e != nil {
			t.Fatal(e)
		}
		at := time.Now().Add(time.Second)
		_ = os.Chtimes(file, at, at)
	}
	write(true)
	cfg := config.Resolve(config.ResolveOptions{ConfigFile: file})
	r := openTest(t, Options{Config: cfg, ConfigFile: file})
	write(false)
	if w := post(t, r, "/v1/traces", nativeRequest(true), testToken); w.Code != 503 {
		t.Fatal("disabled receiver accepted data", w.Code)
	}
	_ = os.Remove(file)
	if r.config().Enabled {
		t.Fatal("deleted config enabled daemon")
	}
}

func TestTLSColdStartAndManagedStop(t *testing.T) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Copilot local test"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	if err := os.WriteFile(cert, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	r := openTest(t, Options{CertFile: cert, KeyFile: keyFile, Address: "127.0.0.1:0"})
	done := make(chan error, 1)
	go func() { err := r.Run(context.Background()); _ = r.Close(); done <- err }()
	var address string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		body, _ := os.ReadFile(filepath.Join(r.o.StateDir, "receiver-ready.json"))
		var ready struct {
			Endpoint string `json:"endpoint"`
		}
		if json.Unmarshal(body, &ready) == nil && ready.Endpoint != "" {
			address = ready.Endpoint
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if address == "" {
		t.Fatal("receiver did not become ready")
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	req, _ := http.NewRequest("POST", address+"/v1/metrics", strings.NewReader(`{"resourceMetrics":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Obs-Copilot-Token", testToken)
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
	release, err := Stop(r.o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("managed stop did not finish")
	}
	if _, err := os.Stat(filepath.Join(r.o.StateDir, "receiver-ready.json")); !os.IsNotExist(err) {
		t.Fatal("stale ready marker remained")
	}
	if _, err := Open(r.o); err == nil {
		t.Fatal("stopped receiver unexpectedly restarted")
	}
}

func TestReceiverHelperProcess(t *testing.T) {
	if os.Getenv("COPILOT_TEST_RECEIVER_PROCESS") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(RunCLI(os.Args[i+3:]))
		}
	}
	os.Exit(2)
}
func TestEnsureRunningStartsOnceAndHonorsStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the subprocess helper uses a POSIX test wrapper")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	file := filepath.Join(dir, "gtrace.json")
	cfg := map[string]any{"enabled": true, "stateDir": state, "receiver": map[string]any{"enabled": true, "listen": address, "endpoint": "http://" + address, "token": testToken}}
	if err := os.WriteFile(file, encoded(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "receiver-helper.sh")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(executable, "'", "'\\''")+"' -test.run=TestReceiverHelperProcess -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COPILOT_TEST_RECEIVER_PROCESS", "1")
	if err := EnsureRunning(file, wrapper); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		release, err := Stop(state)
		if err == nil {
			release()
		}
	})
	ready := filepath.Join(state, "receiver-ready.json")
	before, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureRunning(file, wrapper); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("duplicate receiver was started")
	}
	release, err := Stop(state)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := EnsureRunning(file, wrapper); err == nil {
		t.Fatal("prompt startup ignored explicit stop")
	}
	if err := AllowStart(state); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRunning(file, wrapper); err != nil {
		t.Fatal(err)
	}
}

func TestNewInvocationBelowClosedParentIsNotLate(t *testing.T) {
	r := openTest(t, Options{})
	if w := post(t, r, "/v1/traces", nativeRequest(true), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, err := r.prepareOne(); err != nil {
		t.Fatal(err)
	}
	body := bytes.ReplaceAll(nativeRequest(true), []byte("bbbbbbbbbbbbbbbb"), []byte("eeeeeeeeeeeeeeee"))
	body = bytes.ReplaceAll(body, []byte("cccccccccccccccc"), []byte("ffffffffffffffff"))
	body = bytes.ReplaceAll(body, []byte("dddddddddddddddd"), []byte("1212121212121212"))
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	spans := request["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	spans[0].(map[string]any)["parentSpanId"] = "bbbbbbbbbbbbbbbb"
	if w := post(t, r, "/v1/traces", encoded(request), testToken); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err := r.prepareOne(); err != nil {
		t.Fatal(err)
	}
	if len(r.batches) != 2 || r.stats.LateSpans.Load() != 0 {
		t.Fatal("new independent invocation was mistaken for late parent data")
	}
	// A new child of the already frozen first invocation is still late.
	tool := spans[2].(map[string]any)
	tool["spanId"] = "3434343434343434"
	tool["parentSpanId"] = "bbbbbbbbbbbbbbbb"
	request["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = []any{tool}
	if w := post(t, r, "/v1/traces", encoded(request), testToken); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if r.stats.LateSpans.Load() != 1 || r.stats.DroppedSpans.Load() != 1 {
		t.Fatal("late child not counted")
	}
}
