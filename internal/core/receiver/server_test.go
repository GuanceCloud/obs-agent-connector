package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func signalFixtures() map[string]proto.Message {
	resource := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
		{Key: "host.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "remote-original-host"}}},
		{Key: "agent.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "test-agent"}}},
	}}
	traceID, spanID := bytes.Repeat([]byte{0xab}, 16), bytes.Repeat([]byte{0xcd}, 8)
	return map[string]proto.Message{
		"traces": &traces.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{Resource: resource, ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId: traceID, SpanId: spanID, Name: "invoke_agent", StartTimeUnixNano: 1800000000000000001, EndTimeUnixNano: 1800000000000000111,
			Attributes: []*commonpb.KeyValue{{Key: "large.integer", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 9007199254740993}}}},
		}}}}}}},
		"metrics": &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{Resource: resource, ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{Name: "test.counter", Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{IsMonotonic: true, AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
			DataPoints: []*metricspb.NumberDataPoint{{TimeUnixNano: 1800000000000000001, Value: &metricspb.NumberDataPoint_AsInt{AsInt: 9007199254740993}}},
		}}}}}}}}},
		"logs": &logs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: resource, ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{
			TimeUnixNano: 1800000000000000001, ObservedTimeUnixNano: 1800000000000000011, TraceId: traceID, SpanId: spanID,
			SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO, Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "original log body"}},
		}}}}}}},
	}
}

// OTLP JSON differs from plain ProtoJSON: IDs use hex instead of base64.
func marshalFixtureJSON(message proto.Message) ([]byte, error) {
	body, err := protojson.Marshal(message)
	body = bytes.ReplaceAll(body, []byte("q6urq6urq6urq6urq6urqw=="), []byte(hex.EncodeToString(bytes.Repeat([]byte{0xab}, 16))))
	body = bytes.ReplaceAll(body, []byte("zc3Nzc3Nzc0="), []byte(hex.EncodeToString(bytes.Repeat([]byte{0xcd}, 8))))
	return body, err
}

func testReceiver(t *testing.T, cfg Config) *Server {
	t.Helper()
	cfg.Enabled = true
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Close(ctx)
	})
	return s
}

func submit(t *testing.T, s *Server, signal, contentType string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/"+signal, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

func waitStats(t *testing.T, s *Server, predicate func(Stats) bool) Stats {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		stats := s.Stats()
		if predicate(stats) {
			return stats
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for receiver stats: %+v", s.Stats())
	return Stats{}
}

func TestAllSignalsRoundTripJSONAndProtobuf(t *testing.T) {
	for signal, message := range signalFixtures() {
		for _, contentType := range []string{"application/json", "application/x-protobuf"} {
			t.Run(signal+"/"+contentType, func(t *testing.T) {
				var body []byte
				var err error
				if contentType == "application/json" {
					body, err = marshalFixtureJSON(message)
					// OTLP JSON uses hex IDs, which must survive unchanged.
					body = bytes.ReplaceAll(body, []byte("q6urq6urq6urq6urq6urqw=="), []byte(hex.EncodeToString(bytes.Repeat([]byte{0xab}, 16))))
					body = bytes.ReplaceAll(body, []byte("zc3Nzc3Nzc0="), []byte(hex.EncodeToString(bytes.Repeat([]byte{0xcd}, 8))))
				} else {
					body, err = proto.Marshal(message)
					// A future field must not disappear through a decode/re-encode.
					body = append(body, 0xf8, 0x07, 0x01)
				}
				if err != nil {
					t.Fatal(err)
				}
				received := make(chan []byte, 1)
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/base/v1/"+signal || r.Header.Get("Content-Type") != contentType || r.Header.Get("X-Test-Export") != "configured" {
						t.Errorf("unexpected forwarding metadata: %s %v", r.URL.Path, r.Header)
					}
					if r.Header.Get("Authorization") != "" {
						t.Error("ingress credentials were forwarded")
					}
					data, _ := io.ReadAll(r.Body)
					received <- data
					w.Header().Set("Content-Type", contentType)
					if contentType == "application/json" {
						_, _ = w.Write([]byte("{}"))
					}
				}))
				defer backend.Close()
				s := testReceiver(t, Config{Endpoint: backend.URL + "/base", AuthToken: strings.Repeat("a", 32), Headers: map[string]string{"X-Test-Export": "configured"}})
				response := submit(t, s, signal, contentType, body, map[string]string{"Authorization": "Bearer " + strings.Repeat("a", 32)})
				if response.Code != 200 || response.Header().Get("Content-Type") != contentType {
					t.Fatalf("accept failed: %d %s", response.Code, response.Body.String())
				}
				select {
				case got := <-received:
					if !bytes.Equal(got, body) {
						t.Fatalf("payload was changed: got %s, want %s", got, body)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("no forwarded payload")
				}
				stats := waitStats(t, s, func(v Stats) bool { return v.Exported == 1 })
				if stats.Accepted != 1 || stats.Dropped != 0 || stats.QueueBytes != 0 || stats.QueueRequests != 0 {
					t.Fatalf("unexpected stats: %+v", stats)
				}
			})
		}
	}
}

