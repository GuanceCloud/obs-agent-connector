package antigravity

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
)

func TestToolWireValueTypes(t *testing.T) {
	large, limit, zero := int64(9007199254740993), int64(10), int64(0)
	fraction, doubleZero := -1.25, 0.0
	flag, empty := false, ""
	// Use the same values in nested Hook arguments, a nested result and
	// individual results. Each explicit zero must retain its oneof tag.
	values := []any{json.Number("9007199254740993"), json.Number("10"), json.Number("0"),
		json.Number("-1.25"), json.Number("0.0"), false, ""}
	wantValues := []otlp.AnyValue{
		{IntValue: &large}, {IntValue: &limit}, {IntValue: &zero},
		{DoubleValue: &fraction}, {DoubleValue: &doubleZero}, {BoolValue: &flag}, {StringValue: &empty},
	}
	nested := map[string]any{"items": values}
	ids := []string{"large", "limit", "zero", "fraction", "double-zero", "flag", "empty", "nested", "missing", "null"}
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	var calls []toolSpec
	var steps []map[string]any
	var requests, results []any
	for i, id := range ids {
		step := i + 2
		call := toolSpec{ID: id, Name: "read_file", Args: map[string]any{"index": json.Number("10")}}
		calls = append(calls, call)
		requests = append(requests, map[string]any{"type": "tool_call", "id": id, "name": call.Name, "arguments": call.Args})
		if id == "nested" {
			// Only the journal contains these executed arguments. A planner
			// fallback would hide numeric type loss during journal replay.
			call.Args = nested
		}
		h.hook(t, path, preToolUse, step*100, map[string]any{"stepIdx": step, "toolCall": call})
		execution := map[string]any{"step_index": step, "type": "GENERIC", "status": "DONE"}
		switch id {
		case "missing":
		case "null":
			execution["content"] = nil
		case "nested":
			execution["content"] = nested
		default:
			execution["content"] = values[i]
		}
		steps = append(steps, execution)
		if response := execution["content"]; response != nil {
			part := map[string]any{"type": "tool_call_response", "id": id, "response": response}
			results = append(results, map[string]any{"role": "tool", "name": call.Name, "parts": []any{part}})
		}
	}
	steps = append([]map[string]any{baseUser("Check the fixtures."), basePlanner(1, "DONE", map[string]any{"tool_calls": calls})}, steps...)
	writeSteps(t, path, append(steps, basePlanner(len(steps), "DONE", map[string]any{"content": "Done."}))...)
	if err := processJob(h.store, h.config, h.stop(t, path, 2000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatal("expected both traces and metrics")
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 4+len(ids) || spans[1].Name != "llm" || spans[2].Name != "llm" {
		t.Fatal("expected two planners and all executions")
	}
	for i, id := range ids {
		attrs := spans[3+i].Attributes
		if stringAttr(attrs, "gen_ai.tool.call.id") != id {
			t.Fatalf("incorrect tool attribution at step %d", i+2)
		}
		args := attribute(attrs, "gen_ai.tool.call.arguments").KVListValue
		if args == nil {
			t.Fatalf("missing arguments for %s", id)
		}
		if id != "nested" && intAttr(args.Values, "index") != limit {
			t.Errorf("expected an integer argument for %s", id)
		}
		result := attribute(attrs, "gen_ai.tool.call.result")
		switch id {
		case "missing", "null", "empty":
			// The semantic builder omits blank top-level attributes. Only
			// the empty result must appear in the next model input below.
			for _, pair := range attrs {
				if pair.Key == "gen_ai.tool.call.result" {
					t.Errorf("unexpected result attribute for %s", id)
				}
			}
		case "nested":
			for name, object := range map[string]*otlp.KeyValueList{"arguments": args, "result": result.KVListValue} {
				if object == nil || !reflect.DeepEqual(attribute(object.Values, "items").ArrayValue, &otlp.ArrayValue{Values: wantValues}) {
					t.Errorf("nested %s lost a value, type or explicit oneof tag", name)
				}
			}
		default:
			if !reflect.DeepEqual(result, wantValues[i]) {
				t.Errorf("incorrect result type or precision for %s", id)
			}
		}
	}
	for i, side := range []string{"output", "input"} {
		want := results
		if side == "output" {
			want = []any{map[string]any{"role": "assistant", "parts": requests}}
		}
		for _, key := range []string{"gen_ai." + side + ".messages", side + "_preview", "gtrace.observation." + side} {
			decoder := json.NewDecoder(strings.NewReader(stringAttr(spans[1+i].Attributes, key)))
			decoder.UseNumber()
			var got []any
			if decoder.Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s lost JSON type, precision or content presence", key)
			}
		}
	}
}
