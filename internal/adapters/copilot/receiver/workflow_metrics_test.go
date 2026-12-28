package receiver

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

// workflowFixture reproduces the measured durations and same-end parent/child
// collision, using synthetic identities and message content only.
func workflowFixture(name string) []byte {
	var spans []any
	span := func(trace, id, parent, operation string, startMS, endMS int64, failed bool) map[string]any {
		attrs := []any{retryAttribute("gen_ai.operation.name", operation), retryAttribute("gen_ai.conversation.id", "workflow-test-session")}
		s := map[string]any{"traceId": trace, "spanId": id, "parentSpanId": parent, "name": operation,
			"startTimeUnixNano": fmt.Sprint(1700000000000000000 + startMS*int64(time.Millisecond)),
			"endTimeUnixNano":   fmt.Sprint(1700000000000000000 + endMS*int64(time.Millisecond)), "attributes": attrs}
		if failed {
			s["status"] = map[string]any{"code": 2}
			addProcessorAttr(s, "error.type", "query")
		}
		spans = append(spans, s)
		return s
	}
	traces := []string{fmt.Sprintf("%032x", 0x101), fmt.Sprintf("%032x", 0x102)}
	invoke := func(trace, id, parent string, startMS, endMS int64, failed bool) {
		s := span(trace, id, parent, "invoke_agent", startMS, endMS, failed)
		addProcessorAttr(s, "github.copilot.turn_count", 1)
		chat := span(trace, fmt.Sprintf("%016x", endMS+1000000+startMS), id, "chat", startMS+1, startMS+2, false)
		addProcessorAttr(chat, "gen_ai.request.model", "offline-model")
		addProcessorAttr(chat, "gen_ai.provider.name", "local")
		addProcessorAttr(chat, "gen_ai.input.messages", `[{"role":"user","parts":[{"type":"text","content":"original <xml/>"}]}]`)
		addProcessorAttr(chat, "gen_ai.output.messages", `[{"role":"assistant","parts":[{"type":"text","content":"original reply"}]}]`)
		addProcessorAttr(chat, "gen_ai.usage.input_tokens", 11)
		addProcessorAttr(chat, "gen_ai.usage.output_tokens", 7)
	}
	parent := ""
	if name == target.VSCode {
		parent = "aaaaaaaaaaaaaaaa"
		span(traces[0], parent, "", "vscode.agent_host.session", 0, 19550, false)
	}
	invoke(traces[0], "1111111111111111", parent, 0, 19550, true)
	task := span(traces[0], "2222222222222222", "1111111111111111", "execute_tool", 13000, 19550, true)
	addProcessorAttr(task, "gen_ai.tool.name", "task")
	addProcessorAttr(task, "gen_ai.tool.call.id", "task-one")
	invoke(traces[0], "3333333333333333", "2222222222222222", 13402, 19550, true)
	invoke(traces[1], "4444444444444444", "", 26671, 300000, false)
	for i, duration := range []int64{15501, 236876} {
		taskID, childID := fmt.Sprintf("%016x", 500+i*2), fmt.Sprintf("%016x", 501+i*2)
		start := int64(30000 + i*30000)
		task := span(traces[1], taskID, "4444444444444444", "execute_tool", start, start+duration, false)
		addProcessorAttr(task, "gen_ai.tool.name", "task")
		addProcessorAttr(task, "gen_ai.tool.call.id", taskID)
		invoke(traces[1], childID, taskID, start, start+duration, false)
	}
	return encoded(map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": []any{retryAttribute("service.name", "synthetic-copilot")}},
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "github.copilot", "version": "offline-test"}, "spans": spans}},
	}}})
}

type workflowStore struct {
	points  map[string]otlp.HistogramDataPoint
	traces  []otlp.Span
	metrics [][]byte
	tokens  float64
}