func TestGzipLimitsInvalidPayloadsAndUnsupportedSignals(t *testing.T) {
	var exports atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exports.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	defer backend.Close()
	s := testReceiver(t, Config{TracesEndpoint: backend.URL + "/v1/traces", MaxRequestBytes: 1024, MaxQueueBytes: 2048})
	valid, _ := marshalFixtureJSON(signalFixtures()["traces"])
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, _ = z.Write(valid)
	_ = z.Close()
	if r := submit(t, s, "traces", "application/json", compressed.Bytes(), map[string]string{"Content-Encoding": "gzip"}); r.Code != 200 {
		t.Fatalf("gzip failed: %d %s", r.Code, r.Body.String())
	}
	waitStats(t, s, func(v Stats) bool { return v.Exported == 1 })
	cases := []struct {
		name, signal, media string
		body                []byte
		headers             map[string]string
		code                int
	}{
		{"unconfigured", "logs", "application/json", []byte(`{}`), nil, 404},
		{"unknown", "traces", "text/plain", []byte(`{}`), nil, 415},
		{"json", "traces", "application/json", []byte(`{"resourceSpans":42}`), nil, 400},
		{"protobuf", "traces", "application/x-protobuf", []byte{0xff}, nil, 400},
		{"gzip", "traces", "application/json", []byte("bad"), map[string]string{"Content-Encoding": "gzip"}, 400},
		{"large", "traces", "application/json", bytes.Repeat([]byte("x"), 1025), nil, 413},
	}
	var bomb bytes.Buffer
	z = gzip.NewWriter(&bomb)
	_, _ = z.Write(bytes.Repeat([]byte("x"), 4096))
	_ = z.Close()
	cases = append(cases, struct {
		name, signal, media string
		body                []byte
		headers             map[string]string
		code                int
	}{"gzip-expanded", "traces", "application/json", bomb.Bytes(), map[string]string{"Content-Encoding": "gzip"}, 413})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := submit(t, s, tc.signal, tc.media, tc.body, tc.headers); r.Code != tc.code {
				t.Fatalf("got %d want %d: %s", r.Code, tc.code, r.Body.String())
			}
		})
	}
	if exports.Load() != 1 {
		t.Fatalf("invalid payloads were exported: %d", exports.Load())
	}
	if r := submit(t, s, "traces", "application/json", []byte(`{}`), nil); r.Code != 200 {
		t.Fatalf("empty request: %d", r.Code)
	}
	if stats := s.Stats(); stats.QueueBytes != 0 || stats.QueueRequests != 0 {
		t.Fatalf("reservation leaked: %+v", stats)
	}
}

