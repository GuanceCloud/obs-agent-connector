package antigravity

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
)

func TestLLMToolMessagesAcrossBatches(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeSteps(t, path, baseUser("Check both files."),
		basePlanner(1, "DONE", map[string]any{"tool_calls": []any{
			map[string]any{"name": "read_file", "args": map[string]any{"Path": "/a"}},
			map[string]any{"name": "read_file"},
		}}),
		map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": "First file"},
		map[string]any{"step_index": 3, "type": "GENERIC", "status": "DONE", "content": "Second file"},
		basePlanner(4, "DONE", map[string]any{"content": "Checking now.", "tool_calls": []any{
			map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "check"}},
		}}),
		map[string]any{"step_index": 5, "type": "GENERIC", "status": "DONE", "content": "Passed"},
		basePlanner(6, "DONE", map[string]any{"content": "All done."}),
	)
	h.hook(t, path, preToolUse, 300, map[string]any{"stepIdx": 3, "toolCall": map[string]any{
		"id": "native-b", "name": "read_file", "args": map[string]any{"Path": "/b"},
	}})
	if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected traces and metrics, got %d requests", len(wire))
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 8 || spans[1].Name != "llm" || spans[2].Name != "llm" || spans[3].Name != "llm" {
		t.Fatal("expected one LLM per planner and one tool per execution")
	}
	for _, check := range []struct {
		index          int
		side, messages string
	}{
		{1, "output", `[{"role":"assistant","parts":[
			{"type":"tool_call","id":"1:0","name":"read_file","arguments":{"Path":"/a"}},
			{"type":"tool_call","id":"native-b","name":"read_file","arguments":{"Path":"/b"}}]}]`},
		{2, "input", `[{"role":"tool","name":"read_file","parts":[{"type":"tool_call_response","id":"1:0","response":"First file"}]},
			{"role":"tool","name":"read_file","parts":[{"type":"tool_call_response","id":"native-b","response":"Second file"}]}]`},
		{2, "output", `[{"role":"assistant","parts":[{"type":"text","content":"Checking now."},
			{"type":"tool_call","id":"4:0","name":"run_command","arguments":{"CommandLine":"check"}}]}]`},
		{3, "input", `[{"role":"tool","name":"run_command","parts":[{"type":"tool_call_response","id":"4:0","response":"Passed"}]}]`},
	} {
		attrs := spans[check.index].Attributes
		messages := stringAttr(attrs, "gen_ai."+check.side+".messages")
		var got, want []any
		if json.Unmarshal([]byte(messages), &got) != nil || json.Unmarshal([]byte(check.messages), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("LLM %d %s messages = %s, want %s", check.index, check.side, messages, check.messages)
		}
		if preview := stringAttr(attrs, check.side+"_preview"); preview == "" || preview != messages ||
			stringAttr(attrs, "gtrace.observation."+check.side) != preview {
			t.Errorf("LLM %d %s preview does not match exported messages", check.index, check.side)
		}
	}
	if stringAttr(spans[1].Attributes, "output_kind") != "tool_call" || stringAttr(spans[2].Attributes, "output_kind") != "tool_call" ||
		stringAttr(spans[1].Attributes, "input_preview") != "Check both files." || stringAttr(spans[3].Attributes, "output_preview") != "All done." {
		t.Fatal("unexpected LLM output kind or plain text preview")
	}
}

