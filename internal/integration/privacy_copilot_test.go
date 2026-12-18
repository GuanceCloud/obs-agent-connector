package integration_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	copilotreceiver "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

func TestCopilotPrivacyOTLP(t *testing.T) {
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		t.Run(targetName, func(t *testing.T) { testCopilotPrivacyOTLP(t, targetName) })
	}
}

func testCopilotPrivacyOTLP(t *testing.T, targetName string) {
	markers := map[string][]string{
		"userInput":          {"privacy-user-marker", phone},
		"assistantOutput":    {"privacy-assistant-marker"},
		"toolArguments":      {"privacy-arguments-marker", "privacy-command-marker", "privacy-schema-marker"},
		"toolResults":        {"privacy-result-marker"},
		"systemInstructions": {"privacy-system-marker", "privacy-developer-marker"},
		"attachments":        {"privacy-attachment-marker"},
	}
	baseline := runCopilotPrivacy(t, targetName, "full", "")
	for _, disabled := range []string{"userInput", "assistantOutput", "toolArguments", "toolResults", "systemInstructions", "attachments", "none"} {
		t.Run(disabled, func(t *testing.T) {
			mode, policy := "full", ""
			if disabled == "none" {
				mode = "none"
			} else {
				body, err := json.Marshal(map[string]any{"privacy": map[string]any{"agents": map[string]any{targetName: map[string]any{"categories": map[string]bool{disabled: false}}}}})
				if err != nil {
					t.Fatal(err)
				}
				policy = string(body)
			}
			got := runCopilotPrivacy(t, targetName, mode, policy)
			for category, values := range markers {
				present := disabled != "none" && disabled != category && !(disabled == "toolResults" && category == "attachments")
				for _, marker := range values {
					got.assertTraceMarker(t, marker, present)
				}
			}
			if disabled == "none" {
				got.assertTraceMarker(t, findingsKey, false)
			}
			assertCopilotMetricMeasurementsEqual(t, got.metrics, baseline.metrics)
			if len(got.spans) != len(baseline.spans) {
				t.Fatal("content privacy changed the business graph")
			}
			for i, span := range got.spans {
				want := baseline.spans[i]
				if span.Name != want.Name || !bytes.Equal(span.TraceID, want.TraceID) || !bytes.Equal(span.SpanID, want.SpanID) || !bytes.Equal(span.ParentSpanID, want.ParentSpanID) || span.StartTimeUnixNano != want.StartTimeUnixNano || span.EndTimeUnixNano != want.EndTimeUnixNano {
					t.Fatal("content privacy changed span identity or timing")
				}
			}
		})
	}
	t.Run("redaction", func(t *testing.T) {
		got := runCopilotPrivacy(t, targetName, "full", redactionPolicy)
		got.assertRedacted(t)
		assertCopilotMetricMeasurementsEqual(t, got.metrics, baseline.metrics)
	})
}

