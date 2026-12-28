package integration_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	copilotreceiver "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
)

// Replay native exporter packets through the real processor and HTTP/protobuf
// uploader. Neither a product runtime nor an external model/backend is started.
func TestCopilotInputAndNumericToolRegressionOTLP(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "adapters", "copilot", "native", "testdata", "harness-integrations-title-reminder.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Reminder string `json:"reminder"`
	}
	if err := json.Unmarshal(body, &fixture); err != nil || fixture.Reminder == "" {
		t.Fatalf("invalid observed Harness reminder fixture: %v", err)
	}
	const session = "privacy-fixture-session"
	const date = "<current_datetime>2026-12-11T19:53:03.962+08:00</current_datetime>\n\n"
	const userText = "Keep <customer id=\"1000\">value</customer>.\n\n<system_reminder>\nUser-authored XML stays here.\n</system_reminder>\n\n```xml\n<current_datetime>literal</current_datetime>\n```"
	contextReminder := "\n\n<system_reminder>\n<context_window>\nFirst context window id: " + session + ":v2:0\nCurrent context window id: " + session + ":v2:0\nContext window number: 1\n</context_window>\n</system_reminder>"
	for _, tc := range []struct {
		name, targetName, tail, template string
	}{
		{"cli", copilottarget.CLI, contextReminder, "datetime_context_window"},
		{"harness", copilottarget.VSCode, fixture.Reminder, "datetime_harness_integrations_title"},
	} {
		for _, mode := range []string{"full", "preview"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				wrapped := date + userText + tc.tail
				got := runCopilotNormalizationPacket(t, tc.targetName, mode, wrapped, wrapped)
				control := runCopilotNormalizationPacket(t, tc.targetName, mode, "Synthetic unwrapped control", wrapped)
				assertCopilotTargetIdentity(t, got, tc.targetName, "")
				assertCopilotMetricMeasurementsEqual(t, got.metrics, control.metrics)
				if len(got.spans) != 3 {
					t.Fatalf("expected one root, LLM and tool; got %d spans", len(got.spans))
				}
				var root, llm, tool otlp.Span
				for _, span := range got.spans {
					switch span.Name {
					case "invoke_agent":
						root = span
					case "llm":
						llm = span
					case "tool:web_fetch":
						tool = span
					default:
						t.Fatalf("unexpected operation %q", span.Name)
					}
				}
				for key, want := range map[string]string{
					"input_preview": strings.Join(strings.Fields(userText), " "), "gtrace.observation.input": strings.Join(strings.Fields(userText), " "),
					"copilot.input.normalization": "extracted", "copilot.input.template": tc.template,
				} {
					if value := attribute(root.Attributes, key).StringValue; value == nil || *value != want {
						t.Fatalf("root %s did not match the extracted user XML or normalization marker", key)
					}
				}
				if value := attribute(root.Attributes, "input_length").IntValue; value == nil || *value != int64(utf8.RuneCountInString(userText)) {
					t.Fatal("root input length was not recomputed from the extracted text")
				}
				wantInput := copilotNormalizationMessages(t, "user", userText)
				if value := attribute(root.Attributes, "gen_ai.input.messages").StringValue; value == nil || *value != wantInput {
					t.Fatal("root standard input and preview diverged")
				}
				wantLLM := copilotNormalizationMessages(t, "user", wrapped)
				if value := attribute(llm.Attributes, "gen_ai.input.messages").StringValue; value == nil || *value != wantLLM {
					t.Fatal("LLM original request text was changed or truncated")
				}
				for _, span := range control.spans {
					if span.Name == "llm" && !reflect.DeepEqual(span, llm) {
						t.Fatal("root extraction changed the exported LLM span")
					}
				}
				for key, want := range map[string]int64{"gen_ai.usage.input_tokens": 42, "gen_ai.usage.output_tokens": 17, "gen_ai.usage.cache_read.input_tokens": 5} {
					if value := attribute(llm.Attributes, key).IntValue; value == nil || *value != want {
						t.Fatalf("LLM %s changed", key)
					}
				}
				if attribute(llm.Attributes, "copilot.input.normalization").StringValue != nil {
					t.Fatal("root-only normalization leaked onto the LLM")
				}
				for _, span := range []otlp.Span{root, llm, tool} {
					if hex.EncodeToString(span.TraceID) != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
						t.Fatal("native Trace ID changed")
					}
				}
				if hex.EncodeToString(root.SpanID) != "bbbbbbbbbbbbbbbb" || hex.EncodeToString(llm.SpanID) != "cccccccccccccccc" || hex.EncodeToString(tool.SpanID) != "dddddddddddddddd" || !bytes.Equal(llm.ParentSpanID, root.SpanID) || !bytes.Equal(tool.ParentSpanID, llm.SpanID) {
					t.Fatal("native operation identity or parent changed")
				}
				args := attribute(tool.Attributes, "gen_ai.tool.call.arguments")
				result := attribute(tool.Attributes, "gen_ai.tool.call.result")
				copilotNormalizationAssertInt(t, copilotNormalizationField(t, args, "max_length"), 1000)
				copilotNormalizationAssertDouble(t, copilotNormalizationField(t, args, "ratio"), 0.25)
				if v := copilotNormalizationField(t, args, "label").StringValue; v == nil || *v != "1000" {
					t.Fatal("a real numeric-looking string was converted")
				}
				if v := copilotNormalizationField(t, args, "enabled").BoolValue; v == nil || !*v {
					t.Fatal("a boolean tool argument changed")
				}
				nested := copilotNormalizationField(t, args, "nested")
				copilotNormalizationAssertInt(t, copilotNormalizationField(t, nested, "integer"), -2)
				copilotNormalizationAssertDouble(t, copilotNormalizationField(t, nested, "decimal"), 1.5)
				items := copilotNormalizationField(t, args, "items").ArrayValue
				if items == nil || len(items.Values) != 3 {
					t.Fatal("nested numeric array changed shape")
				}
				copilotNormalizationAssertInt(t, items.Values[0], 0)
				copilotNormalizationAssertDouble(t, items.Values[1], 3.25)
				if v := items.Values[2].StringValue; v == nil || *v != "7" {
					t.Fatal("nested array string changed type")
				}
				copilotNormalizationAssertInt(t, copilotNormalizationField(t, result, "status"), 200)
				copilotNormalizationAssertDouble(t, copilotNormalizationField(t, copilotNormalizationField(t, result, "nested"), "retry_after"), 0.5)
				counts := copilotNormalizationField(t, result, "counts").ArrayValue
				if counts == nil || len(counts.Values) != 3 {
					t.Fatal("nested result array changed shape")
				}
				copilotNormalizationAssertInt(t, counts.Values[0], 1)
				copilotNormalizationAssertDouble(t, counts.Values[1], 2.75)
			})
		}
	}
}