func TestToolJournalCorrelationAndDeterministicFallback(t *testing.T) {
	for _, withJournal := range []bool{true, false} {
		t.Run(fmt.Sprintf("journal=%t", withJournal), func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, map[string]any{"captureContent": "full"})
			path := useFixture(t, "tool-turn", "antigravity-ide")
			if withJournal {
				h.hook(t, path, preInvocation, 100, map[string]any{"initialNumSteps": 2})
				for _, input := range []struct {
					step, start, end int
					id, name, err    string
					args             map[string]any
				}{
					{3, 600, 900, "native-read", "read_file", "", map[string]any{"Path": "/workspace/.agents/skills/demo-skill/SKILL.md"}},
					{4, 1000, 1400, "native-shell", "run_command", "exit status 1; X-Token: fixture-hook-error-secret", map[string]any{"CommandLine": "fixture-check --token=synthetic-command-value"}},
					{5, 1500, 1800, "native-child", "invoke_subagent", "", nil},
				} {
					tool := map[string]any{"id": input.id, "name": input.name, "args": input.args}
					h.hook(t, path, preToolUse, input.start, map[string]any{"toolCall": tool, "stepIdx": input.step})
					h.hook(t, path, postToolUse, input.end, map[string]any{"toolCall": tool, "stepIdx": input.step, "error": input.err})
				}
				h.hook(t, path, postInvocation, 1900, nil)
				h.hook(t, path, preInvocation, 2000, map[string]any{"initialNumSteps": 6, "invocationNum": 1})
				h.hook(t, path, postInvocation, 2400, map[string]any{"invocationNum": 1})
			}

			id := h.stop(t, path, 3000, "NO_TOOL_CALL")
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatalf("expected traces and metrics, got %d requests", len(wire))
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) != 8 {
				t.Fatalf("want root, two LLMs, three tools, one skill, and assistant, got %d", len(spans))
			}
			root := spanNamed(t, spans, "invoke_agent")
			if stringAttr(root.Attributes, "antigravity_surface") != "ide" || stringAttr(root.Attributes, "status") != "ok" {
				t.Fatal("a recovered tool failure changed the turn outcome or surface")
			}
			first, second := spans[1], spans[2]
			if first.Name != "llm" || second.Name != "llm" ||
				intAttr(first.Attributes, "gen_ai.usage.input_tokens") != 25 ||
				intAttr(second.Attributes, "gen_ai.usage.input_tokens") != 52 ||
				intAttr(first.Attributes, "gen_ai.usage.output_tokens") != 4 ||
				intAttr(second.Attributes, "gen_ai.usage.output_tokens") != 8 ||
				stringAttr(first.Attributes, "gen_ai.provider.name") != "anthropic" ||
				stringAttr(second.Attributes, "gen_ai.provider.name") != "openai" {
				t.Fatal("deduplication, provider or per-call usage is incorrect")
			}
			assertContained(t, first, root)
			assertContained(t, second, root)
			for index, name := range []string{"read_file", "run_command", "invoke_subagent"} {
				tool := spanNamed(t, spans, "tool:"+name)
				assertContained(t, tool, root)
				wantID := "2:" + fmt.Sprint(index)
				if withJournal {
					wantID = []string{"native-read", "native-shell", "native-child"}[index]
				}
				if stringAttr(tool.Attributes, "gen_ai.tool.call.id") != wantID ||
					stringAttr(tool.Attributes, "triggered_by.llm_span_id") != hex.EncodeToString(first.SpanID) ||
					tool.StartTimeUnixNano < first.EndTimeUnixNano {
					t.Fatalf("wrong tool correlation for %s", name)
				}
			}
			command := spanNamed(t, spans, "tool:run_command")
			if stringAttr(command.Attributes, "tool_command") != "fixture-check --token=[REDACTED]" ||
				stringAttr(command.Attributes, "tool_result_status") != "error" ||
				stringAttr(command.Attributes, "error.message") == "" || command.Status.Code != 2 {
				t.Fatal("command or its failure evidence is incorrect")
			}
			if withJournal {
				wantStart := uint64(fixtureTime.Add(time.Second).UnixNano())
				wantEnd := uint64(fixtureTime.Add(1400 * time.Millisecond).UnixNano())
				if command.StartTimeUnixNano != wantStart || command.EndTimeUnixNano != wantEnd ||
					first.EndTimeUnixNano != uint64(fixtureTime.Add(600*time.Millisecond).UnixNano()) ||
					second.StartTimeUnixNano != uint64(fixtureTime.Add(2*time.Second).UnixNano()) ||
					second.EndTimeUnixNano != uint64(fixtureTime.Add(2400*time.Millisecond).UnixNano()) {
					t.Fatal("journal windows were not applied")
				}
			}
			skill := spanNamed(t, spans, "skill:demo-skill")
			assertContained(t, skill, spanNamed(t, spans, "tool:read_file"))
			if stringAttr(skill.Attributes, "gen_ai.skill.path") != "/workspace/.agents/skills/demo-skill/SKILL.md" {
				t.Fatal("proof of the skill target was lost")
			}
			assertContained(t, spanNamed(t, spans, "assistant"), root)
			for _, body := range wire {
				if bytes.Contains(body.body, []byte("synthetic-command-value")) || bytes.Contains(body.body, []byte("fixture-hook-error-secret")) {
					t.Fatal("raw credentials reached OTLP")
				}
			}
		})
	}
}