func (s *workflowStore) receive(t *testing.T, req *http.Request) {
	t.Helper()
	z, err := gzip.NewReader(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(z)
	_ = z.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(req.URL.Path, "/traces") {
		packet, err := wire.DecodeExportTraceServiceRequest(body)
		if err != nil {
			t.Fatal(err)
		}
		for _, rs := range packet.ResourceSpans {
			for _, sc := range rs.ScopeSpans {
				s.traces = append(s.traces, sc.Spans...)
			}
		}
		return
	}
	s.metrics = append(s.metrics, body)
	packet, err := wire.DecodeExportMetricsServiceRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, rs := range packet.ResourceMetrics {
		for _, sc := range rs.ScopeMetrics {
			for _, m := range sc.Metrics {
				if m.Histogram == nil {
					continue
				}
				for _, p := range m.Histogram.DataPoints {
					if m.Name == "gen_ai.workflow.duration" {
						// Model the backend's millisecond series key: a later write at
						// the same series/time replaces the earlier histogram point.
						key := fmt.Sprintf("%s/%s/%s/%s/%d", encoded(rs.Resource), encoded(sc.Scope), m.Name, encoded(p.Attributes), p.TimeUnixNano/uint64(time.Millisecond))
						if s.points == nil {
							s.points = map[string]otlp.HistogramDataPoint{}
						}
						s.points[key] = p
					}
					if m.Name == "gen_ai.client.token.usage" {
						s.tokens += p.Sum
					}
				}
			}
		}
	}
}

func workflowOK() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}
}

func TestWorkflowDurationSurvivesMillisecondSeriesReplacement(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 123456)
				store := &workflowStore{}
				cfg := fakeConfig()
				cfg.Target = name
				r := openTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					store.receive(t, req)
					return workflowOK(), nil
				})}})
				p := &Processor{engine: r}
				body := workflowFixture(name)
				ancestryProcess(t, p, media, body)
				ancestryPrepare(t, p, 16)
				if len(r.batches) != 5 {
					t.Fatal("fixture did not create five invocation batches", len(r.batches))
				}
				original := map[string]otlp.Span{}
				for _, s := range batchSpans(t, r) {
					original[hex.EncodeToString(s.TraceID)+"/"+hex.EncodeToString(s.SpanID)] = s
				}
				used := r.used
				for i := 0; i < 5; i++ {
					if _, err := r.uploadOne(); err != nil {
						t.Fatal(err)
					}
				}
				if len(store.metrics) != 1 || r.stats.UploadAttempts.Load() != 6 {
					t.Fatal("same clock tick consumed attempts or emitted colliding metric points", len(store.metrics), r.stats.UploadAttempts.Load())
				}
				for _, b := range r.batches {
					if !b.Done[0] || b.Attempts[1] != 0 || b.MetricsSampled || !b.Next.After(now) {
						t.Fatal("clock deferral lost trace progress or spent metric retry budget", b)
					}
				}
				if r.used > used || r.used > r.o.MemoryMaxBytes {
					t.Fatal("retiming exceeded bounded memory")
				}
				// Advance the real injected collection clock, rather than adding
				// synthetic offsets to source or metric timestamps.
				for i := 0; i < 8 && len(r.batches) > 0; i++ {
					now = now.Add(time.Millisecond)
					for j := 0; j < 5; j++ {
						_, _ = r.uploadOne()
					}
				}
				var count uint64
				var sum float64
				for _, point := range store.points {
					count += point.Count
					sum += point.Sum
				}
				if count != 5 || math.Abs(sum-551.404) > 1e-9 || len(r.batches) != 0 {
					t.Fatal("workflow observations were overwritten or changed", count, sum, len(r.batches))
				}
				if store.tokens != 90 {
					t.Fatal("real token metrics changed", store.tokens)
				}
				if len(store.traces) != len(original) {
					t.Fatal("trace span count changed")
				}
				for _, s := range store.traces {
					key := hex.EncodeToString(s.TraceID) + "/" + hex.EncodeToString(s.SpanID)
					if !reflect.DeepEqual(s, original[key]) {
						t.Fatal("retiming changed native IDs, parents, span timestamps, content or Token", key)
					}
				}
				if r.stats.CompletedBatches.Load() != 5 || r.stats.DroppedBatches.Load() != 0 {
					t.Fatal("batch accounting changed")
				}
				remaining := int64(0)
				for _, s := range r.seen {
					remaining += identityBytes + s.ContextBytes
				}
				if r.used != remaining {
					t.Fatal("retimed payload accounting leaked queue bytes", r.used, remaining)
				}
				calls := len(store.metrics)
				ancestryProcess(t, p, media, body)
				ancestryPrepare(t, p, 16)
				_, _ = r.uploadOne()
				if len(store.metrics) != calls || len(r.batches) != 0 {
					t.Fatal("duplicate native input replayed metrics")
				}
			})
		}
	}
}

