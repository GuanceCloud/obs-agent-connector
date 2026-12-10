package collector

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const reviewTraceID = "77777777777777777777777777777777"

type reviewRoundTripper func(*http.Request) (*http.Response, error)

func (f reviewRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reviewRecord(id, parent, operation string, start, end int64) native.Record {
	base := time.Unix(1_700_000_000, 0).UnixNano()
	return native.Record{
		TraceID: reviewTraceID, SpanID: id, ParentSpanID: parent, Name: operation,
		StartUnixNano: base + start*int64(time.Millisecond), EndUnixNano: base + end*int64(time.Millisecond),
		Attributes: map[string]any{"gen_ai.operation.name": operation, "gen_ai.conversation.id": "review-session"},
		Scope:      model.Scope{Name: "github.copilot", Version: "1.0.117"},
	}
}

func reviewStore(records []native.Record, observed time.Time) *store {
	s := &store{Version: 1, Cursors: map[string]*cursor{}, Records: map[string]storedRecord{}, Seen: map[string]bool{}, Completed: map[string]bool{}, Outbox: map[string]*batch{}, Hints: map[string]string{}}
	for _, record := range records {
		key := recordKey(record)
		s.Records[key] = storedRecord{Record: record, SeenAt: observed.UnixNano()}
		s.Seen[key] = true
	}
	return s
}

func TestReviewNestedInvocationSurvivesParentCompaction(t *testing.T) {
	now := time.Unix(1_700_000_010, 0)
	outer := reviewRecord("1111111111111111", "", "invoke_agent", 100, 1000)
	tool := reviewRecord("2222222222222222", outer.SpanID, "execute_tool", 200, 900)
	tool.Attributes["gen_ai.tool.name"], tool.Attributes["gen_ai.tool.call.id"] = "delegate", "review-delegation"
	inner := reviewRecord("3333333333333333", tool.SpanID, "invoke_agent", 300, 800)
	chat := reviewRecord("4444444444444444", inner.SpanID, "chat", 400, 700)
	chat.Attributes["gen_ai.request.model"] = "local-review-model"
	s := reviewStore([]native.Record{chat, inner, tool, outer}, now)
	if err := prepareBatches(s, Options{Config: config.Config{CaptureContent: "none"}, SettleDelay: -1, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	if len(s.Outbox) != 2 || s.Outbox[recordKey(outer)] == nil || s.Outbox[recordKey(inner)] == nil {
		t.Fatalf("preparing the parent retired the nested invocation before it could form a batch: %#v", s.Outbox)
	}
	parentCalls, childCalls := 0, 0
	for _, span := range s.Outbox[recordKey(outer)].Spans {
		if span.Name == "llm" {
			parentCalls++
		}
	}
	for _, span := range s.Outbox[recordKey(inner)].Spans {
		if span.Name == "llm" {
			childCalls++
		}
		if span.Name == "invoke_agent" && span.ParentID != tool.SpanID {
			t.Fatalf("nested causal parent was lost: %#v", span)
		}
	}
	if parentCalls != 0 || childCalls != 1 {
		t.Fatalf("nested calls were duplicated or lost: parent=%d child=%d", parentCalls, childCalls)
	}
}

func TestReviewLateChildExtendsInvocationSettleWindow(t *testing.T) {
	firstSeen := time.Unix(1_700_000_010, 0)
	now := firstSeen.Add(3 * time.Second)
	root := reviewRecord("1111111111111111", "", "invoke_agent", 100, 1000)
	first := reviewRecord("2222222222222222", root.SpanID, "chat", 200, 400)
	late := reviewRecord("3333333333333333", root.SpanID, "chat", 500, 800)
	s := reviewStore([]native.Record{root, first}, firstSeen)
	s.Records[recordKey(late)] = storedRecord{Record: late, SeenAt: now.UnixNano()}
	s.Seen[recordKey(late)] = true
	options := Options{Config: config.Config{CaptureContent: "none"}, SettleDelay: 2 * time.Second, Now: func() time.Time { return now }}
	if err := prepareBatches(s, options); err != nil {
		t.Fatal(err)
	}
	if len(s.Outbox) != 0 {
		t.Fatal("a late child must extend the quiet interval even when the root was observed more than two seconds ago")
	}
	now = now.Add(2*time.Second + time.Nanosecond)
	if err := prepareBatches(s, options); err != nil {
		t.Fatal(err)
	}
	b := s.Outbox[recordKey(root)]
	if b == nil {
		t.Fatal("settled invocation was not prepared")
	}
	calls := 0
	for _, span := range b.Spans {
		if span.Name == "llm" {
			calls++
		}
	}
	if calls != 2 {
		t.Fatalf("late child was lost: got %d calls", calls)
	}
}

func reviewNativeLine(t *testing.T, record native.Record) []byte {
	t.Helper()
	timestamp := func(ns int64) []int64 { return []int64{ns / 1_000_000_000, ns % 1_000_000_000} }
	body, err := json.Marshal(map[string]any{
		"type": "span", "traceId": record.TraceID, "spanId": record.SpanID,
		"parentSpanId": record.ParentSpanID, "name": record.Name,
		"startTime": timestamp(record.StartUnixNano), "endTime": timestamp(record.EndUnixNano),
		"attributes": record.Attributes, "resource": map[string]any{"attributes": record.Resource},
		"instrumentationScope": map[string]any{"name": record.Scope.Name, "attributes": record.Scope.Attributes},
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(body, '\n')
}

func TestReviewPersistentRecordsSanitizeSerializedContent(t *testing.T) {
	for _, capture := range []string{"preview", "none"} {
		t.Run(capture, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "native.jsonl")
			tool := reviewRecord("2222222222222222", "1111111111111111", "execute_tool", 200, 400)
			tool.Attributes["gen_ai.tool.name"] = "review_tool"
			tool.Attributes["gen_ai.tool.call.arguments"] = `{"safe":"retained-value","nested":{"password":"nested-private-password","authorization":"raw-authorization-value"}}`
			tool.Attributes["gen_ai.tool.call.result"] = `{"result":"private-result","api_key":"private-key-value"}`
			tool.Attributes["gen_ai.input.messages"] = `[{"role":"user","parts":[{"type":"text","content":"private-input-content"}]}]`
			tool.Attributes["gen_ai.system_instructions"] = "private-system-content"
			tool.Attributes["gen_ai.tool.definitions"] = "private-schema-content"
			tool.Attributes["github.copilot.context.skills"] = `[{"path":"private-context-path"}]`
			tool.Scope.Attributes = map[string]any{"unexpected": "private-scope-content"}
			tool.Resource = map[string]any{"service.name": "github-copilot", "Authorization": "private-resource-credential"}
			if err := os.WriteFile(path, reviewNativeLine(t, tool), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{Enabled: true, CaptureContent: capture, MaxChars: 1000, StateDir: filepath.Join(dir, "state"), LogFile: filepath.Join(dir, "hooks.json"), NativeFiles: []string{path}}
			crash := errors.New("review stop after durable commit")
			err := ProcessOnce(Options{Config: cfg, SettleDelay: -1, AfterCommit: func() error { return crash }})
			if !errors.Is(err, crash) {
				t.Fatalf("expected the crash boundary after durable ingestion, got %v", err)
			}
			body, err := os.ReadFile(filepath.Join(cfg.StateDir, "collector.json"))
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"nested-private-password", "raw-authorization-value", "private-key-value", "private-resource-credential", "private-scope-content", "private-system-content", "private-schema-content", "private-context-path"} {
				if bytes.Contains(body, []byte(forbidden)) {
					t.Errorf("durable collector state retained %q in capture mode %s", forbidden, capture)
				}
			}
			if capture == "none" {
				for _, forbidden := range []string{"private-input-content", "private-result", "retained-value"} {
					if bytes.Contains(body, []byte(forbidden)) {
						t.Errorf("capture=none retained content %q in durable state", forbidden)
					}
				}
			} else {
				if !bytes.Contains(body, []byte("retained-value")) {
					t.Fatal("sanitization discarded safe Tool arguments instead of recursively sanitizing their parsed JSON")
				}
				persisted, err := loadStore(filepath.Join(cfg.StateDir, "collector.json"))
				if err != nil {
					t.Fatal(err)
				}
				args, ok := persisted.Records[recordKey(tool)].Record.Attributes["gen_ai.tool.call.arguments"].(map[string]any)
				if !ok {
					t.Fatal("serialized Tool argument JSON was not decoded before durable sanitization")
				}
				nested, ok := args["nested"].(map[string]any)
				if !ok || nested["password"] != "[REDACTED]" {
					t.Fatalf("credential-shaped nested keys were not sanitized: %#v", args)
				}
			}
		})
	}
}

func TestReviewPendingOutboxHonorsCurrentCaptureSetting(t *testing.T) {
	dir := t.TempDir()
	root := reviewRecord("1111111111111111", "", "invoke_agent", 100, 1000)
	child := reviewRecord("2222222222222222", root.SpanID, "chat", 200, 800)
	const privateInput = "queued-private-input"
	const privateOutput = "queued-private-output"
	root.Attributes["gen_ai.input.messages"] = `[{"role":"user","parts":[{"type":"text","content":"` + privateInput + `"}]}]`
	root.Attributes["gen_ai.output.messages"] = `[{"role":"assistant","parts":[{"type":"text","content":"` + privateOutput + `"}]}]`
	child.Attributes["gen_ai.output.messages"] = root.Attributes["gen_ai.output.messages"]
	now := time.Unix(1_700_000_010, 0)
	s := reviewStore([]native.Record{root, child}, now)
	if err := prepareBatches(s, Options{Config: config.Config{CaptureContent: "preview", MaxChars: 1000}, SettleDelay: -1, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	b := s.Outbox[recordKey(root)]
	if b == nil {
		t.Fatal("test did not prepare its pending batch")
	}
	originalIDs := map[string]bool{}
	for _, span := range b.Spans {
		originalIDs[span.SpanID] = true
	}
	stateDir := filepath.Join(dir, "state")
	if err := saveStore(filepath.Join(stateDir, "collector.json"), s); err != nil {
		t.Fatal(err)
	}
	var sent [][]byte
	client := &http.Client{Transport: reviewRoundTripper(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sent = append(sent, body)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	cfg := config.Config{Enabled: true, CaptureContent: "none", MaxChars: 1000, StateDir: stateDir, LogFile: filepath.Join(dir, "hooks.json"), Transport: transport.Config{Endpoint: "http://local-collector.invalid", TracePath: "traces", MetricsPath: "metrics", Headers: map[string]string{"Content-Encoding": "identity"}}}
	if err := ProcessOnce(Options{Config: cfg, HTTPClient: client, SettleDelay: -1, RetryDelay: -1, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	if len(sent) == 0 {
		t.Fatal("pending batch was not retried")
	}
	seenIDs := map[string]bool{}
	for _, body := range sent {
		if bytes.Contains(body, []byte(privateInput)) || bytes.Contains(body, []byte(privateOutput)) {
			t.Fatal("pending upload retried content captured before the user switched to capture=none")
		}
		request, err := proto.DecodeExportTraceServiceRequest(body)
		if err != nil {
			continue // The other signal is a Metrics request.
		}
		for _, resource := range request.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					seenIDs[hex.EncodeToString(span.SpanID)] = true
				}
			}
		}
	}
	for id := range originalIDs {
		if !seenIDs[id] {
			t.Fatalf("applying current privacy changed or lost pending Span ID %s", id)
		}
	}
	body, err := os.ReadFile(filepath.Join(stateDir, "collector.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), privateInput) || strings.Contains(string(body), privateOutput) {
		t.Fatal("completed durable state retained prior captured content")
	}
}

func TestReplayAppliesCurrentRootUsagePolicy(t *testing.T) {
	cfg := collectorTestConfig(t)
	root := reviewRecord("1111111111111111", "", "invoke_agent", 100, 1000)
	call := reviewRecord("2222222222222222", root.SpanID, "chat", 200, 800)
	call.Attributes["gen_ai.usage.input_tokens"] = 11
	call.Attributes["gen_ai.usage.output_tokens"] = 7
	now := time.Now()
	s := reviewStore([]native.Record{root, call}, now)
	if err := prepareBatches(s, Options{Config: cfg, SettleDelay: -1}); err != nil {
		t.Fatal(err)
	}
	b := s.Outbox[recordKey(root)]
	if b == nil {
		t.Fatal("invocation was not prepared")
	}
	for index := range b.Spans {
		if b.Spans[index].Name == "invoke_agent" {
			b.Spans[index].Attributes["gen_ai.usage.input_tokens"] = 11
			b.Spans[index].Attributes["gtrace.usage"] = `{"input":11,"output":7}`
			b.Spans[index].Attributes["usage_input_tokens"] = 11
		}
	}
	if err := saveStore(filepath.Join(cfg.StateDir, "collector.json"), s); err != nil {
		t.Fatal(err)
	}
	checkedRoot, checkedCall := false, false
	client := &http.Client{Transport: reviewRoundTripper(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/traces") {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := proto.DecodeExportTraceServiceRequest(body)
			if err != nil {
				t.Fatal(err)
			}
			for _, resource := range decoded.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						if span.Name == "invoke_agent" {
							checkedRoot = true
							for _, attr := range span.Attributes {
								if strings.HasPrefix(attr.Key, "gen_ai.usage.") || strings.HasPrefix(attr.Key, "gtrace.usage") || strings.HasPrefix(attr.Key, "usage_") {
									t.Errorf("legacy root usage was replayed: %s", attr.Key)
								}
							}
						}
						if span.Name == "llm" {
							for _, attr := range span.Attributes {
								if attr.Key == "gen_ai.usage.input_tokens" && attr.Value.IntValue != nil && *attr.Value.IntValue == 11 {
									checkedCall = true
								}
							}
						}
					}
				}
			}
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if err := ProcessOnce(Options{Config: cfg, HTTPClient: client, SettleDelay: -1, RetryDelay: -1}); err != nil {
		t.Fatal(err)
	}
	if !checkedRoot || !checkedCall {
		t.Fatalf("root=%v call=%v", checkedRoot, checkedCall)
	}
}