func TestToolStepStatusAndPostInvocationWindows(t *testing.T) {
	for _, tc := range []struct {
		name, status, result, errorType string
		trailing                        bool
	}{
		{name: "backgrounded command", status: "RUNNING", result: "running"},
		{name: "unfinished trailing command", status: "RUNNING", trailing: true},
		{name: "invalid command", status: "INVALID", result: "error", errorType: "tool_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			steps := []map[string]any{
				baseUser("Run a synthetic command."),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": "run_command"}}}),
				{"step_index": 2, "type": "CHECKPOINT", "source": "SYSTEM", "status": "DONE", "created_at": "2026-01-01T12:00:00.2Z"},
				{"step_index": 3, "type": "SYSTEM_MESSAGE", "source": "SYSTEM_SDK", "status": "DONE"},
				{"step_index": 4, "type": "GENERIC", "status": tc.status, "created_at": "2026-01-01T12:00:00.45Z"},
			}
			if tc.errorType != "" {
				steps[4]["error"] = "Invalid command arguments"
			}
			if !tc.trailing {
				steps = append(steps, basePlanner(5, "DONE", map[string]any{"created_at": "2026-01-01T12:00:01.2Z", "content": "Command handed off."}))
			}
			writeSteps(t, path, steps...)

			h.hook(t, path, preInvocation, 50, map[string]any{"initialNumSteps": 1})
			tool := map[string]any{"id": "command-call", "name": "run_command"}
			h.hook(t, path, preToolUse, 400, map[string]any{"toolCall": tool, "stepIdx": 4})
			h.hook(t, path, postToolUse, 850, map[string]any{"toolCall": tool, "stepIdx": 4})
			h.hook(t, path, postInvocation, 950, nil)
			if !tc.trailing {
				h.hook(t, path, preInvocation, 1100, map[string]any{"initialNumSteps": 5, "invocationNum": 1})
				h.hook(t, path, postInvocation, 1550, map[string]any{"invocationNum": 1})
			}
			id := h.stop(t, path, 2000, "NO_TOOL_CALL")
			err := processJob(h.store, h.config, id, RunOptions{SkipWait: true})
			wire := r.snapshot()
			if tc.trailing {
				if !errors.Is(err, errPending) || len(wire) != 0 {
					t.Fatalf("trailing tool: error=%v, uploads=%d", err, len(wire))
				}
				return
			}
			if err != nil || len(wire) != 2 {
				t.Fatalf("terminal turn: error=%v, uploads=%d", err, len(wire))
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			root := spanNamed(t, spans, "invoke_agent")
			command := spanNamed(t, spans, "tool:run_command")
			assertContained(t, spans[1], root)
			assertContained(t, spans[2], root)
			assertContained(t, command, root)
			at := func(ms int) uint64 { return uint64(fixtureTime.Add(time.Duration(ms) * time.Millisecond).UnixNano()) }
			if spans[1].Name != "llm" || spans[2].Name != "llm" ||
				spans[1].StartTimeUnixNano != at(50) || spans[1].EndTimeUnixNano != at(400) ||
				command.StartTimeUnixNano != at(400) || command.EndTimeUnixNano != at(850) ||
				spans[2].StartTimeUnixNano != at(1100) || spans[2].EndTimeUnixNano != at(1550) {
				t.Fatal("tool execution time was attributed to the model invocation")
			}
			if stringAttr(command.Attributes, "tool_result_status") != tc.result ||
				stringAttr(command.Attributes, "error.type") != tc.errorType {
				t.Fatal("tool span did not reflect the result state")
			}
		})
	}
}

func TestSkillRequiresSingleNormalizedReadPath(t *testing.T) {
	for _, test := range []struct {
		name  string
		tool  string
		args  map[string]any
		skill string
	}{
		{"positive", "read_file", map[string]any{"Path": "/workspace/.agents/skills/demo-skill/SKILL.md"}, "skill:demo-skill"},
		{"lowercase path key", "read_file", map[string]any{"path": "/workspace/skills/demo/SKILL.md"}, "skill:demo"},
		{"windows path", "read_file", map[string]any{"path": `C:\workspace\skills\demo\SKILL.md`}, "skill:demo"},
		{"text mention", "read_file", map[string]any{"Query": "/workspace/skills/demo/SKILL.md"}, ""},
		{"parent traversal", "read_file", map[string]any{"Path": "../SKILL.md"}, ""},
		{"embedded traversal", "read_file", map[string]any{"Path": "/workspace/p/../demo/SKILL.md"}, ""},
		{"other file", "read_file", map[string]any{"Path": "/workspace/skills/demo/README.md"}, ""},
		{"wildcard", "read_file", map[string]any{"Path": "/workspace/skills/*/SKILL.md"}, ""},
		{"conflicting keys", "read_file", map[string]any{"Path": "/workspace/skills/a/SKILL.md", "path": "/workspace/skills/b/SKILL.md"}, ""},
		{"command mention", "run_command", map[string]any{"CommandLine": "echo /workspace/skills/demo/SKILL.md"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeSteps(t, path,
				baseUser("Read one file."),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": test.tool, "args": test.args}}}),
				map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": "A synthetic output mentioning SKILL.md."},
				basePlanner(3, "DONE", map[string]any{"content": "Read a file."}),
			)
			id := h.stop(t, path, 1000, "NO_TOOL_CALL")
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatalf("expected a trace and metrics; got %d requests", len(wire))
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			got := ""
			for _, span := range spans {
				if strings.HasPrefix(span.Name, "skill:") {
					got = span.Name
					assertContained(t, span, spanNamed(t, spans, "tool:read_file"))
				}
			}
			if got != test.skill {
				t.Fatalf("skill=%q, want %q", got, test.skill)
			}
		})
	}
}

