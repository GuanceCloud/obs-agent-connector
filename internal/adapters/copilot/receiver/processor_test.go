package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	gproto "google.golang.org/protobuf/proto"
)

func processorForTest(t *testing.T, o processorOptions) *Processor {
	t.Helper()
	if o.Config.Target == "" {
		o.Config.Target = target.CLI
	}
	o.Config.Enabled = true
	if o.Config.MaxChars == 0 {
		o.Config.MaxChars = 1000
	}
	o.Config.CaptureContent = "full"
	o.SettleDelay = -1
	p := newProcessor(o, false)
	t.Cleanup(func() { _ = p.engine.Close() })
	return p
}
func processorJSON(t *testing.T, body []byte) (map[string]any, []any) {
	t.Helper()
	var packet map[string]any
	if err := json.Unmarshal(body, &packet); err != nil {
		t.Fatal(err)
	}
	spans := packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	return packet, spans
}
func addProcessorAttr(span map[string]any, key string, value any) {
	kind := "stringValue"
	if _, ok := value.(int); ok {
		kind = "intValue"
	}
	span["attributes"] = append(span["attributes"].([]any), map[string]any{"key": key, "value": map[string]any{kind: value}})
}
func processorProto(t *testing.T, body []byte) []byte {
	t.Helper()
	var packet any
	if err := json.Unmarshal(body, &packet); err != nil {
		t.Fatal(err)
	}
	var convert func(any)
	convert = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, value := range v {
				if k == "traceId" || k == "spanId" || k == "parentSpanId" {
					s, _ := value.(string)
					decoded, err := hex.DecodeString(s)
					if err != nil {
						t.Fatal(err)
					}
					v[k] = base64.StdEncoding.EncodeToString(decoded)
				} else {
					convert(value)
				}
			}
		case []any:
			for _, item := range v {
				convert(item)
			}
		}
	}
	convert(packet)
	var request tracespb.ExportTraceServiceRequest
	if err := protojson.Unmarshal(encoded(packet), &request); err != nil {
		t.Fatal(err)
	}
	out, err := gproto.Marshal(&request)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func batchSpans(t *testing.T, r *engine) []otlp.Span {
	t.Helper()
	var spans []otlp.Span
	for _, b := range r.batches {
		request, err := wire.DecodeExportTraceServiceRequest(b.TracePayload)
		if err != nil {
			t.Fatal(err)
		}
		for _, rs := range request.ResourceSpans {
			for _, scope := range rs.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
	}
	return spans
}
func stringAttr(span otlp.Span, key string) string {
	for _, a := range span.Attributes {
		if a.Key == key && a.Value.StringValue != nil {
			return *a.Value.StringValue
		}
	}
	return ""
}

func TestProcessorJSONAndProtobufNormalizeExactlyOnce(t *testing.T) {
	for _, media := range []string{"application/json", "application/x-protobuf"} {
		t.Run(media, func(t *testing.T) {
			traces, metrics := 0, 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				z, err := gzip.NewReader(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(z)
				_ = z.Close()
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(req.URL.Path, "traces") {
					traces++
					if bytes.Contains(body, []byte("private")) {
						t.Fatal("secret reached upload")
					}
				} else {
					metrics++
					decoded, err := wire.DecodeExportMetricsServiceRequest(body)
					if err != nil {
						t.Fatal(err)
					}
					names := map[string]bool{}
					for _, r := range decoded.ResourceMetrics {
						for _, s := range r.ScopeMetrics {
							for _, m := range s.Metrics {
								names[m.Name] = true
							}
						}
					}
					for name := range names {
						switch name {
						case "gen_ai.workflow.duration", "gen_ai.agent.operation.count", "gen_ai.agent.operation.duration", "gen_ai.client.token.usage":
						default:
							t.Fatal(name)
						}
					}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
			})}
			p := processorForTest(t, processorOptions{Config: fakeConfig(), HTTPClient: client})
			body := nativeRequest(true)
			if media != "application/json" {
				body = processorProto(t, body)
			}
			for i := 0; i < 2; i++ {
				if err := p.Process(context.Background(), "traces", media, body); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 4; i++ {
				if err := p.engine.ProcessOnce(); err != nil {
					t.Fatal(err)
				}
			}
			if traces != 1 || metrics != 1 || p.Stats().DuplicateSpans != 3 {
				t.Fatal(traces, metrics, p.Stats())
			}
			if err := p.Process(context.Background(), "metrics", "application/json", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			if err := p.Process(context.Background(), "logs", "application/json", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			if p.Stats().IgnoredMetrics != 1 || p.Stats().IgnoredLogs != 1 || traces != 1 || metrics != 1 {
				t.Fatal("native signals duplicated normalized metrics")
			}
		})
	}
}

func TestProcessorPrivacyAndStructuredLongJSON(t *testing.T) {
	connector := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(connector, []byte(`{"privacy":{"agents":{"copilot-cli":{"categories":{"systemInstructions":false,"toolArguments":false}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", connector)
	packet, spans := processorJSON(t, nativeRequest(true))
	addProcessorAttr(spans[0].(map[string]any), "gen_ai.system_instructions", `[{"type":"text","content":"private system"}]`)
	addProcessorAttr(spans[1].(map[string]any), "gen_ai.system_instructions", `[{"type":"text","content":"private system"}]`)
	addProcessorAttr(spans[1].(map[string]any), "gen_ai.tool.definitions", `[{"name":"test","description":"private schema"}]`)
	attrs := spans[1].(map[string]any)["attributes"].([]any)
	for _, a := range attrs {
		a := a.(map[string]any)
		if a["key"] == "gen_ai.input.messages" {
			a["value"] = map[string]any{"stringValue": `[{"role":"user","parts":[{"type":"text","content":"` + strings.Repeat("x", 80) + `"}]}]`}
		}
	}
	p := processorForTest(t, processorOptions{Config: config.Config{Target: target.CLI, Enabled: true, CaptureContent: "full", MaxChars: 16}})
	if err := p.Process(context.Background(), "traces", "application/json", encoded(packet)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.engine.prepareOne(); err != nil {
		t.Fatal(err)
	}
	normalized := batchSpans(t, p.engine)
	if len(normalized) != 3 {
		t.Fatal(len(normalized))
	}
	for _, span := range normalized {
		if stringAttr(span, "gen_ai.system_instructions") != "" || stringAttr(span, "gen_ai.tool.definitions") != "" || stringAttr(span, "gen_ai.tool.call.arguments") != "" {
			t.Fatal("disabled category leaked")
		}
		if span.Name == "llm" {
			var messages []any
			if err := json.Unmarshal([]byte(stringAttr(span, "gen_ai.input.messages")), &messages); err != nil {
				t.Fatalf("long JSON was clipped before parsing: %v", err)
			}
		}
	}
}

func TestProcessorPerRequestTraceAndChildAncestryAcrossBatches(t *testing.T) {
	p := processorForTest(t, processorOptions{Config: fakeConfig()})
	packet, spans := processorJSON(t, nativeRequest(true))
	addProcessorAttr(spans[2].(map[string]any), "gen_ai.skill.name", "triage")
	addProcessorAttr(spans[2].(map[string]any), "gen_ai.skill.description", "a skill")
	addProcessorAttr(spans[2].(map[string]any), "gen_ai.skill.source.uri", "/skills/triage/SKILL.md")
	if err := p.Process(context.Background(), "traces", "application/json", encoded(packet)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.engine.prepareOne(); err != nil {
		t.Fatal(err)
	}
	first := batchSpans(t, p.engine)
	if len(first) != 4 {
		t.Fatalf("missing native skill: %d", len(first))
	}
	firstTrace := first[0].TraceID
	child := bytes.ReplaceAll(nativeRequest(true), []byte("bbbbbbbbbbbbbbbb"), []byte("eeeeeeeeeeeeeeee"))
	child = bytes.ReplaceAll(child, []byte("cccccccccccccccc"), []byte("ffffffffffffffff"))
	child = bytes.ReplaceAll(child, []byte("dddddddddddddddd"), []byte("1212121212121212"))
	cp, cs := processorJSON(t, child)
	cs[0].(map[string]any)["parentSpanId"] = "dddddddddddddddd"
	for i, window := range [][2]string{{"1700000000000000630", "1700000000000000790"}, {"1700000000000000640", "1700000000000000700"}, {"1700000000000000710", "1700000000000000760"}} {
		cs[i].(map[string]any)["startTimeUnixNano"] = window[0]
		cs[i].(map[string]any)["endTimeUnixNano"] = window[1]
	}
	if err := p.Process(context.Background(), "traces", "application/json", encoded(cp)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.engine.prepareOne(); err != nil {
		t.Fatal(err)
	}
	var childFound bool
	for _, span := range batchSpans(t, p.engine) {
		if hex.EncodeToString(span.SpanID) == "eeeeeeeeeeeeeeee" {
			childFound = true
			if !bytes.Equal(span.TraceID, firstTrace) || hex.EncodeToString(span.ParentSpanID) != "dddddddddddddddd" {
				t.Fatal("child causal edge lost across normalized batches")
			}
		}
	}
	if !childFound {
		t.Fatal("child invocation absent")
	}
	independent := bytes.ReplaceAll(nativeRequest(true), []byte("bbbbbbbbbbbbbbbb"), []byte("abababababababab"))
	independent = bytes.ReplaceAll(independent, []byte("cccccccccccccccc"), []byte("cdcdcdcdcdcdcdcd"))
	independent = bytes.ReplaceAll(independent, []byte("dddddddddddddddd"), []byte("efefefefefefefef"))
	if err := p.Process(context.Background(), "traces", "application/json", independent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.engine.prepareOne(); err != nil {
		t.Fatal(err)
	}
	for _, span := range batchSpans(t, p.engine) {
		if hex.EncodeToString(span.SpanID) == "abababababababab" && !bytes.Equal(span.TraceID, firstTrace) {
			t.Fatal("the original native Trace ID was rewritten")
		}
	}
}

func TestProcessorFailureCancellationAndCapacity(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		p := processorForTest(t, processorOptions{Config: fakeConfig()})
		packet, spans := processorJSON(t, nativeRequest(true))
		root := spans[0].(map[string]any)
		if cancelled {
			root["events"] = []any{map[string]any{"name": "github.copilot.session.abort", "timeUnixNano": "1700000000000000999", "attributes": []any{map[string]any{"key": "abort_reason", "value": map[string]any{"stringValue": "user_cancelled"}}}}}
		} else {
			root["status"] = map[string]any{"code": 2, "message": "provider failed"}
			addProcessorAttr(root, "error.type", "ProviderFailure")
		}
		if err := p.Process(context.Background(), "traces", "application/json", encoded(packet)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.engine.prepareOne(); err != nil {
			t.Fatal(err)
		}
		for _, s := range batchSpans(t, p.engine) {
			if s.Name == "invoke_agent" {
				if cancelled && stringAttr(s, "final_status") != "cancelled" {
					t.Fatal("cancelled invocation exported as success")
				}
				if s.Status.Code != 2 {
					t.Fatal("failure state lost")
				}
				if cancelled && stringAttr(s, "error.type") != "" {
					t.Fatal("cancellation fabricated an exception type")
				}
			}
		}
	}
	p := processorForTest(t, processorOptions{Config: fakeConfig(), MemoryMaxBytes: 1})
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != ErrCapacity {
		t.Fatal("unbounded admission", err)
	}
	if p.Stats().MemoryBytes != 0 {
		t.Fatal("rejected request partially committed")
	}
}

func TestProcessorIdleAndBoundedShutdownDoNotCreateFiles(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "gtrace.json")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	if err := os.WriteFile(cfgPath, encoded(map[string]any{"enabled": true, "endpoint": backend.URL, "captureContent": "full"}), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := NewProcessor(target.CLI, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if !p.Available() {
		t.Fatal("new enabled processor is unavailable")
	}
	before := p.Stats().Wakeups
	time.Sleep(80 * time.Millisecond)
	if p.Stats().Wakeups != before {
		t.Fatal("idle processor woke periodically")
	}
	if err = p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err = p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Available() {
		t.Fatal("closed processor reported available")
	}
	if err = p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != ErrProcessorClosed {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 1 || entries[0].Name() != "gtrace.json" {
		t.Fatal("processor wrote state or native export files")
	}
}

func TestProcessorConcurrentClose(t *testing.T) {
	p := newProcessor(processorOptions{Config: config.Config{Target: target.CLI, Enabled: true}, SettleDelay: -1}, true)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.Process(context.Background(), "traces", "application/json", nativeRequest(true))
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = p.Close(ctx)
	wg.Wait()
}

func TestProcessorPartialSuccessAndIndependentSignalRecovery(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry-metrics-only", true: "partial-trace-no-replay"}[partial], func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			var traces, metrics int
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, status := "{}", http.StatusOK
				if strings.HasSuffix(req.URL.Path, "traces") {
					traces++
					if partial {
						body = `{"partialSuccess":{"rejectedSpans":"1"}}`
					}
				} else {
					metrics++
					if metrics == 1 {
						status = http.StatusServiceUnavailable
					}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
			})}
			p := processorForTest(t, processorOptions{Config: fakeConfig(), HTTPClient: client, Now: func() time.Time { return now }})
			if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 4; i++ {
				if err := p.engine.ProcessOnce(); err != nil {
					t.Fatal(err)
				}
				now = now.Add(2 * time.Second)
			}
			if traces != 1 || metrics != 2 || p.Stats().PendingBatches != 0 {
				t.Fatal("successful or partial signal replayed during recovery", traces, metrics, p.Stats())
			}
			if partial && p.engine.stats.DroppedTraceBatches.Load() != 1 {
				t.Fatal("partial trace acceptance was not counted")
			}
		})
	}
}

func TestProcessorIncompleteAndDedupExpireToIdle(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := processorForTest(t, processorOptions{Config: fakeConfig(), IncompleteTTL: time.Second, DedupTTL: time.Second, Now: func() time.Time { return now }})
	if err := p.Process(context.Background(), "traces", "application/json", ancestrySubset(t, nativeRequest(true), 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.engine.prepareOne(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if _, err := p.engine.prepareOne(); err != nil {
		t.Fatal(err)
	}
	if p.Stats().NativeTraces != 0 || p.Stats().PendingBatches != 0 || p.engine.stats.IncompleteSpans.Load() != 1 {
		t.Fatal("incomplete source was synthesized or retained beyond TTL", p.Stats())
	}
	now = now.Add(2 * time.Second)
	p.engine.stateMu.Lock()
	_, pending := p.nextWorkLocked()
	p.engine.stateMu.Unlock()
	if pending || p.Stats().MemoryBytes != 0 || p.Stats().Identities != 0 {
		t.Fatal("expired identities prevented the worker returning to idle", p.Stats())
	}
}

func TestProcessorRejectsMalformedIgnoredSignalsWithoutPayload(t *testing.T) {
	p := processorForTest(t, processorOptions{Config: fakeConfig()})
	for _, signal := range []string{"metrics", "logs"} {
		field := map[string]string{"metrics": "resourceMetrics", "logs": "resourceLogs"}[signal]
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			err := p.Process(context.Background(), signal, media, encoded(map[string]any{field: "private-payload"}))
			if err == nil || strings.Contains(err.Error(), "private-payload") {
				t.Fatal("malformed signal accepted or payload exposed", signal, media, err)
			}
		}
	}
	if p.Stats().IgnoredMetrics != 0 || p.Stats().IgnoredLogs != 0 {
		t.Fatal("malformed signals counted as consumed")
	}
}

func TestProcessorCloseTimeoutDuringUploadAndAdmission(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		once.Do(func() { close(entered) })
		// Deliberately hold the transport after cancellation to verify Close
		// cannot mutate state that the upload worker still owns.
		<-release
		return nil, req.Context().Err()
	})}
	cfg := fakeConfig()
	cfg.Enabled = true
	p := newProcessor(processorOptions{Config: cfg, HTTPClient: client, SettleDelay: -1}, true)
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("worker did not begin upload")
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.Process(context.Background(), "traces", "application/json", nativeRequest(true))
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); err != context.DeadlineExceeded {
		t.Fatal("close ignored caller deadline", err)
	}
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != ErrProcessorClosed {
		t.Fatal("shutdown accepted new data", err)
	}
	close(release)
	wg.Wait()
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("cancelled worker did not terminate")
	}
	if p.Stats().MemoryBytes != 0 {
		t.Fatal("terminated worker retained aggregate memory")
	}
}

func TestProcessorWorkerPanicIsContained(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		panic("simulated product transport panic")
	})}
	cfg := fakeConfig()
	cfg.Enabled = true
	p := newProcessor(processorOptions{Config: cfg, HTTPClient: client, SettleDelay: -1}, true)
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("panicked product worker did not terminate")
	}
	if p.Available() {
		t.Fatal("panicked worker reported available")
	}
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != ErrProcessorClosed {
		t.Fatal("panicked worker still accepted data", err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestNewProcessorRejectsUnavailableUploadRoutes(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  map[string]any
	}{
		{"missing-both", map[string]any{}},
		{"missing-metrics", map[string]any{"tracesEndpoint": "https://trace.invalid/v1/traces"}},
		{"missing-traces", map[string]any{"metricsEndpoint": "https://metrics.invalid/v1/metrics"}},
		{"relative", map[string]any{"endpoint": "relative/upload"}},
		{"invalid-scheme", map[string]any{"endpoint": "ftp://upload.invalid"}},
		{"missing-host", map[string]any{"endpoint": "http:///upload"}},
		{"bad-port", map[string]any{"endpoint": "https://upload.invalid:65536"}},
		{"credentials", map[string]any{"endpoint": "https://private-user:private-secret@upload.invalid"}},
		{"bad-trace-override", map[string]any{"endpoint": "https://upload.invalid", "tracesEndpoint": "http:///private-secret"}},
		{"bad-metrics-override", map[string]any{"endpoint": "https://upload.invalid", "metricsEndpoint": "relative/private-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg["enabled"] = true
			path := filepath.Join(t.TempDir(), "gtrace.json")
			if err := os.WriteFile(path, encoded(tc.cfg), 0600); err != nil {
				t.Fatal(err)
			}
			p, err := NewProcessor(target.CLI, path)
			if err == nil || p != nil {
				t.Fatal("invalid upload configuration reported ready", p, err)
			}
			if strings.Contains(err.Error(), "private-secret") || strings.Contains(err.Error(), "upload.invalid") {
				t.Fatal("configuration error exposed an upload URL", err)
			}
		})
	}
}

func TestNewProcessorUsesBoundedConfigurationSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gtrace.json")
	base := []byte(`{"enabled":true,"tracesEndpoint":"https://trace.invalid/v1/traces","metricsEndpoint":"https://metrics.invalid/v1/metrics"}`)
	body := append(base, bytes.Repeat([]byte(" "), (1<<20)-len(base))...)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := NewProcessor(target.CLI, path)
	if err != nil || !p.Available() {
		t.Fatal("valid exact-limit snapshot was rejected", err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, ' '), 0600); err != nil {
		t.Fatal(err)
	}
	if p, err := NewProcessor(target.CLI, path); err == nil || p != nil {
		t.Fatal("oversized configuration reported ready")
	}
	for _, invalid := range []string{`null`, `[]`, `{"enabled":true,`} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if p, err := NewProcessor(target.CLI, path); err == nil || p != nil {
			t.Fatal("invalid configuration reported ready", invalid)
		}
	}
}

func TestProcessorCloseReleasesOwnedIdleConnections(t *testing.T) {
	closed := make(chan struct{}, 4)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()
	path := filepath.Join(t.TempDir(), "gtrace.json")
	if err := os.WriteFile(path, encoded(map[string]any{"enabled": true, "endpoint": server.URL}), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := NewProcessor(target.CLI, path)
	if err != nil {
		t.Fatal(err)
	}
	if p.engine.client.Transport == nil || p.engine.client.Transport == http.DefaultTransport {
		t.Fatal("processor shares the global HTTP idle pool")
	}
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("processor close retained an idle upload connection")
	}
}