func TestQueueAccountsForInFlightAndStopsAcceptance(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	defer backend.Close()
	defer close(release)
	s := testReceiver(t, Config{Endpoint: backend.URL, QueueCapacity: 1, Workers: 1})
	body, _ := marshalFixtureJSON(signalFixtures()["logs"])
	if r := submit(t, s, "logs", "application/json", body, nil); r.Code != 200 {
		t.Fatal(r.Code)
	}
	<-started
	if stats := s.Stats(); stats.QueueRequests != 1 || stats.QueueBytes != int64(len(body)) {
		t.Fatalf("in-flight unaccounted: %+v", stats)
	}
	if r := submit(t, s, "logs", "application/json", body, nil); r.Code != 503 || r.Header().Get("Retry-After") == "" {
		t.Fatalf("expected backpressure: %d", r.Code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := s.Close(ctx); err == nil {
		t.Fatal("expected bounded close deadline")
	}
	stats := waitStats(t, s, func(v Stats) bool { return v.QueueRequests == 0 })
	if stats.Dropped != 1 || stats.QueueBytes != 0 {
		t.Fatalf("close failed to drop bounded queue: %+v", stats)
	}
	if r := submit(t, s, "logs", "application/json", body, nil); r.Code != 503 {
		t.Fatalf("accepted after close: %d", r.Code)
	}
}

func TestRetryPermanentFailurePartialSuccessAndNoRedirect(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		statuses                    []int
		response                    string
		attempts                    int32
		exported, dropped, rejected uint64
	}{
		{"recover", []int{503, 429, 200}, `{}`, 3, 1, 0, 0},
		{"permanent", []int{400}, `{}`, 1, 0, 1, 0},
		{"exhausted", []int{503}, `{}`, 3, 0, 1, 0},
		{"partial", []int{200}, `{"partialSuccess":{"rejectedLogRecords":"1","errorMessage":"limited"}}`, 1, 1, 0, 1},
		{"invalid-success", []int{200}, `not-an-otlp-response`, 1, 0, 1, 0},
		{"redirect", []int{307}, `{}`, 1, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var redirectRequests atomic.Int32
			redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirectRequests.Add(1) }))
			defer redirect.Close()
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(attempts.Add(1)) - 1
				if n >= len(tc.statuses) {
					n = len(tc.statuses) - 1
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Location", redirect.URL)
				w.WriteHeader(tc.statuses[n])
				_, _ = w.Write([]byte(tc.response))
			}))
			defer backend.Close()
			s := testReceiver(t, Config{Endpoint: backend.URL, MaxAttempts: 3})
			body, _ := marshalFixtureJSON(signalFixtures()["logs"])
			if r := submit(t, s, "logs", "application/json", body, nil); r.Code != 200 {
				t.Fatal(r.Code)
			}
			stats := waitStats(t, s, func(v Stats) bool { return v.QueueRequests == 0 })
			if attempts.Load() != tc.attempts || stats.Exported != tc.exported || stats.Dropped != tc.dropped || stats.PartialRejected != tc.rejected || stats.Retried != uint64(tc.attempts-1) || redirectRequests.Load() != 0 {
				t.Fatalf("attempts=%d redirects=%d stats=%+v", attempts.Load(), redirectRequests.Load(), stats)
			}
		})
	}
}

func TestAuthenticationHealthAndDestinationCA(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParseCertificate(backend.Certificate().Raw); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("b", 32)
	s := testReceiver(t, Config{Endpoint: backend.URL, AuthToken: token, CAFile: caPath})
	body, _ := marshalFixtureJSON(signalFixtures()["traces"])
	if r := submit(t, s, "traces", "application/json", body, nil); r.Code != 401 {
		t.Fatalf("unauthenticated request: %d", r.Code)
	}
	if r := submit(t, s, "traces", "application/json", body, map[string]string{"Authorization": "Bearer " + token}); r.Code != 200 {
		t.Fatal(r.Code)
	}
	waitStats(t, s, func(v Stats) bool { return v.Exported == 1 })
	health := httptest.NewRequest(http.MethodGet, "/health", nil)
	health.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, health)
	var result struct{ Service, Status, Fingerprint string }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Service != ServiceName || result.Status != "ready" || result.Fingerprint != ConfigFingerprint(s.cfg) || strings.Contains(w.Body.String(), token) {
		t.Fatalf("unsafe or invalid health: %s", w.Body.String())
	}
}

func TestServeUsesConfiguredPortAndReleasesWorkersOnBindFailure(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s := testReceiver(t, Config{Listen: busy.Addr().String(), Endpoint: "http://127.0.0.1:1"})
	if err := s.Serve(context.Background()); err == nil {
		t.Fatal("expected port conflict")
	}
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Fatal("bind failure leaked workers")
	}
}