func TestWorkflowMetricRetryKeepsCollectionTimestampAndPayload(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			store := &workflowStore{}
			cfg := fakeConfig()
			cfg.Target = name
			r := openTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, RetryDelay: time.Second, HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				store.receive(t, req)
				res := workflowOK()
				if strings.HasSuffix(req.URL.Path, "/metrics") && len(store.metrics) == 1 {
					res.StatusCode = http.StatusServiceUnavailable
				}
				return res, nil
			})}})
			if err := processTest(t, r, nativeRequest(true)); err != nil {
				t.Fatal(err)
			}
			if err := r.ProcessOnce(); err != nil {
				t.Fatal(err)
			}
			if len(r.batches) != 1 || len(store.metrics) != 1 {
				t.Fatal("retry was not pending")
			}
			observed := r.workflowObserved
			now = now.Add(2 * time.Second)
			_, _ = r.uploadOne()
			if len(store.metrics) != 2 || !bytes.Equal(store.metrics[0], store.metrics[1]) || r.workflowObserved != observed || len(store.points) != 1 {
				t.Fatal("ambiguous metric retry changed timestamp or duplicated workflow duration")
			}
			if r.stats.CompletedBatches.Load() != 1 || r.stats.UploadAttempts.Load() != 3 || len(store.traces) != 3 {
				t.Fatal("retry changed trace send progress or accounting")
			}
		})
	}
}

func TestWorkflowMetricCollectionClockAndBatchInvariant(t *testing.T) {
	now := time.Unix(1800000000, 0)
	r := openTest(t, processorOptions{Config: fakeConfig(), Now: func() time.Time { return now }})
	if err := processTest(t, r, nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	_, _ = r.prepareOne()
	var b *batch
	for _, v := range r.batches {
		b = v
	}
	if at, err := r.sampleWorkflowMetrics(b); err != nil || !at.IsZero() {
		t.Fatal(at, err)
	}
	packet, _ := wire.DecodeExportMetricsServiceRequest(b.MetricsPayload)
	var point *otlp.HistogramDataPoint
	for ri := range packet.ResourceMetrics {
		for si := range packet.ResourceMetrics[ri].ScopeMetrics {
			for mi := range packet.ResourceMetrics[ri].ScopeMetrics[si].Metrics {
				m := &packet.ResourceMetrics[ri].ScopeMetrics[si].Metrics[mi]
				if m.Name == "gen_ai.workflow.duration" {
					point = &m.Histogram.DataPoints[0]
				}
			}
		}
	}
	if point == nil || point.StartTimeUnixNano != 0 || point.TimeUnixNano != uint64(now.UnixNano()) {
		t.Fatal("first collection interval was invented", point)
	}
	copyBatch := *b
	copyBatch.MetricsSampled = false
	now = now.Add(-time.Hour)
	at, err := r.sampleWorkflowMetrics(&copyBatch)
	if err != nil || !at.Equal(r.workflowObserved.Truncate(time.Millisecond).Add(time.Millisecond)) || copyBatch.MetricsSampled {
		t.Fatal("clock rollback fabricated time or busy-looped", at, err)
	}
	now = r.workflowObserved.Add(time.Millisecond)
	if at, err := r.sampleWorkflowMetrics(&copyBatch); err != nil || !at.IsZero() {
		t.Fatal(at, err)
	}
	packet, _ = wire.DecodeExportMetricsServiceRequest(copyBatch.MetricsPayload)
	for _, rs := range packet.ResourceMetrics {
		for _, sc := range rs.ScopeMetrics {
			for _, m := range sc.Metrics {
				if m.Name == "gen_ai.workflow.duration" && m.Histogram.DataPoints[0].StartTimeUnixNano != uint64(now.Add(-time.Millisecond).UnixNano()) {
					t.Fatal("delta collection intervals overlap")
				}
			}
		}
	}
	copyBatch.MetricsSampled = false
	for ri := range packet.ResourceMetrics {
		for si := range packet.ResourceMetrics[ri].ScopeMetrics {
			for mi := range packet.ResourceMetrics[ri].ScopeMetrics[si].Metrics {
				m := &packet.ResourceMetrics[ri].ScopeMetrics[si].Metrics[mi]
				if m.Name == "gen_ai.workflow.duration" {
					m.Histogram.DataPoints = append(m.Histogram.DataPoints, m.Histogram.DataPoints[0])
				}
			}
		}
	}
	copyBatch.MetricsPayload = wire.EncodeExportMetricsServiceRequest(packet)
	if _, err := r.sampleWorkflowMetrics(&copyBatch); err == nil {
		t.Fatal("multiple workflow observations silently shared one timestamp")
	}
}