func TestToolFallbackRequiresCleanCounts(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeSteps(t, path,
		baseUser("Check the project."),
		basePlanner(1, "DONE", map[string]any{"tool_calls": []any{
			map[string]any{"name": "read_file"}, map[string]any{"name": "run_command"},
		}}),
		map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": "Unmatched result"},
		basePlanner(3, "DONE", map[string]any{"content": "Finished."}),
	)
	id := h.stop(t, path, 1000, "NO_TOOL_CALL")
	if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected a trace and metrics; got %d requests", len(wire))
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	for _, span := range spans {
		if strings.HasPrefix(span.Name, "tool:") {
			t.Fatal("mismatched tool/result counts generated a fallback tool ID")
		}
	}
	output := stringAttr(spanNamed(t, spans, "llm").Attributes, "gen_ai.output.messages")
	if !strings.Contains(output, "read_file") || !strings.Contains(output, "run_command") ||
		strings.Contains(output, `"id"`) || bytes.Contains(wire[0].body, []byte("Unmatched result")) {
		t.Fatal("unmatched requests should retain only the observed planner data")
	}
}

func TestInternalIncompleteAndEmptyTurnsAreFiltered(t *testing.T) {
	for _, test := range []struct {
		name  string
		lines []map[string]any
	}{
		{"system only", []map[string]any{
			{"step_index": 0, "type": "CHECKPOINT", "source": "SYSTEM", "status": "DONE", "input_tokens": 7},
			{"step_index": 1, "type": "SYSTEM_MESSAGE", "source": "SYSTEM_SDK", "status": "DONE"},
			basePlanner(2, "DONE", nil),
		}},
		{"nonexplicit user", []map[string]any{
			{"step_index": 0, "type": "USER_INPUT", "source": "SYSTEM", "content": "Internal input"},
			basePlanner(1, "DONE", nil),
		}},
		{"running tail", []map[string]any{
			baseUser("A real request."), basePlanner(1, "DONE", nil),
			{"step_index": 2, "type": "GENERIC", "status": "RUNNING"},
		}},
		{"missing terminal state", []map[string]any{baseUser("A real request."), basePlanner(1, "", nil)}},
		{"whitespace", []map[string]any{baseUser("  \t ")}},
		{"slash command", []map[string]any{
			baseUser("/hooks"), {"step_index": 1, "type": "CHECKPOINT", "source": "SYSTEM", "status": "DONE"},
		}},
		{"latest snapshot wins", []map[string]any{
			baseUser("A real request."), basePlanner(1, "DONE", nil), basePlanner(1, "RUNNING", nil),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeSteps(t, path, test.lines...)
			id := h.stop(t, path, 1000, "NO_TOOL_CALL")
			err := processJob(h.store, h.config, id, RunOptions{SkipWait: true})
			if err != nil && !errors.Is(err, errPending) {
				t.Fatal(err)
			}
			if len(r.snapshot()) != 0 {
				t.Fatal("an internal, unfinished or empty turn reached the receiver")
			}
		})
	}
}

func TestTerminalStatuses(t *testing.T) {
	for _, test := range []struct {
		reason, planner, business, final, errorType string
	}{
		{"NO_TOOL_CALL", "DONE", "ok", "completed", ""},
		{"TERMINAL_STEP_TYPE", "DONE", "ok", "completed", ""},
		{"INJECTED_RESPONSE", "DONE", "ok", "completed", ""},
		{"ERROR", "DONE", "error", "completed", "ERROR"},
		{"MAX_INVOCATIONS", "DONE", "error", "completed", "MAX_INVOCATIONS"},
		{"MAX_FORCED_INVOCATIONS", "DONE", "error", "completed", "MAX_FORCED_INVOCATIONS"},
		{"MAX_TOKEN_BUDGET_EXCEEDED", "DONE", "error", "completed", "MAX_TOKEN_BUDGET_EXCEEDED"},
		{"TERMINAL_CUSTOM_HOOK", "DONE", "error", "completed", "TERMINAL_CUSTOM_HOOK"},
		{"USER_CANCELED", "DONE", "error", "cancelled", "cancelled"},
		{"NO_TOOL_CALL", "CANCELED", "error", "cancelled", "cancelled"},
		{"NO_TOOL_CALL", "ERROR", "error", "completed", "ERROR"},
	} {
		t.Run(test.reason+"/"+test.planner, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeSteps(t, path, baseUser("Run a fixture task."), basePlanner(1, test.planner, map[string]any{"content": "Final synthetic output."}))
			fields := map[string]any{
				"terminationReason": test.reason, "error": "failure X-Token: fixture-terminal-error-secret",
			}
			if test.errorType != "" {
				fields["fullyIdle"] = false
			}
			id := h.hook(t, path, stop, 1000, fields)
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatalf("expected a trace and metrics; got %d requests", len(wire))
			}
			root := spanNamed(t, traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
			if stringAttr(root.Attributes, "status") != test.business ||
				stringAttr(root.Attributes, "final_status") != test.final ||
				stringAttr(root.Attributes, "error.type") != test.errorType {
				t.Fatal("incorrect terminal status mapping")
			}
			if test.errorType != "" && (root.Status.Code != 2 ||
				!strings.Contains(stringAttr(root.Attributes, "error.message"), "[REDACTED]")) {
				t.Fatal("error did not preserve sanitized details")
			}
			if bytes.Contains(wire[0].body, []byte("fixture-terminal-error-secret")) {
				t.Fatal("raw error content was exported")
			}
		})
	}
}