func TestServeRemoteBindWithTLSAndAuthentication(t *testing.T) {
	var exports atomic.Int32
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exports.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem")
	certificate := backend.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	port, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, number, _ := net.SplitHostPort(port.Addr().String())
	_ = port.Close()
	token := strings.Repeat("c", 32)
	s := testReceiver(t, Config{Listen: "0.0.0.0:" + number, AllowRemote: true, AuthToken: token, TLSCertFile: certPath, TLSKeyFile: keyPath, Endpoint: backend.URL, CAFile: certPath})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- s.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(6 * time.Second):
			t.Error("TLS listener did not stop")
		}
	}()
	client := backend.Client()
	client.Timeout = 500 * time.Millisecond
	url := "https://127.0.0.1:" + number
	deadline := time.Now().Add(2 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, url+"/health", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(req)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("TLS receiver not ready")
	}
	for signal, message := range signalFixtures() {
		body, _ := marshalFixtureJSON(message)
		req, _ := http.NewRequest(http.MethodPost, url+"/v1/"+signal, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("TLS ingestion: %d", response.StatusCode)
		}
	}
	waitStats(t, s, func(v Stats) bool { return v.Exported == 3 })
	if exports.Load() != 3 {
		t.Fatalf("TLS exports: %d", exports.Load())
	}
}

func TestConcurrentRequestsUseOneBoundedQueue(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL, Workers: 3, QueueCapacity: 32, MaxRequestBytes: 4096, MaxQueueBytes: 128 << 10})
	body, _ := marshalFixtureJSON(signalFixtures()["logs"])
	var group sync.WaitGroup
	var accepted, rejected atomic.Uint64
	for n := 0; n < 20; n++ {
		group.Add(1)
		go func() {
			defer group.Done()
			response := submit(t, s, "logs", "application/json", body, nil)
			switch response.Code {
			case 200:
				accepted.Add(1)
			case 503:
				rejected.Add(1)
			default:
				t.Errorf("concurrent ingestion: %d", response.Code)
			}
		}()
	}
	group.Wait()
	stats := waitStats(t, s, func(v Stats) bool { return v.Exported == accepted.Load() && v.QueueRequests == 0 })
	if accepted.Load() == 0 || accepted.Load()+rejected.Load() != 20 || stats.Accepted != accepted.Load() || stats.Rejected != rejected.Load() || stats.QueueBytes != 0 || stats.Dropped != 0 {
		t.Fatalf("concurrent stats: %+v", stats)
	}
}

func TestRetryAfterBeyondBudgetDoesNotRetryEarly(t *testing.T) {
	var attempts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(503)
	}))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL})
	body, _ := marshalFixtureJSON(signalFixtures()["logs"])
	if response := submit(t, s, "logs", "application/json", body, nil); response.Code != 200 {
		t.Fatal(response.Code)
	}
	stats := waitStats(t, s, func(v Stats) bool { return v.QueueRequests == 0 })
	if attempts.Load() != 1 || stats.Retried != 0 || stats.Dropped != 1 {
		t.Fatalf("retried before requested delay: attempts=%d stats=%+v", attempts.Load(), stats)
	}
}

func TestComplexityLimitBeforeObjectAllocation(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("oversized decoded request was forwarded") }))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL})
	spans := bytes.Repeat([]byte{0x12, 0x00}, maxPayloadFields+1)
	scope := append([]byte{0x12}, protowire.AppendVarint(nil, uint64(len(spans)))...)
	scope = append(scope, spans...)
	resource := append([]byte{0x0a}, protowire.AppendVarint(nil, uint64(len(scope)))...)
	resource = append(resource, scope...)
	jsonBody := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[` + strings.Repeat(`{},`, maxPayloadFields) + `{}]}]}]}`)
	for _, tc := range []struct {
		media string
		body  []byte
	}{{"application/x-protobuf", resource}, {"application/json", jsonBody}} {
		if response := submit(t, s, "traces", tc.media, tc.body, nil); response.Code != 413 {
			t.Fatalf("complexity limit %s: %d %s", tc.media, response.Code, response.Body.String())
		}
	}
	if stats := s.Stats(); stats.QueueBytes != 0 || stats.QueueRequests != 0 {
		t.Fatalf("complexity rejection leaked reservation: %+v", stats)
	}
}

func TestStandardHexJSONIDsAndInvalidIDRejection(t *testing.T) {
	body := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"0123456789abcdef0123456789abcdef","spanId":"0123456789abcdef","name":"test","startTimeUnixNano":"1800000000000000001","endTimeUnixNano":"1800000000000000011"}]}]}]}`)
	got := make(chan []byte, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got <- data
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL})
	if response := submit(t, s, "traces", "application/json", body, nil); response.Code != 200 {
		t.Fatalf("standard hex IDs: %d %s", response.Code, response.Body.String())
	}
	select {
	case data := <-got:
		if !bytes.Equal(data, body) {
			t.Fatal("standard hex payload changed")
		}
	case <-time.After(time.Second):
		t.Fatal("no hex payload")
	}
	for _, invalid := range [][]byte{
		bytes.Replace(body, []byte("0123456789abcdef0123456789abcdef"), []byte("0123456789abcdef0123456789abcdeg"), 1),
		bytes.Replace(body, []byte("0123456789abcdef0123456789abcdef"), []byte("q6urq6urq6urq6urq6urqw=="), 1),
	} {
		if response := submit(t, s, "traces", "application/json", invalid, nil); response.Code != 400 {
			t.Fatalf("invalid OTLP JSON ID accepted: %d", response.Code)
		}
	}
}

