package integration_test

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	codexconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/codex/config"
	codexhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/codex/hook"
	omphook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/omp/hook"
	pihook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

const (
	tracePath   = "/v1/write/otel-llm"
	metricsPath = "/v1/write/otel-metrics"
	findingsKey = "gtrace.risk.findings"

	phone      = "+1-202-555-0147"
	credential = "fixture-credential-DO-NOT-USE"

	redactionPolicy = `{
		"privacy": {"defaults": {
			"categories": {"assistantOutput": false},
			"rules": [
				{"id": "fixture-phone", "category": "userInput", "pattern": "\\+1-202-555-0147", "action": "mask"},
				{"id": "fixture-credential", "category": "toolArguments", "fieldPath": "gen_ai.tool.call.arguments.items.*.token", "pattern": "fixture-credential-DO-NOT-USE", "action": "replace", "replacement": "fixture-value-replaced", "riskType": "fixture_credential"},
				{"id": "fixture-disabled-risk", "pattern": "privacy-assistant-marker", "action": "keep", "riskType": "fixture_disabled"}
			]
		}}
	}`
)

type contentCategory struct {
	key     string
	markers []string
}

var categories = []contentCategory{
	{"userInput", []string{"privacy-user-marker", phone}},
	{"assistantOutput", []string{"privacy-assistant-marker"}},
	{"toolArguments", []string{"privacy-arguments-marker", "privacy-command-marker"}},
	{"toolResults", []string{"privacy-result-marker", "privacy-error-marker"}},
	{"systemInstructions", []string{"privacy-system-marker", "privacy-developer-marker"}},
	{"attachments", nil},
}