func TestBoundedCancellationRecovery(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "cancel-recovery", "antigravity")
	fields := map[string]any{"initialNumSteps": 3, "lastUserInput": "Start a different task."}
	for _, ms := range []int{1100, 1150} {
		id := h.hook(t, path, preInvocation, ms, fields)
		if id == "" {
			t.Fatal("first invocation did not schedule the recovery check")
		}
		if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
			t.Fatal(err)
		}
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected exactly one cancelled turn, got %d requests", len(wire))
	}
	root := spanNamed(t, traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
	if stringAttr(root.Attributes, "final_status") != "cancelled" ||
		stringAttr(root.Attributes, "input_preview") != "Start a synthetic long-running task." {
		t.Fatal("recovery did not choose the immediately preceding cancelled turn")
	}
	manager := state.Manager{Root: filepath.Join(h.config.StateDir, "uploads")}
	if done, err := manager.Completed(fixtureSession, "turn:2"); err != nil || done {
		t.Fatalf("unfinished current turn completed: %v", err)
	}
	t.Run("disabled", func(t *testing.T) {
		disabled := newHarness(t, r.URL, map[string]any{"cancelRecovery": false})
		if id := disabled.hook(t, path, preInvocation, 1200, fields); id != "" {
			t.Fatal("disabled recovery spawned a worker")
		}
	})
}

func TestCancellationRecoveryWithTruncatedFollowUp(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeSteps(t, path,
		baseUser("Cancel this task."),
		basePlanner(1, "CANCELLED", nil),
		map[string]any{"step_index": 2, "type": "USER_INPUT", "source": "USER_EXPLICIT", "created_at": "2026-01-01T12:00:01Z",
			"content": "Start a new task", "truncated_fields": []string{"content"}},
		basePlanner(3, "RUNNING", map[string]any{"created_at": "2026-01-01T12:00:01.2Z"}),
	)
	id := h.hook(t, path, preInvocation, 1100, map[string]any{
		"initialNumSteps": 3, "lastUserInput": "Start a new task. " + strings.Repeat("More details. ", 1000),
	})
	if id == "" {
		t.Fatal("no recovery worker queued")
	}
	if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected one recovered turn, got %d uploads", len(wire))
	}
	root := spanNamed(t, traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
	if stringAttr(root.Attributes, "final_status") != "cancelled" ||
		stringAttr(root.Attributes, "input_preview") != "Cancel this task." {
		t.Fatal("the follow-up prompt displaced the preceding cancelled turn")
	}
}

func TestSurfaceUsesExactPathSegments(t *testing.T) {
	for _, test := range []struct{ path, surface string }{
		{"/fixture/antigravity-cli/brain/transcript.jsonl", "cli"},
		{"/fixture/antigravity-ide/brain/transcript.jsonl", "ide"},
		{"/fixture/antigravity/brain/transcript.jsonl", "desktop"},
		{"/fixture/not-antigravity-cli/brain/transcript.jsonl", ""},
		{`C:\fixture\antigravity-ide\brain\transcript.jsonl`, "ide"},
		{"/fixture/antigravity-old/brain/transcript.jsonl", ""},
	} {
		if got := surfaceFromPath(test.path); string(got) != test.surface {
			t.Errorf("surface for %q is %q, want %q", test.path, got, test.surface)
		}
	}
}