func TestCloseConcurrentWithValidatingHandlers(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL, Workers: 2, MaxRequestBytes: 4096, MaxQueueBytes: 128 << 10})
	body, _ := marshalFixtureJSON(signalFixtures()["traces"])
	var group sync.WaitGroup
	start := make(chan struct{})
	for n := 0; n < 40; n++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			response := submit(t, s, "traces", "application/json", body, nil)
			if response.Code != 200 && response.Code != 503 {
				t.Errorf("close race response: %d", response.Code)
			}
		}()
	}
	close(start)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	group.Wait()
	stats := waitStats(t, s, func(v Stats) bool { return v.QueueRequests == 0 })
	if stats.QueueBytes != 0 {
		t.Fatalf("close race leaked queue bytes: %+v", stats)
	}
}

// A standard SDK span batch defaults to at most 512 spans. Attribute-rich
// batches must fit the decoder budget without depending on tiny test payloads.
func defaultSDKBatch() *traces.ExportTraceServiceRequest {
	batch := proto.Clone(signalFixtures()["traces"]).(*traces.ExportTraceServiceRequest)
	scope := batch.ResourceSpans[0].ScopeSpans[0]
	template := scope.Spans[0]
	scope.Spans = nil
	for n := 0; n < 512; n++ {
		span := proto.Clone(template).(*tracepb.Span)
		span.Name = fmt.Sprintf("operation-%d", n)
		span.Attributes = nil
		for a := 0; a < 20; a++ {
			span.Attributes = append(span.Attributes, &commonpb.KeyValue{Key: fmt.Sprintf("attribute.%d", a), Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "representative SDK attribute value"}}})
		}
		scope.Spans = append(scope.Spans, span)
	}
	return batch
}

func TestDefaultSDKBatchWith512AttributeRichSpans(t *testing.T) {
	batch := defaultSDKBatch()
	for _, media := range []string{"application/json", "application/x-protobuf"} {
		t.Run(media, func(t *testing.T) {
			var body []byte
			var err error
			if media == "application/json" {
				body, err = marshalFixtureJSON(batch)
			} else {
				body, err = proto.Marshal(batch)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(body) > int(DefaultConfig().MaxRequestBytes) {
				t.Fatalf("fixture exceeded normal request byte limit: %d", len(body))
			}
			count, err := validatePayload("traces", media, body)
			if err != nil || count != 512 {
				t.Fatalf("default SDK batch rejected: count=%d bytes=%d err=%v", count, len(body), err)
			}
		})
	}
}

func BenchmarkValidateDefaultSDKBatch(b *testing.B) {
	batch := defaultSDKBatch()
	for _, media := range []string{"application/json", "application/x-protobuf"} {
		var body []byte
		if media == "application/json" {
			body, _ = marshalFixtureJSON(batch)
		} else {
			body, _ = proto.Marshal(batch)
		}
		b.Run(media, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				count, err := validatePayload("traces", media, body)
				if err != nil || count != 512 {
					b.Fatalf("batch validation: count=%d err=%v", count, err)
				}
			}
		})
	}
}
