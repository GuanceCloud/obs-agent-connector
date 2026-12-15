package antigravity

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestToolResponseContentPresence(t *testing.T) {
	const (
		reason = "fixture-failure-reason"
		stderr = "fixture-command-stderr"
	)
	for _, tc := range []struct {
		name, mode string
		results    bool
	}{
		{"preview", "preview", true},
		{"full", "full", true},
		{"results disabled", "preview", false},
		{"none", "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, map[string]any{"captureContent": tc.mode})
			if !tc.results && tc.mode != "none" {
				writeJSONFixture(t, filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json"),
					map[string]any{"privacy": map[string]any{"defaults": map[string]any{
						"categories": map[string]bool{"toolResults": false},
					}}})
			}
			planner := func(step int, ids ...string) map[string]any {
				var calls []toolSpec
				for _, id := range ids {
					calls = append(calls, toolSpec{ID: id, Name: "read_file", Args: map[string]any{"Path": "/" + id}})
				}
				return basePlanner(step, "DONE", map[string]any{"tool_calls": calls})
			}
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeSteps(t, path, baseUser("Read the fixtures."),
				planner(1, "solo"),
				map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": ""},
				planner(3, "missing", "null", "error-only"),
				map[string]any{"step_index": 4, "type": "GENERIC", "status": "DONE"},
				map[string]any{"step_index": 5, "type": "GENERIC", "status": "DONE", "content": nil},
				map[string]any{"step_index": 6, "type": "GENERIC", "status": "ERROR", "error": reason},
				planner(7, "empty", "flag", "zero", "failed"),
				map[string]any{"step_index": 8, "type": "GENERIC", "status": "DONE", "content": ""},
				map[string]any{"step_index": 9, "type": "GENERIC", "status": "DONE", "content": false},
				map[string]any{"step_index": 10, "type": "GENERIC", "status": "DONE", "content": 0},
				map[string]any{"step_index": 11, "type": "GENERIC", "status": "ERROR", "error": reason, "content": stderr},
				basePlanner(12, "DONE", map[string]any{"content": "Finished."}),
			)
			if err := processJob(h.store, h.config, h.stop(t, path, 1500, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatal("expected both traces and metrics")
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) != 14 {
				t.Fatalf("expected four planners and eight tools, got %d spans", len(spans))
			}
			for i, id := range []string{"solo", "missing", "null", "error-only", "empty", "flag", "zero", "failed"} {
				tool := spans[5+i]
				failed := id == "error-only" || id == "failed"
				if tool.Name != "tool:read_file" || stringAttr(tool.Attributes, "gen_ai.tool.call.id") != id ||
					(tool.Status.Code == 2) != failed {
					t.Errorf("unexpected tool identity or status for %s", id)
				}
			}
			for _, marker := range []string{reason, stderr} {
				if bytes.Contains(wire[0].body, []byte(marker)) != tc.results || bytes.Contains(wire[1].body, []byte(marker)) {
					t.Error("incorrect visibility of tool details")
				}
			}
			response := func(id string, content any) any {
				part := map[string]any{"type": "tool_call_response", "id": id, "response": content}
				return map[string]any{"role": "tool", "name": "read_file", "parts": []any{part}}
			}
			// Decode JSON to distinguish an empty string from a missing key, null, false and zero.
			for i, want := range [][]any{
				{response("solo", "")},
				nil,
				{response("empty", ""), response("flag", false), response("zero", float64(0)), response("failed", stderr)},
			} {
				llm := spans[2+i]
				if llm.Name != "llm" {
					t.Fatalf("expected planner %d", i+2)
				}
				for _, key := range []string{"gen_ai.input.messages", "input_preview", "gtrace.observation.input"} {
					raw := attribute(llm.Attributes, key).StringValue
					if want == nil || !tc.results {
						if raw != nil {
							t.Errorf("planner %d unexpectedly exported %s", i+2, key)
						}
						continue
					}
					var got []any
					if raw == nil || json.Unmarshal([]byte(*raw), &got) != nil || !reflect.DeepEqual(got, want) {
						t.Errorf("planner %d %s lost or changed a response (got %d messages, want %d)", i+2, key, len(got), len(want))
					}
				}
			}
		})
	}
}