func TestStableTranscriptWaitAndContinuation(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	initial := basePlanner(1, "RUNNING", nil)
	writeSteps(t, path, baseUser("Complete the fixture."), initial)
	early := h.stop(t, path, 500, "NO_TOOL_CALL")

	// This continuation belongs to the same user turn. The first Stop cannot
	// complete the turn after the next invocation has started.
	h.hook(t, path, preInvocation, 600, map[string]any{"invocationNum": 1, "initialNumSteps": 2})
	if err := processJob(h.store, h.config, early, RunOptions{SkipWait: true}); !errors.Is(err, errPending) {
		t.Fatalf("premature Stop was not retained: %v", err)
	}

	id := h.hook(t, path, stop, 1000, map[string]any{
		"terminationReason": "NO_TOOL_CALL", "executionNum": 1, "continuationActive": true, "fullyIdle": true,
	})
	results := make(chan error, 1)
	go func() {
		results <- processJob(h.store, h.config, id, RunOptions{
			PollEvery: 5 * time.Millisecond, MaxWait: time.Second,
		})
	}()
	// The reader should keep polling an unchanged RUNNING tail until it is
	// replaced by terminal evidence.
	time.Sleep(30 * time.Millisecond)
	writeSteps(t, path, baseUser("Complete the fixture."), basePlanner(1, "DONE", nil),
		basePlanner(2, "DONE", map[string]any{"content": "Complete."}))
	if err := <-results; err != nil {
		t.Fatal(err)
	}
	if err := processJob(h.store, h.config, early, RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	if len(r.snapshot()) != 2 {
		t.Fatalf("continuation exported %d requests", len(r.snapshot()))
	}
}

func TestTranscriptBoundsAndPartialLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	line := []byte(`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","content":"Example"}` + "\n")
	writeFixture(t, path, append([]byte("malformed row\n"), line...))
	if steps, err := readTranscript(path); err != nil || len(steps) != 1 {
		t.Fatalf("a damaged middle line invalidated good rows: %v", err)
	}
	writeFixture(t, path, append(line, []byte(`{"step_index":1`)...))
	if _, err := readTranscript(path); !errors.Is(err, errPending) {
		t.Fatalf("partial tail was accepted: %v", err)
	}
	writeFixture(t, path, bytes.Repeat([]byte{'x'}, maxTranscriptLine+1))
	if _, err := readTranscript(path); err == nil {
		t.Fatal("oversized line was accepted")
	}
	if err := os.Truncate(path, maxTranscriptBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readTranscript(path); !errors.Is(err, errSize) {
		t.Fatalf("oversized file was accepted: %v", err)
	}
}

func TestDelayedStopDoesNotTagTheNextTurn(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeSteps(t, path, baseUser("First request."), basePlanner(1, "DONE", map[string]any{"content": "First answer."}))
	first := h.stop(t, path, 500, "ERROR")
	writeSteps(t, path,
		baseUser("First request."), basePlanner(1, "DONE", map[string]any{"content": "First answer."}),
		map[string]any{"step_index": 2, "type": "USER_INPUT", "source": "USER_EXPLICIT", "created_at": "2026-01-01T12:00:01Z", "content": "Second request."},
		basePlanner(3, "DONE", map[string]any{"created_at": "2026-01-01T12:00:01.2Z", "content": "Second answer."}),
	)
	id := h.stop(t, path, 1500, "NO_TOOL_CALL")
	for _, queued := range []string{first, id} {
		if err := processJob(h.store, h.config, queued, RunOptions{SkipWait: true}); err != nil {
			t.Fatal(err)
		}
	}
	wire := r.snapshot()
	if len(wire) != 4 {
		t.Fatalf("expected two independent turns; got %d requests", len(wire))
	}
	firstRoot := spanNamed(t, traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
	secondRoot := spanNamed(t, traceRequest(t, wire[2]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
	if stringAttr(firstRoot.Attributes, "status") != "error" || stringAttr(secondRoot.Attributes, "status") != "ok" ||
		stringAttr(secondRoot.Attributes, "output_preview") != "Second answer." || bytes.Equal(firstRoot.TraceID, secondRoot.TraceID) {
		t.Fatal("queued stop crossed a user turn boundary")
	}
}

func baseUser(prompt string) map[string]any {
	return map[string]any{"step_index": 0, "type": "USER_INPUT", "source": "USER_EXPLICIT", "created_at": fixtureTime.Format(time.RFC3339Nano), "content": prompt}
}

func basePlanner(index int, status string, fields map[string]any) map[string]any {
	step := map[string]any{"step_index": index, "type": "PLANNER_RESPONSE", "status": status,
		"model": "gemini-demo", "created_at": fixtureTime.Add(time.Duration(index) * 100 * time.Millisecond).Format(time.RFC3339Nano)}
	for key, value := range fields {
		step[key] = value
	}
	return step
}

func writeSteps(t *testing.T, path string, steps ...map[string]any) {
	t.Helper()
	var body bytes.Buffer
	for _, step := range steps {
		body.Write(marshalFixture(t, step))
		body.WriteByte('\n')
	}
	writeFixture(t, path, body.Bytes())
}

func TestNormalizedTurnUsesStepIdentity(t *testing.T) {
	h := newHarness(t, "", nil)
	path := useFixture(t, "single-turn", "antigravity")
	id := h.stop(t, path, 1000, "NO_TOOL_CALL")
	job, err := h.store.job(id)
	if err != nil {
		t.Fatal(err)
	}
	turn, ok, err := waitForTurn(h.store, job, h.config.collector(h.config.MaxChars), RunOptions{SkipWait: true})
	if err != nil || !ok || turn.TurnID != "turn:0" || turn.SessionID != fixtureSession ||
		turn.AgentRuntime != "antigravity" || turn.FinalStatus != model.FinalStatusCompleted || turn.Usage != (model.Usage{}) {
		t.Fatalf("incorrect normalized identity or usage: %v", err)
	}
}

func TestNoCrossTraceLinkForSubagentTool(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	parent := useFixture(t, "tool-turn", "antigravity")
	child := useFixture(t, "single-turn", "antigravity")
	parentID := h.stop(t, parent, 3000, "NO_TOOL_CALL")
	childID := h.hook(t, child, stop, 3001, map[string]any{
		"conversationId": "synthetic-child-conversation", "terminationReason": "NO_TOOL_CALL",
	})
	for _, id := range []string{parentID, childID} {
		if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
			t.Fatal(err)
		}
	}
	wire := r.snapshot()
	if len(wire) != 4 {
		t.Fatalf("got %d requests for two turns", len(wire))
	}
	parentSpans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	parentRoot := spanNamed(t, parentSpans, "invoke_agent")
	assertContained(t, spanNamed(t, parentSpans, "tool:invoke_subagent"), parentRoot)
	childRoot := spanNamed(t, traceRequest(t, wire[2]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
	if len(childRoot.ParentSpanID) != 0 || bytes.Equal(childRoot.TraceID, parentRoot.TraceID) {
		t.Fatal("adjacent sessions acquired a fabricated cross-trace relationship")
	}
}

func TestToolFailurePropagatesToObservedSkill(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeSteps(t, path,
		baseUser("Read an inaccessible skill."),
		basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{
			"name": "read_file", "args": map[string]any{"Path": "/workspace/demo/SKILL.md"},
		}}}),
		map[string]any{"step_index": 2, "type": "GENERIC", "status": "ERROR", "error": "The fictional file is unavailable."},
		basePlanner(3, "DONE", map[string]any{"content": "Could not read it."}),
	)
	id := h.stop(t, path, 1000, "NO_TOOL_CALL")
	if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected trace and metrics; got %d requests", len(wire))
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	skill := spanNamed(t, spans, "skill:demo")
	assertContained(t, skill, spanNamed(t, spans, "tool:read_file"))
	if skill.Status.Code != 2 || stringAttr(skill.Attributes, "gen_ai.skill.result.status") != "error" {
		t.Fatal("skill did not retain observed tool failure")
	}
}

func TestWrappedPromptCorrelationAndExport(t *testing.T) {
	const literalClosingTag = "Explain the literal tag </USER_REQUEST> in this prompt."
	for _, tc := range []struct {
		name, request, hookPrompt string
		ok                        bool
	}{
		{"matching", "Inspect the example.", "Inspect the example.", true},
		{"unrelated", "Inspect the example.", "Inspect another example.", false},
		{"literal closing tag", literalClosingTag, literalClosingTag, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
			wrapped := "<USER_REQUEST>\n" + tc.request + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nSynthetic host metadata\n</ADDITIONAL_METADATA>"
			writeSteps(t, path, baseUser(wrapped),
				basePlanner(1, "DONE", map[string]any{"content": "Inspection complete."}))
			h.hook(t, path, preInvocation, 50, map[string]any{"initialNumSteps": 1, "lastUserInput": tc.hookPrompt})
			id := h.hook(t, path, stop, 1000, map[string]any{"terminationReason": "NO_TOOL_CALL", "lastUserInput": tc.hookPrompt})
			err := processJob(h.store, h.config, id, RunOptions{SkipWait: true})
			wire := r.snapshot()
			if !tc.ok {
				if !errors.Is(err, errPending) || len(wire) != 0 {
					t.Fatalf("mismatched prompt: error=%v, uploads=%d", err, len(wire))
				}
				return
			}
			if err != nil || len(wire) != 2 {
				t.Fatalf("matching prompt: error=%v, uploads=%d", err, len(wire))
			}
			root := spanNamed(t, traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
			if stringAttr(root.Attributes, "input_preview") != tc.hookPrompt ||
				intAttr(root.Attributes, "input_length") != int64(len(tc.hookPrompt)) ||
				bytes.Contains(wire[0].body, []byte("ADDITIONAL_METADATA")) {
				t.Fatal("the trace did not preserve just the canonical user request")
			}
		})
	}
}

func TestRunCommandExitStatus(t *testing.T) {
	const timestamps = "Created At: 2026-01-15T12:00:00Z\nCompleted At: 2026-01-15T12:00:01Z\n"
	const truncation = "The tool's output was truncated due to being too long. The output limit was reached.\n\n" +
		"Here is a preview with the middle of the output truncated:\n"
	const success = "Command exited with code 0.\n\nCommand output:\n"
	const failure = "Command exited with code 1.\n\nCommand output:\nTest command failed."
	const spoofed = "Command exited with code 1."
	for _, tc := range []struct {
		name, tool, content, want string
		structured                any
	}{
		{"zero", "run_command", timestamps + success + "ok", "success", nil},
		{"nonzero", "run_command", timestamps + failure, "error", nil},
		{"spoofed stdout", "run_command", timestamps + success + spoofed, "success", nil},
		{"stdout only", "run_command", "Command output:\n" + timestamps + failure, "success", nil},
		{"repeated timestamps with nonzero exit", "run_command", timestamps + timestamps + failure, "error", nil},
		{"repeated timestamps with spoofed stdout", "run_command", timestamps + timestamps + success + spoofed, "success", nil},
		{"truncated output with nonzero exit", "run_command", timestamps + truncation + failure, "error", nil},
		{"truncated output with timestamps and nonzero exit", "run_command", timestamps + truncation + timestamps + failure, "error", nil},
		{"truncated output with spoofed stdout", "run_command", timestamps + truncation + success + spoofed, "success", nil},
		{"unrelated tool", "read_file", timestamps + failure, "success", nil},
		{"structured zero takes precedence", "run_command", timestamps + failure, "success", 0},
		{"structured failure", "run_command", "Command output:\n", "error", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
			result := map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": tc.content}
			if tc.structured != nil {
				result["exit_code"] = tc.structured
			}
			writeSteps(t, path, baseUser("Run the test tool."),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": tc.tool}}}),
				result, basePlanner(3, "DONE", map[string]any{"content": "Finished."}))
			if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			w := r.snapshot()
			if len(w) != 2 {
				t.Fatalf("got %d uploads, want 2", len(w))
			}
			spans := traceRequest(t, w[0]).ResourceSpans[0].ScopeSpans[0].Spans
			tool := spanNamed(t, spans, "tool:"+tc.tool)
			wantError := ""
			if tc.want == "error" {
				wantError = "tool_error"
			}
			resultStatus := stringAttr(tool.Attributes, "tool_result_status")
			errorType := stringAttr(tool.Attributes, "error.type")
			if resultStatus != tc.want || errorType != wantError {
				t.Fatalf("got tool result status %q and error type %q, want %q and %q", resultStatus, errorType, tc.want, wantError)
			}
		})
	}
}

func TestToolOnlyCancellationResolution(t *testing.T) {
	for _, tc := range []struct {
		name, event, reason, final string
		laterPlanner               bool
	}{
		{"recovery", preInvocation, "", "cancelled", false},
		{"cancel stop", stop, "USER_CANCELED", "cancelled", false},
		{"completed after tool cancel", stop, "NO_TOOL_CALL", "completed", true},
		{"recovery leaves completed turn alone", preInvocation, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
			steps := []map[string]any{
				baseUser("<USER_REQUEST>\nRun a long command.\n</USER_REQUEST>"),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": "run_command"}}}),
				{"step_index": 2, "type": "GENERIC", "status": "CANCELED", "created_at": fixtureTime.Add(350 * time.Millisecond).Format(time.RFC3339Nano)},
			}
			if tc.laterPlanner {
				steps = append(steps, basePlanner(3, "DONE", map[string]any{"content": "The canceled tool was handled."}))
			}
			eventFields := map[string]any{"terminationReason": tc.reason, "lastUserInput": "Run a long command."}
			if tc.event == preInvocation {
				index := len(steps)
				steps = append(steps, map[string]any{"step_index": index, "type": "USER_INPUT", "source": "USER_EXPLICIT",
					"created_at": fixtureTime.Add(500 * time.Millisecond).Format(time.RFC3339Nano), "content": "<USER_REQUEST>\nFollow up.\n</USER_REQUEST>"})
				eventFields = map[string]any{"initialNumSteps": index + 1, "lastUserInput": "Follow up."}
			}
			writeSteps(t, path, steps...)
			id := h.hook(t, path, tc.event, 1000, eventFields)
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			w := r.snapshot()
			if tc.final == "" {
				if len(w) != 0 {
					t.Fatal("recovery synthesized cancellation for a completed turn")
				}
				return
			}
			if len(w) != 2 {
				t.Fatalf("got %d uploads, want 2", len(w))
			}
			spans := traceRequest(t, w[0]).ResourceSpans[0].ScopeSpans[0].Spans
			root, tool := spanNamed(t, spans, "invoke_agent"), spanNamed(t, spans, "tool:run_command")
			if stringAttr(root.Attributes, "final_status") != tc.final ||
				stringAttr(tool.Attributes, "error.type") != "cancelled" {
				t.Fatal("tool cancellation did not preserve the correct turn outcome")
			}
		})
	}
}