func runCopilotNormalizationPacket(t *testing.T, targetName, mode, rootText, llmText string) upload {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(home, "connector.json"))
	endpoint, requests := startReceiver(t, false, nil)
	path := filepath.Join(home, "gtrace.json")
	writeRuntimeConfig(t, path, endpoint, mode)
	p, err := copilotreceiver.NewProcessor(targetName, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	var packet map[string]any
	if err := json.Unmarshal(copilotPrivacyRequest(t), &packet); err != nil {
		t.Fatal(err)
	}
	spans := packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	for i, replacements := range []map[string]string{
		{"gen_ai.input.messages": copilotNormalizationMessages(t, "user", rootText)},
		{"gen_ai.input.messages": copilotNormalizationMessages(t, "user", llmText)},
		{
			"gen_ai.tool.name":           "web_fetch",
			"gen_ai.tool.call.arguments": `{"max_length":1000,"ratio":0.25,"enabled":true,"label":"1000","nested":{"integer":-2,"decimal":1.5},"items":[0,3.25,"7"]}`,
			"gen_ai.tool.call.result":    `{"status":200,"nested":{"retry_after":0.5},"counts":[1,2.75,"3"]}`,
		},
	} {
		span := spans[i].(map[string]any)
		for _, raw := range span["attributes"].([]any) {
			attr := raw.(map[string]any)
			if value, ok := replacements[attr["key"].(string)]; ok {
				attr["value"] = map[string]any{"stringValue": value}
			}
		}
	}
	llm := spans[1].(map[string]any)
	llm["attributes"] = append(llm["attributes"].([]any), map[string]any{"key": "gen_ai.usage.cache_read.input_tokens", "value": map[string]any{"intValue": "5"}})
	body, err := json.Marshal(packet)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		if err := p.Process(ctx, "traces", "application/json", body); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if stats := p.Stats(); stats.AcceptedSpans != 3 || stats.DuplicateSpans != 3 || stats.CompletedBatches != 1 {
		t.Fatalf("duplicate packet did not produce exactly one upload: %#v", stats)
	}
	return decodeUpload(t, requests())
}

func copilotNormalizationMessages(t *testing.T, role, text string) string {
	t.Helper()
	body, err := json.Marshal([]any{map[string]any{"role": role, "parts": []any{map[string]any{"type": "text", "content": text}}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func copilotNormalizationField(t *testing.T, value otlp.AnyValue, key string) otlp.AnyValue {
	t.Helper()
	if value.KVListValue == nil {
		t.Fatalf("expected a structured object containing %q", key)
	}
	for _, field := range value.KVListValue.Values {
		if field.Key == key {
			return field.Value
		}
	}
	t.Fatalf("missing structured field %q", key)
	return otlp.AnyValue{}
}

func copilotNormalizationAssertInt(t *testing.T, value otlp.AnyValue, want int64) {
	t.Helper()
	if value.IntValue == nil || *value.IntValue != want || value.StringValue != nil {
		t.Fatalf("expected integer %d, got %#v", want, value)
	}
}

func copilotNormalizationAssertDouble(t *testing.T, value otlp.AnyValue, want float64) {
	t.Helper()
	if value.DoubleValue == nil || *value.DoubleValue != want || value.StringValue != nil {
		t.Fatalf("expected double %g, got %#v", want, value)
	}
}