func TestPrivacyOTLP(t *testing.T) {
	for _, adapter := range []string{"codex", "omp", "pi"} {
		t.Run(adapter, func(t *testing.T) {
			run, requests := startAdapter(t, adapter, "preview", "", false)
			if !run() {
				t.Fatal("legacy hook failed")
			}
			baseline := decodeUpload(t, requests())
			baseline.assertMetadata(t)
			baseline.assertContent(t, "")
			baseline.assertCopies(t, adapter, "")
			baseline.assertTraceMarker(t, credential, adapter == "codex")

			for _, disabled := range categories {
				t.Run(disabled.key, func(t *testing.T) {
					// Disable a category for this adapter, leaving another independently
					// controlled category enabled by the per-agent override.
					enabled := "userInput"
					if disabled.key == enabled {
						enabled = "toolResults"
					}
					policy, err := json.Marshal(map[string]any{
						"privacy": map[string]any{
							"defaults": map[string]any{
								"categories": map[string]bool{disabled.key: false, enabled: false},
							},
							"agents": map[string]any{
								adapter: map[string]any{"categories": map[string]bool{enabled: true}},
							},
						},
					})
					if err != nil {
						t.Fatal(err)
					}

					run, requests := startAdapter(t, adapter, "preview", string(policy), false)
					if !run() {
						t.Fatal("hook failed with category policy")
					}
					got := decodeUpload(t, requests())
					got.assertContent(t, disabled.key)
					got.assertCopies(t, adapter, disabled.key)
					got.assertSameTelemetry(t, baseline)
				})
			}
			t.Run("tool-arguments-disable-detection", func(t *testing.T) {
				policy := strings.Replace(redactionPolicy, `"assistantOutput": false`, `"toolArguments": false`, 1)
				run, requests := startAdapter(t, adapter, "full", policy, false)
				if !run() {
					t.Fatal("hook failed with tool arguments disabled")
				}
				got := decodeUpload(t, requests())
				for _, marker := range []string{"privacy-arguments-marker", "privacy-command-marker", credential,
					"fixture-value-replaced", "fixture_credential"} {
					got.assertTraceMarker(t, marker, false)
				}
				got.assertTraceMarker(t, "fixture_disabled", true)
				got.assertSameTelemetry(t, baseline)
			})

			for _, tc := range []struct {
				name, mode, policy string
			}{
				{"none", "none", `{"privacy":{"defaults":{"categories":{"userInput":true,"toolResults":true}}}}`},
				{"invalid-policy", "full", `{"privacy":{"defaults":{"rules":[{"id":"privacy-invalid-pattern-marker","pattern":"[","action":"drop"}]}}}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					run, requests := startAdapter(t, adapter, tc.mode, tc.policy, false)
					if !run() {
						t.Fatal("hook failed instead of delivering metadata")
					}
					got := decodeUpload(t, requests())
					got.assertContent(t, "all")
					got.assertTraceMarker(t, credential, false)
					got.assertTraceMarker(t, "privacy-invalid-pattern-marker", false)
					got.assertSameTelemetry(t, baseline)
				})
			}

			t.Run("redaction-and-retry", func(t *testing.T) {
				run, requests := startAdapter(t, adapter, "full", redactionPolicy, true)
				if run() {
					t.Fatal("hook should report the first metrics upload failure")
				}
				if !run() {
					t.Fatal("metrics retry failed")
				}
				if !run() {
					t.Fatal("replayed completed turn failed")
				}
				attempts := requests()
				if len(attempts) != 3 || attempts[0].path != tracePath ||
					attempts[1].path != metricsPath || attempts[2].path != metricsPath {
					t.Fatal("expected one trace upload and two metrics attempts, with no completed-turn replay")
				}
				if !bytes.Equal(attempts[1].body, attempts[2].body) {
					t.Fatal("metrics payload changed on retry")
				}

				got := decodeUpload(t, []request{attempts[0], attempts[2]})
				got.assertSameTelemetry(t, baseline)
				got.assertRedacted(t)
			})
		})
	}
}

type request struct {
	path string
	body []byte
}

func startAdapter(t *testing.T, adapter, mode, policy string, failMetricsOnce bool) (func() bool, func() []request) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	connectorConfig := filepath.Join(home, "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", connectorConfig)
	if policy != "" {
		writeFile(t, connectorConfig, []byte(policy))
	}
	endpoint, requests := startReceiver(t, failMetricsOnce, nil)
	if adapter == "codex" {
		t.Setenv("CODEX_HOME", filepath.Join(home, "codex-home"))
		configPath := agentfiles.ConfigPath(home, "codex")
		if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
			t.Fatal(err)
		}
		writeRuntimeConfig(t, configPath, endpoint, mode)
		cfg, err := codexconfig.Resolve(codexconfig.ResolveOptions{Home: home, Cwd: home})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(home, "rollout.jsonl")
		writeFile(t, path, fixture(t, "privacy-codex.jsonl"))
		return func() bool {
			return codexhook.RunWithOptions(codexhook.RunOptions{
				Config: &cfg, Input: &codexhook.Input{TranscriptPath: path},
			}) == nil
		}, requests
	}

	runtimeConfig := filepath.Join(home, "runtime.json")
	writeRuntimeConfig(t, runtimeConfig, endpoint, mode)
	stateDir := filepath.Join(home, "state")
	snapshot := filepath.Join(stateDir, "queue", "privacy-fixture.json")
	if err := os.MkdirAll(filepath.Dir(snapshot), 0700); err != nil {
		t.Fatal(err)
	}
	body := fixture(t, "privacy-native.json")
	return func() bool {
		// OMP removes a failed handoff. Recreate the same input to exercise the
		// persisted per-signal state without changing the handoff fingerprint.
		if _, err := os.Stat(snapshot); os.IsNotExist(err) {
			writeFile(t, snapshot, body)
		} else if err != nil {
			t.Fatal(err)
		}
		args := []string{"--snapshot", snapshot, "--config", runtimeConfig}
		if adapter == "omp" {
			return omphook.RunCLI(args) == 0
		}
		lock := filepath.Join(stateDir, "pi-worker.lock")
		writeFile(t, lock, nil)
		return pihook.RunCLI(append(args, "--drain", "--worker-lock", lock)) == 0
	}, requests
}

func startReceiver(t *testing.T, failMetricsOnce bool, beforeReply func(path string)) (string, func() []request) {
	t.Helper()
	var mu sync.Mutex
	var received []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("invalid OTLP HTTP method or content type")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error("invalid OTLP gzip body")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer gz.Close()
			reader = gz
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Error("cannot read OTLP request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if beforeReply != nil {
			beforeReply(r.URL.Path)
		}
		mu.Lock()
		defer mu.Unlock()
		received = append(received, request{r.URL.Path, body})
		if r.URL.Path == metricsPath && failMetricsOnce {
			failMetricsOnce = false
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []request {
		mu.Lock()
		defer mu.Unlock()
		return append([]request(nil), received...)
	}
}

func fixtureResource() map[string]any {
	return map[string]any{
		"host":       "fixture-host.example.invalid",
		"username":   "fixture-user",
		"user.email": "fixture-user@example.invalid",
		"cwd":        "/synthetic/privacy-validation",
	}
}

func writeRuntimeConfig(t *testing.T, path, endpoint, mode string) {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{
		"enabled": true, "endpoint": endpoint, "tracePath": tracePath, "metricsPath": metricsPath,
		"captureContent": mode, "max_chars": 4096, "timeout_ms": 5000, "resourceAttributes": fixtureResource(),
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, cfg)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func writeFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}

type upload struct {
	trace    []byte
	spans    []otlp.Span
	resource []otlp.KeyValue
	metrics  []byte
}

func decodeUpload(t *testing.T, requests []request) upload {
	t.Helper()
	if len(requests) != 2 || requests[0].path != tracePath || requests[1].path != metricsPath {
		t.Fatal("expected one trace request followed by one metrics request")
	}

	got := upload{trace: requests[0].body, metrics: requests[1].body}
	trace, err := proto.DecodeExportTraceServiceRequest(got.trace)
	if err != nil {
		t.Fatal("invalid OTLP trace protobuf")
	}
	if len(trace.ResourceSpans) != 1 {
		t.Fatal("expected one resource in trace export")
	}
	got.resource = trace.ResourceSpans[0].Resource.Attributes
	for _, scope := range trace.ResourceSpans[0].ScopeSpans {
		got.spans = append(got.spans, scope.Spans...)
	}

	metrics, err := proto.DecodeExportMetricsServiceRequest(got.metrics)
	if err != nil {
		t.Fatal("invalid OTLP metrics protobuf")
	}
	if len(metrics.ResourceMetrics) != 1 {
		t.Fatal("expected one resource in metrics export")
	}
	want := map[string]bool{
		"gen_ai.workflow.duration": false, "gen_ai.agent.operation.duration": false,
		"gen_ai.agent.operation.count": false, "gen_ai.client.token.usage": false,
	}
	for _, scope := range metrics.ResourceMetrics[0].ScopeMetrics {
		for _, metric := range scope.Metrics {
			if _, known := want[metric.Name]; !known {
				t.Fatalf("unexpected metric %q", metric.Name)
			}
			want[metric.Name] = metric.Sum != nil && len(metric.Sum.DataPoints) > 0 ||
				metric.Histogram != nil && len(metric.Histogram.DataPoints) > 0
		}
	}
	for name, present := range want {
		if !present {
			t.Errorf("metric %s has no data points", name)
		}
	}
	return got
}

func (got upload) assertTraceMarker(t *testing.T, marker string, present bool) {
	t.Helper()
	if bytes.Contains(got.trace, []byte(marker)) != present {
		t.Errorf("trace marker %q present = %t, want %t", marker, !present, present)
	}
	if bytes.Contains(got.metrics, []byte(marker)) {
		t.Errorf("content marker %q leaked into metrics", marker)
	}
}

func (got upload) assertContent(t *testing.T, disabled string) {
	t.Helper()
	for _, category := range categories {
		for _, marker := range category.markers {
			got.assertTraceMarker(t, marker, disabled != "all" && disabled != category.key)
		}
	}
	// These adapters did not export attachment payloads before category controls.
	got.assertTraceMarker(t, "privacy-attachment-marker", false)
	if disabled == "all" {
		got.assertTraceMarker(t, findingsKey, false)
	}
}

func (got upload) assertCopies(t *testing.T, adapter, disabled string) {
	t.Helper()
	type contentCopy struct{ category, span, key, content string }
	want := []contentCopy{
		{"userInput", "invoke_agent", "input_preview", "privacy-user-marker"},
		{"userInput", "llm", "gen_ai.input.messages", "privacy-user-marker"},
		{"assistantOutput", "assistant", "output_preview", "privacy-assistant-marker"},
		{"toolArguments", "tool:exec_command", "tool_command", "privacy-command-marker"},
		{"toolArguments", "tool:exec_command", "gen_ai.tool.call.arguments", "privacy-arguments-marker"},
		{"toolResults", "tool:exec_command", "gen_ai.tool.call.result", "privacy-result-marker"},
		{"toolResults", "llm", "gen_ai.input.messages", "privacy-result-marker"},
		{"toolArguments", "llm", "gen_ai.output.messages", "privacy-arguments-marker"},
	}
	if adapter == "codex" {
		want = append(want, contentCopy{"systemInstructions", "llm", "gen_ai.system_instructions", "privacy-developer-marker"})
	} else {
		want = append(want,
			contentCopy{"systemInstructions", "llm", "gen_ai.input.messages", "privacy-developer-marker"},
			contentCopy{"assistantOutput", "llm", "gen_ai.input.messages", "privacy-assistant-marker"},
			contentCopy{"toolArguments", "llm", "gen_ai.input.messages", "privacy-arguments-marker"},
		)
	}
	for _, copy := range want {
		if copy.category == disabled {
			continue
		}
		var present bool
		for _, span := range got.spans {
			if span.Name != copy.span {
				continue
			}
			value, _ := json.Marshal(attribute(span.Attributes, copy.key))
			if bytes.Contains(value, []byte(copy.content)) {
				present = true
			}
		}
		if !present {
			t.Errorf("fixture did not reach %s attribute %s", copy.span, copy.key)
		}
	}
}

func (got upload) assertMetadata(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"host": "fixture-host.example.invalid", "username": "fixture-user",
		"user.email": "fixture-user@example.invalid", "cwd": "/synthetic/privacy-validation",
	} {
		if got := attribute(got.resource, key).StringValue; got == nil || *got != value {
			t.Errorf("missing resource metadata %q", key)
		}
	}
	var root *otlp.Span
	llmIDs := make(map[string]bool)
	for i := range got.spans {
		span := &got.spans[i]
		switch span.Name {
		case "invoke_agent":
			if root != nil {
				t.Fatal("multiple root spans for fixture")
			}
			root = span
			if session := attribute(span.Attributes, "session_id").StringValue; session == nil || *session != "privacy-fixture-session" {
				t.Error("missing root session ID")
			}
		case "llm":
			llmIDs[hex.EncodeToString(span.SpanID)] = true
			if tokens := attribute(span.Attributes, "gen_ai.usage.input_tokens").IntValue; tokens == nil || *tokens <= 0 {
				t.Error("missing LLM input token usage")
			}
		}
	}
	if root == nil || len(root.ParentSpanID) != 0 || len(got.spans) < 5 {
		t.Fatal("incomplete fixture trace graph")
	}
	for _, span := range got.spans {
		if len(span.TraceID) != 16 || len(span.SpanID) != 8 || !bytes.Equal(span.TraceID, root.TraceID) ||
			span.StartTimeUnixNano >= span.EndTimeUnixNano ||
			span.StartTimeUnixNano < root.StartTimeUnixNano || span.EndTimeUnixNano > root.EndTimeUnixNano ||
			(span.Name != root.Name && !bytes.Equal(span.ParentSpanID, root.SpanID)) {
			t.Errorf("invalid timing, IDs, or parent relationship for %s", span.Name)
		}
		if span.Name == "tool:exec_command" {
			source := attribute(span.Attributes, "triggered_by.llm_span_id").StringValue
			if source == nil || !llmIDs[*source] {
				t.Error("tool span lost its triggering LLM reference")
			}
		}
	}
}

func (got upload) assertSameTelemetry(t *testing.T, baseline upload) {
	t.Helper()
	got.assertMetadata(t)
	if !bytes.Equal(got.metrics, baseline.metrics) {
		t.Error("privacy policy changed metadata-only metrics")
	}
	if len(got.spans) != len(baseline.spans) {
		t.Fatal("privacy policy changed the number of spans")
	}
	for i, want := range baseline.spans {
		span := got.spans[i]
		if span.Name != want.Name || span.StartTimeUnixNano != want.StartTimeUnixNano ||
			span.EndTimeUnixNano != want.EndTimeUnixNano || span.Status.Code != want.Status.Code {
			t.Errorf("privacy policy changed span identity, timing, or status for %s", want.Name)
		}
	}
}

func (got upload) assertFinding(t *testing.T) {
	t.Helper()
	var toolFinding bool
	for _, span := range got.spans {
		value := attribute(span.Attributes, findingsKey)
		if value.StringValue == nil {
			continue
		}
		var findings []map[string]string
		if err := json.Unmarshal([]byte(*value.StringValue), &findings); err != nil || len(findings) == 0 {
			t.Errorf("invalid structured findings on %s", span.Name)
			continue
		}
		for _, finding := range findings {
			if len(finding) != 6 || finding["trace_id"] != hex.EncodeToString(span.TraceID) ||
				finding["span_id"] != hex.EncodeToString(span.SpanID) ||
				finding["category"] == "assistantOutput" || finding["field_path"] == "" {
				t.Errorf("invalid or content-bearing structured finding on %s", span.Name)
			}
			if finding["rule_id"] == "fixture-credential" && span.Name == "tool:exec_command" {
				toolFinding = finding["risk_type"] == "fixture_credential" &&
					finding["category"] == "toolArguments" &&
					finding["field_path"] == "gen_ai.tool.call.arguments.*.*.*"
			}
		}
	}
	if !toolFinding {
		t.Error("missing credential finding referring to the originating tool span")
	}
	got.assertTraceMarker(t, findingsKey, true)
}

func (got upload) assertRedacted(t *testing.T) {
	t.Helper()
	for _, marker := range []string{phone, credential, "privacy-assistant-marker", "fixture-disabled-risk"} {
		got.assertTraceMarker(t, marker, false)
	}
	for _, marker := range []string{"privacy-user-marker [REDACTED]", "fixture-value-replaced", "privacy-result-marker"} {
		got.assertTraceMarker(t, marker, true)
	}
	got.assertFinding(t)
}

func attribute(attributes []otlp.KeyValue, key string) otlp.AnyValue {
	for _, attr := range attributes {
		if attr.Key == key {
			return attr.Value
		}
	}
	return otlp.AnyValue{}
}

func TestCodexCategoryNumberOTLP(t *testing.T) {
	const policy = `{"privacy":{"agents":{"codex":{"rules":[{"id":"test-number","category":"userInput","pattern":"\\b[0-9]{12}\\b","action":"replace","replacement":"[BANK_CARD]"}]}}}}`
	for _, mode := range []string{"preview", "full"} {
		for _, digits := range []string{"12", "16"} {
			t.Run(mode+digits, func(t *testing.T) {
				run, requests := startAdapter(t, "codex", mode, strings.Replace(policy, "{12}", "{"+digits+"}", 1), false)
				path := filepath.Join(os.Getenv("HOME"), "rollout.jsonl")
				body := string(fixture(t, "privacy-codex.jsonl"))
				body = strings.NewReplacer("privacy-user-marker "+phone, "number 123456789012", "privacy-command-marker", "cmd 123456789012", "privacy-result-marker", "result 123456789012", "privacy-assistant-marker", "answer 123456789012").Replace(body)
				writeFile(t, path, []byte(body))
				if !run() {
					t.Fatal("hook failed")
				}
				got := decodeUpload(t, requests())
				want := "number [BANK_CARD]"
				if digits == "16" {
					want = "number 123456789012"
				}
				got.assertTraceMarker(t, "number 123456789012", digits == "16")
				got.assertTraceMarker(t, "[BANK_CARD]", digits == "12")
				for _, check := range []struct{ span, key, marker string }{
					{"invoke_agent", "input_preview", want}, {"llm", "input_preview", want}, {"llm", "gen_ai.input.messages", want},
					{"assistant", "output_preview", "answer 123456789012"}, {"llm", "gen_ai.output.messages", "answer 123456789012"},
					{"tool:exec_command", "tool_command", "cmd 123456789012"}, {"llm", "gen_ai.input.messages", "result 123456789012"},
				} {
					matched := false
					for _, span := range got.spans {
						if span.Name != check.span {
							continue
						}
						value, _ := json.Marshal(attribute(span.Attributes, check.key))
						if bytes.Contains(value, []byte(check.marker)) {
							matched = true
						}
					}
					if !matched {
						t.Errorf("missing %s in %s %s", check.marker, check.span, check.key)
					}
				}
			})
		}
	}
}