// Exercise the public embedded consumer and real HTTP upload transport. No
// product files, Hooks, native exporter files or model/provider calls are used.
func runCopilotPrivacy(t *testing.T, targetName, mode, policy string) upload {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	policyPath := filepath.Join(home, "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policyPath)
	if policy != "" {
		writeFile(t, policyPath, []byte(policy))
	}
	endpoint, requests := startReceiver(t, false, nil)
	path := filepath.Join(home, "gtrace.json")
	writeRuntimeConfig(t, path, endpoint, mode)
	p, err := copilotreceiver.NewProcessor(targetName, path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	body := copilotPrivacyRequest(t)
	for i := 0; i < 2; i++ {
		if err := p.Process(ctx, "traces", "application/json", body); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Process(ctx, "metrics", "application/json", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(ctx, "logs", "application/json", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	stats := p.Stats()
	if stats.AcceptedSpans != 3 || stats.DuplicateSpans != 3 || stats.CompletedBatches != 1 || stats.IgnoredMetrics != 1 || stats.IgnoredLogs != 1 {
		t.Fatalf("native replay or signals duplicated an upload: %#v", stats)
	}
	got := decodeUpload(t, requests()) // Verifies exactly four derived metric names.
	assertCopilotTargetIdentity(t, got, targetName, "")
	if len(got.spans) != 3 {
		t.Fatal("missing Copilot root, model, or tool span")
	}
	for _, span := range got.spans {
		if span.Name == "llm" {
			if input := attribute(span.Attributes, "gen_ai.usage.input_tokens").IntValue; input == nil || *input != 42 {
				t.Fatal("single-call input tokens changed")
			}
			if output := attribute(span.Attributes, "gen_ai.usage.output_tokens").IntValue; output == nil || *output != 17 {
				t.Fatal("single-call output tokens changed")
			}
		} else if span.Name != "invoke_agent" && span.Name != "tool:exec_command" {
			t.Fatalf("unexpected Copilot span %s", span.Name)
		}
	}
	for _, span := range got.spans {
		wantID, wantParent := "bbbbbbbbbbbbbbbb", ""
		switch span.Name {
		case "llm":
			wantID, wantParent = "cccccccccccccccc", "bbbbbbbbbbbbbbbb"
		case "tool:exec_command":
			wantID, wantParent = "dddddddddddddddd", "cccccccccccccccc"
		}
		if hex.EncodeToString(span.TraceID) != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || hex.EncodeToString(span.SpanID) != wantID || hex.EncodeToString(span.ParentSpanID) != wantParent {
			t.Fatal("native business ancestry was not preserved")
		}
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "connector.json" && entry.Name() != "gtrace.json" {
			t.Fatalf("embedded consumer created an unexpected state file: %s", entry.Name())
		}
	}
	return got
}

func copilotPrivacyRequest(t *testing.T) []byte {
	t.Helper()
	encoded := func(value any) string {
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	attr := func(key string, value any) map[string]any {
		kind := "stringValue"
		if _, ok := value.(int); ok {
			kind = "intValue"
		}
		return map[string]any{"key": key, "value": map[string]any{kind: value}}
	}
	messages := func(role, content string) string {
		return encoded([]any{map[string]any{"role": role, "parts": []any{map[string]any{"type": "text", "content": content}}}})
	}
	input, output := messages("user", "privacy-user-marker "+phone), messages("assistant", "privacy-assistant-marker")
	system := encoded([]any{map[string]any{"role": "system", "content": "privacy-system-marker"}, map[string]any{"role": "developer", "content": "privacy-developer-marker"}})
	arguments := encoded(map[string]any{"command": "echo privacy-command-marker", "marker": "privacy-arguments-marker", "items": []any{map[string]any{"token": credential}}})
	result := encoded(map[string]any{"content": []any{map[string]any{"type": "text", "text": "privacy-result-marker"}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "privacy-attachment-marker"}}}})
	span := func(id, parent, operation string, start, end int64, attributes ...map[string]any) map[string]any {
		attributes = append(attributes, attr("gen_ai.operation.name", operation))
		return map[string]any{"traceId": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "spanId": id, "parentSpanId": parent, "name": operation, "startTimeUnixNano": fmt.Sprint(int64(1791440460000000000) + start), "endTimeUnixNano": fmt.Sprint(int64(1791440460000000000) + end), "attributes": attributes}
	}
	spans := []any{
		span("bbbbbbbbbbbbbbbb", "", "invoke_agent", 0, 1000000000, attr("gen_ai.conversation.id", "privacy-fixture-session"), attr("github.copilot.turn_count", 1), attr("gen_ai.input.messages", input), attr("gen_ai.output.messages", output), attr("gen_ai.system_instructions", system)),
		span("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", 100000000, 500000000, attr("gen_ai.provider.name", "fixture-provider"), attr("gen_ai.request.model", "fixture-model"), attr("gen_ai.usage.input_tokens", 42), attr("gen_ai.usage.output_tokens", 17), attr("gen_ai.input.messages", input), attr("gen_ai.output.messages", output), attr("gen_ai.system_instructions", system), attr("gen_ai.tool.definitions", encoded([]any{map[string]any{"name": "exec_command", "description": "privacy-schema-marker"}}))),
		span("dddddddddddddddd", "cccccccccccccccc", "execute_tool", 600000000, 800000000, attr("gen_ai.tool.name", "exec_command"), attr("gen_ai.tool.call.id", "fixture-tool"), attr("gen_ai.tool.call.arguments", arguments), attr("gen_ai.tool.call.result", result)),
	}
	body, err := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "github.copilot", "version": "local-fixture"}, "spans": spans}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}
