package native

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

const (
	traceID  = "11111111111111111111111111111111"
	anchorID = "aaaaaaaaaaaaaaaa"
	rootID   = "bbbbbbbbbbbbbbbb"
	chatID   = "cccccccccccccccc"
	toolID   = "dddddddddddddddd"
)

func TestNativeRecordsNormalizeSeparateInvocations(t *testing.T) {
	body, err := os.ReadFile("testdata/two-invocations.json")
	if err != nil {
		t.Fatal(err)
	}
	var records []Record
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(&records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 7 {
		t.Fatalf("got %d relevant spans; expected 7", len(records))
	}
	if records[0].Name != "vscode.agent_host.session" || records[0].StartUnixNano != 1_700_000_000_000_000_000 {
		t.Fatalf("host anchor timestamp changed: %#v", records[0])
	}
	if records[1].StartUnixNano != 1_700_000_000_200_000_000 || records[1].Status.Code != "STATUS_CODE_UNSET" {
		t.Fatalf("native timestamp/status mismatch: %#v", records[1])
	}
	turns, err := BuildTurns(append(records, records...), Options{Target: target.VSCode, CaptureContent: "preview", MaxChars: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].RootSpanID != rootID || turns[1].RootSpanID != "eeeeeeeeeeeeeeee" {
		t.Fatalf("same trace must contain two ordered invocation turns: %#v", turns)
	}
	first := turns[0]
	if first.TraceID != traceID || first.TurnID != rootID || first.ParentSpanID != anchorID || first.ExtraAttributes["copilot.native.parent_span_id"] != anchorID {
		t.Fatalf("invocation identity or host anchor handling mismatch: %#v", first)
	}
	if len(first.LLMCalls) != 2 || len(first.ToolCalls) != 1 || first.Usage.InputTokens != 24 || first.Usage.OutputTokens != 12 {
		t.Fatalf("duplicate replay or aggregate double-count: %#v", first)
	}
	if first.LLMCalls[0].Usage.InputTokens != 11 || first.LLMCalls[1].Usage.InputTokens != 13 || first.LLMCalls[1].Usage.CacheReadTokens != 5 {
		t.Fatalf("single-call usage was not retained: %#v", first.LLMCalls)
	}
	if first.LLMCalls[0].TTFTMs != 125 || first.ExtraAttributes["copilot.entrypoint"] != "vscode" {
		t.Fatalf("TTFT units or entrypoint mismatch: %#v", first)
	}
	if first.OutputPreview != "First answer" || turns[1].OutputPreview != "Second answer" {
		t.Fatalf("serialized messages were not decoded: %#v", turns)
	}
	tool := first.ToolCalls[0]
	if tool.SpanID != toolID || tool.TriggeringLLMCall != chatID || tool.Skill != nil {
		t.Fatalf("tool call link or context skill interpretation mismatch: %#v", tool)
	}
	if args, ok := tool.Arguments.(map[string]any); !ok || args["password"] != "[REDACTED]" {
		t.Fatalf("tool arguments were not recursively sanitized: %#v", tool.Arguments)
	}
	if len(turns[1].LLMCalls) != 1 || turns[1].Usage.InputTokens != 0 || turns[1].Usage.OutputTokens != 0 {
		t.Fatalf("missing native usage must remain unknown, not inherited: %#v", turns[1])
	}
	spans := (semantic.Builder{ScopeName: "copilot-test"}).Build(turns[1])
	for _, point := range metrics.Build(spans) {
		if point.Name == "gen_ai.client.token.usage" {
			t.Fatal("missing native usage created a token metric")
		}
	}
}

func TestBuildTurnsRejectsMalformedNativeRecords(t *testing.T) {
	for _, mutate := range []func(*Record){
		func(r *Record) { r.SpanID = "0000000000000000" },
		func(r *Record) { r.TraceID = "not-an-id" },
		func(r *Record) { r.StartUnixNano = 0 },
		func(r *Record) { r.EndUnixNano = r.StartUnixNano - 1 },
	} {
		root := record(rootID, "", "invoke_agent", 100, 500)
		mutate(&root)
		if _, err := BuildTurns([]Record{root}, Options{Target: target.CLI}); err == nil {
			t.Fatal("malformed normalized identity or timestamp was accepted")
		}
	}
}

func TestPendingCallsDoNotSynthesizeAnInvocation(t *testing.T) {
	call := record(chatID, rootID, "chat", 200, 300)
	turns, err := BuildTurns([]Record{call}, Options{Target: target.CLI})
	if err != nil || len(turns) != 0 {
		t.Fatalf("orphan LLM must stay pending: %#v %v", turns, err)
	}
	root := record(rootID, anchorID, "invoke_agent", 100, 500)
	root.Attributes["gen_ai.conversation.id"] = "synthetic-session"
	turns, err = BuildTurns([]Record{call, root}, Options{Target: target.CLI})
	if err != nil || len(turns) != 1 || len(turns[0].LLMCalls) != 1 {
		t.Fatalf("late real invocation should complete pending calls: %#v %v", turns, err)
	}
	// A whole trace is not sufficient association; there must be a causal chain.
	call.ParentSpanID = "ffffffffffffffff"
	root.Attributes["gen_ai.input.messages"] = nil
	turns, err = BuildTurns([]Record{call, root}, Options{Target: target.CLI})
	if err != nil || len(turns) != 0 {
		t.Fatalf("unrelated same-trace call was assigned: %#v %v", turns, err)
	}
}

func TestNestedInvocationOwnsItsCalls(t *testing.T) {
	outer := record(rootID, "", "invoke_agent", 100, 1000)
	tool := record(toolID, rootID, "execute_tool", 200, 900)
	tool.Attributes["gen_ai.tool.name"], tool.Attributes["gen_ai.tool.call.id"] = "delegate", "delegation-1"
	inner := record("eeeeeeeeeeeeeeee", toolID, "invoke_agent", 300, 800)
	call := record(chatID, inner.SpanID, "chat", 400, 700)
	turns, err := BuildTurns([]Record{call, inner, tool, outer}, Options{Target: target.CLI})
	if err != nil || len(turns) != 2 {
		t.Fatalf("nested invocation normalization failed: %#v %v", turns, err)
	}
	if len(turns[0].LLMCalls) != 0 || len(turns[0].ToolCalls) != 1 || len(turns[1].LLMCalls) != 1 || turns[1].ParentSpanID != toolID || turns[1].ParentToolCallID != "delegation-1" {
		t.Fatalf("nested calls leaked into parent invocation: %#v", turns)
	}
}

func TestErrorsAndNativeCancellationEvents(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	call := record(chatID, rootID, "chat", 200, 400)
	root.Status = model.SpanStatus{Code: "STATUS_CODE_ERROR", Message: "Authorization: Bearer secret-value"}
	root.Attributes["error.type"] = "query"
	call.Status = model.SpanStatus{Code: "STATUS_CODE_ERROR", Message: "Model call failed"}
	call.Attributes["error.type"] = "ModelCallError"
	turns, err := BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "preview"})
	if err != nil || len(turns) != 1 || turns[0].ErrorType != "query" || turns[0].LLMCalls[0].ErrorType != "ModelCallError" || strings.Contains(turns[0].Reason, "secret-value") {
		t.Fatalf("explicit failure normalization mismatch: %#v %v", turns, err)
	}
	// This is the observed native cancellation shape. It is ambiguous without
	// a native abort event, so do not guess cancellation from [error].
	root.Status, call.Status = model.SpanStatus{}, model.SpanStatus{}
	delete(root.Attributes, "error.type")
	delete(call.Attributes, "error.type")
	root.Attributes["gen_ai.response.finish_reasons"] = []string{"error"}
	turns, _ = BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "none"})
	if turns[0].FinalStatus == model.FinalStatusCancelled || turns[0].ErrorType != "CopilotError" {
		t.Fatalf("ambiguous native terminal incorrectly inferred cancellation: %#v", turns[0])
	}
	root.Events = []Event{{Name: "github.copilot.session.abort"}}
	turns, _ = BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "none"})
	if turns[0].FinalStatus != model.FinalStatusCancelled || turns[0].ErrorType != "" {
		t.Fatalf("explicit native abort event was not applied: %#v", turns[0])
	}
}

func TestCaptureNoneDoesNotRetainContentOrDynamicResources(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	call := record(chatID, rootID, "chat", 200, 400)
	root.Attributes["gen_ai.input.messages"] = `[{"role":"user","parts":[{"type":"text","content":"private input"}]}]`
	call.Attributes["gen_ai.output.messages"] = `[{"role":"assistant","parts":[{"type":"text","content":"private output"}]}]`
	root.Resource = map[string]any{"service.name": "github-copilot", "service.instance.id": "dynamic-pid", "session_id": "private-session", "service.version": "1.0.117"}
	turns, err := BuildTurns([]Record{call, root}, Options{Target: target.CLI, CaptureContent: "none", ResourceAttributes: map[string]any{"agent_name": "Synthetic Agent"}})
	if err != nil || len(turns) != 1 {
		t.Fatal(err)
	}
	turn := turns[0]
	if turn.InputMessages != nil || turn.OutputMessages != nil || turn.InputPreview != "" || turn.OutputPreview != "" || turn.LLMCalls[0].OutputMessages != nil || turn.AgentName != "Synthetic Agent" {
		t.Fatalf("content capture was not disabled: %#v", turn)
	}
	if turn.InputLength != 13 || turn.OutputLength != 14 || turn.Resource["service.instance.id"] != nil || turn.Resource["session_id"] != nil {
		t.Fatalf("content lengths or stable resource boundary mismatch: %#v", turn)
	}
	serialized, _ := json.Marshal(turn)
	if strings.Contains(string(serialized), "private input") || strings.Contains(string(serialized), "private output") {
		t.Fatal("private content leaked into disabled capture result")
	}
}

func TestNormalizationIsDeterministicAndDoesNotMutateRecords(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	call := record(chatID, rootID, "chat", 200, 400)
	call.Attributes["gen_ai.output.messages"] = `[{"role":"assistant","parts":[{"type":"text","content":"Bearer abcdef1234567890"}]}]`
	before, _ := json.Marshal([]Record{root, call})
	first, _ := BuildTurns([]Record{call, root}, Options{Target: target.CLI, CaptureContent: "preview", MaxChars: 100})
	second, _ := BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "preview", MaxChars: 100})
	if !reflect.DeepEqual(first, second) {
		t.Fatal("different source order changed normalized invocation")
	}
	after, _ := json.Marshal([]Record{root, call})
	if string(before) != string(after) || strings.Contains(first[0].OutputPreview, "abcdef") {
		t.Fatal("normalizer mutated raw records or failed to redact content")
	}
}

func TestPlanAncestryAndNativeAbortEvent(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	plan := record("eeeeeeeeeeeeeeee", rootID, "plan", 150, 450)
	call := record(chatID, plan.SpanID, "chat", 200, 400)
	call.Attributes["gen_ai.response.finish_reasons"] = []any{"error"}
	call.Events = []Event{{Name: "github.copilot.session.abort", Attributes: map[string]any{"github.copilot.abort_reason": "user_initiated"}}}
	turns, err := BuildTurns([]Record{root, plan, call}, Options{Target: target.CLI})
	if err != nil || len(turns) != 1 || len(turns[0].LLMCalls) != 1 || turns[0].FinalStatus != model.FinalStatusCancelled || turns[0].LLMCalls[0].Status != "cancelled" {
		t.Fatalf("plan ancestor or native abort handling failed: %#v %v", turns, err)
	}
	if turns[0].LLMCalls[0].ErrorType != "" || turns[0].ErrorType != "" {
		t.Fatal("native user cancellation was incorrectly labeled as an error")
	}
	call.Events = []Event{{Name: "gen_ai.client.operation.exception", Attributes: map[string]any{"exception.type": "ModelCallError", "exception.message": "Bearer synthetic-secret"}}}
	call.Attributes["github.copilot.request.type"] = "agent"
	turns, _ = BuildTurns([]Record{root, plan, call}, Options{Target: target.CLI, CaptureContent: "preview"})
	if turns[0].LLMCalls[0].ErrorType != "ModelCallError" || turns[0].LLMCalls[0].ExtraAttributes["github.copilot.request.type"] != "agent" || strings.Contains(turns[0].LLMCalls[0].Reason, "synthetic-secret") {
		t.Fatalf("native exception or business request classification lost: %#v", turns[0])
	}
}

func TestNativeSkillEvidenceDoesNotInventToolParents(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	call := record(chatID, rootID, "chat", 200, 400)
	call.Events = []Event{{Name: "github.copilot.skill.invoked", Attributes: map[string]any{"github.copilot.skill.name": "probe-skill", "github.copilot.skill.path": "/synthetic/skills/probe-skill/SKILL.md"}}}
	turns, _ := BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "none"})
	if !reflect.DeepEqual(turns[0].ExtraAttributes["copilot.skill.invoked"], []string{"probe-skill"}) || len(turns[0].ToolCalls) != 0 {
		t.Fatalf("skill event lost or tool parent invented: %#v", turns[0])
	}
	tool := record(toolID, rootID, "execute_tool", 250, 300)
	tool.Attributes["gen_ai.tool.name"] = "readFile"
	tool.Events, call.Events = call.Events, nil
	turns, _ = BuildTurns([]Record{root, call, tool}, Options{Target: target.CLI, CaptureContent: "none"})
	if turns[0].ToolCalls[0].Skill == nil || turns[0].ToolCalls[0].Skill.Name != "probe-skill" || turns[0].ToolCalls[0].Skill.Path != "" {
		t.Fatalf("explicit tool-owned skill event was not retained safely: %#v", turns[0].ToolCalls[0])
	}
}

func TestDeclaredMissingModelCallsAreMarkedWithoutInventingCalls(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	root.Attributes["github.copilot.turn_count"] = json.Number("2")
	root.Attributes["gen_ai.output.messages"] = "The invocation finished."
	first := record(chatID, rootID, "chat", 200, 300)
	turns, err := BuildTurns([]Record{root, first}, Options{Target: target.CLI})
	if err != nil || len(turns) != 1 || len(turns[0].LLMCalls) != 1 || turns[0].ExtraAttributes["copilot.native.model_calls.state"] != "incomplete" {
		t.Fatalf("completed root must retain actual calls and mark the native counter gap: %#v %v", turns, err)
	}
	if turns[0].ExtraAttributes["github.copilot.turn_count"] != int64(2) || turns[0].ExtraAttributes["copilot.native.received_model_calls"] != int64(1) {
		t.Fatalf("native and received call counts were not preserved: %v", turns[0].ExtraAttributes)
	}
	late := record("eeeeeeeeeeeeeeee", rootID, "chat", 350, 400)
	turns, err = BuildTurns([]Record{root, first, late}, Options{Target: target.CLI})
	if err != nil || len(turns) != 1 || len(turns[0].LLMCalls) != 2 || turns[0].ExtraAttributes["copilot.native.model_calls.state"] != "matched" {
		t.Fatalf("native counter reconciliation lost the actual late model call: %#v %v", turns, err)
	}
}

func TestTargetIdentityOverridesNativeEntrypointHints(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			root := record(rootID, anchorID, "invoke_agent", 100, 500)
			root.Attributes["copilot.entrypoint"] = "untrusted-native-hint"
			root.Resource = map[string]any{"service.namespace": "vscode.agent-host", "agent_runtime": "wrong-runtime"}
			call := record(chatID, rootID, "chat", 200, 400)
			turns, err := BuildTurns([]Record{root, call}, Options{Target: name, ResourceAttributes: map[string]any{"agent_runtime": "override", "copilot.entrypoint": "override"}})
			if err != nil || len(turns) != 1 {
				t.Fatalf("failed to normalize an explicitly routed invocation: %v", err)
			}
			turn := turns[0]
			if turn.AgentRuntime != name || turn.ExtraAttributes["copilot.entrypoint"] != target.Entrypoint(name) || turn.Resource["agent_runtime"] != name || turn.Resource["copilot.entrypoint"] != target.Entrypoint(name) {
				t.Fatal("native or configured metadata changed the authoritative target identity")
			}
			for _, span := range (semantic.Builder{}).Build(turn) {
				if span.Resource["agent_runtime"] != name || span.Resource["copilot.entrypoint"] != target.Entrypoint(name) {
					t.Fatal("a child span lost target identity")
				}
			}
		})
	}
	for _, name := range []string{"", "copilot", "unknown"} {
		if _, err := BuildTurns([]Record{record(rootID, "", "invoke_agent", 100, 500)}, Options{Target: name}); err == nil {
			t.Fatal("missing or unknown target silently became CLI")
		}
	}
}

func record(id, parentID, operation string, start, end int64) Record {
	return Record{
		TraceID: traceID, SpanID: id, ParentSpanID: parentID, Name: operation,
		StartUnixNano: 1_700_000_000_000_000_000 + start*1_000_000,
		EndUnixNano:   1_700_000_000_000_000_000 + end*1_000_000,
		Attributes:    map[string]any{"gen_ai.operation.name": operation, "gen_ai.conversation.id": "synthetic-session"},
	}
}

func TestNativeModernFieldsAndRawPolicyBoundary(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 800)
	root.Resource = map[string]any{"host.name": "source-host", "host.id": "source-id", "os.type": "linux", "deployment.environment": "test"}
	long := strings.Repeat("a", 21000) + " password=synthetic-secret"
	root.Attributes["gen_ai.input.messages"] = []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": long}}}}
	root.Attributes["gen_ai.system_instructions"] = `[{"type":"text","content":"system secret=synthetic-system"}]`
	root.Attributes["gen_ai.tool.definitions"] = `[{"name":"shell","parameters":{"type":"object"}}]`
	call := record(chatID, rootID, "chat", 200, 400)
	call.Attributes["gen_ai.system_instructions"] = root.Attributes["gen_ai.system_instructions"]
	call.Attributes["gen_ai.tool.definitions"] = root.Attributes["gen_ai.tool.definitions"]
	call.Attributes["gen_ai.output.messages"] = `[{"role":"assistant","parts":[{"type":"tool_call","id":"call-1","name":"skill"}]}]`
	call.Attributes["gen_ai.response.finish_reasons"] = []any{"tool_calls"}
	call.Attributes["gen_ai.usage.input_tokens"] = json.Number("9007199254740993")
	tool := record(toolID, rootID, "execute_tool", 450, 700)
	tool.Attributes["gen_ai.tool.name"] = "skill"
	tool.Attributes["gen_ai.tool.call.id"] = "call-1"
	tool.Attributes["gen_ai.tool.call.arguments"] = `{"cmd":"echo password=synthetic-command","password":"synthetic-password"}`
	tool.Attributes["gen_ai.tool.call.result"] = `{"result":"ok","token":"synthetic-token"}`
	tool.Attributes["gen_ai.skill.name"] = "observed-skill"
	tool.Attributes["gen_ai.skill.description"] = "observed description"
	tool.Attributes["gen_ai.skill.source.uri"] = "/skills/observed/SKILL.md"
	tool.Attributes["github.copilot.skill.source"] = "directory"
	tool.Attributes["github.copilot.skill.content"] = "observed skill text"
	tool.Attributes["github.copilot.skill.plugin_version"] = "plugin-9"
	turns, err := BuildTurns([]Record{root, call, tool}, Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
	if err != nil || len(turns) != 1 {
		t.Fatalf("raw normalization: %v", err)
	}
	turn := turns[0]
	if turn.Resource["host.name"] != "source-host" || turn.Resource["host.id"] != "source-id" {
		t.Fatal("producer identity lost")
	}
	if turn.InputLength != len(long) || !strings.Contains(turn.InputPreview, "synthetic-secret") {
		t.Fatal("raw input was truncated or redacted before category policy")
	}
	if _, ok := turn.ExtraAttributes["gen_ai.system_instructions"].([]any); !ok {
		t.Fatal("root system instructions not decoded")
	}
	if _, ok := turn.LLMCalls[0].ExtraAttributes["gen_ai.tool.definitions"].([]any); !ok {
		t.Fatal("tool definitions not retained on LLM")
	}
	if turn.LLMCalls[0].Usage.InputTokens != 9007199254740993 || turn.LLMCalls[0].OutputKind != "tool_call" {
		t.Fatal("model token precision or structured output kind lost")
	}
	if !reflect.DeepEqual(turn.ExtraAttributes["gen_ai.response.finish_reasons"], []string{"tool_calls"}) {
		t.Fatal("root did not use observed final LLM reason")
	}
	observed := turn.ToolCalls[0]
	if observed.TriggeringLLMCall != chatID || !strings.Contains(observed.Command, "synthetic-command") {
		t.Fatal("exact tool-call link or cmd alias lost")
	}
	if observed.Skill == nil || observed.Skill.Name != "observed-skill" || observed.Skill.Path != "/skills/observed/SKILL.md" || observed.Skill.SourceType != "directory" || observed.Skill.Description != "observed description" || observed.Skill.Status != "ok" || observed.Skill.Version != "" {
		t.Fatalf("modern skill fields lost or plugin version invented: %#v", observed.Skill)
	}
	policy := privacy.Collector{Mode: "full", MaxChars: 30000}
	policy.FilterTurn(&turn)
	if strings.Contains(turn.InputPreview, "synthetic-secret") || strings.Contains(turn.ToolCalls[0].Command, "synthetic-command") || turn.ToolCalls[0].Arguments.(map[string]any)["password"] != "[REDACTED]" {
		t.Fatal("shared policy did not receive original raw content")
	}
}

func TestModernSkillEventDoesNotCreateToolOrExposeContentWhenDisabled(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 800)
	call := record(chatID, rootID, "chat", 200, 400)
	call.Events = []Event{{Name: "github.copilot.skill.invoked", Attributes: map[string]any{"gen_ai.skill.name": "metadata-skill", "gen_ai.skill.source.uri": "/private/skill", "gen_ai.skill.description": "private description"}}}
	turns, err := BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "none"})
	if err != nil || len(turns) != 1 || len(turns[0].ToolCalls) != 0 || !reflect.DeepEqual(turns[0].ExtraAttributes["copilot.skill.invoked"], []string{"metadata-skill"}) {
		t.Fatal("unowned skill event was lost or given an invented tool")
	}
	tool := record(toolID, rootID, "execute_tool", 500, 700)
	tool.Attributes["gen_ai.skill.name"] = "metadata-skill"
	tool.Attributes["gen_ai.skill.source.uri"] = "/private/skill"
	tool.Attributes["gen_ai.skill.description"] = "private description"
	tool.Attributes["gen_ai.system_instructions"] = "private system"
	turns, err = BuildTurns([]Record{root, call, tool}, Options{Target: target.CLI, CaptureContent: "none"})
	if err != nil || len(turns) != 1 || turns[0].ToolCalls[0].Skill == nil {
		t.Fatal("tool skill identity missing")
	}
	skill := turns[0].ToolCalls[0].Skill
	if skill.Path != "" || skill.Description != "" || skill.OutputPreview != "" {
		t.Fatal("capture=none leaked skill content")
	}
}

func TestNativeOutputKindsCommandAliasesAndSourceOverrides(t *testing.T) {
	for _, tc := range []struct {
		output any
		kind   string
	}{
		{`[{"role":"assistant","parts":[{"type":"text","content":"hello"}]}]`, "text"},
		{`[{"role":"assistant","parts":[{"type":"text","content":"{\"answer\":42}"}]}]`, "json"},
		{`[{"role":"assistant","parts":[{"type":"json","content":{"answer":42}}]}]`, "json"},
	} {
		root := record(rootID, "", "invoke_agent", 100, 800)
		root.Resource = map[string]any{"host.name": "original"}
		call := record(chatID, rootID, "chat", 200, 400)
		call.Attributes["gen_ai.output.messages"] = tc.output
		turns, err := BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "full", ResourceAttributes: map[string]any{"host.name": "configured"}})
		if err != nil || len(turns) != 1 || turns[0].LLMCalls[0].OutputKind != tc.kind || turns[0].Resource["host.name"] != "configured" {
			t.Fatalf("output classification/config precedence: %#v %v", turns, err)
		}
	}
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, key := range []string{"command", "cmd", "script", "CommandLine"} {
			root := record(rootID, "", "invoke_agent", 100, 800)
			tool := record(toolID, rootID, "execute_tool", 200, 400)
			tool.Attributes["gen_ai.tool.call.arguments"] = map[string]any{key: "echo observed"}
			turns, err := BuildTurns([]Record{root, tool}, Options{Target: installedTarget, CaptureContent: "full"})
			if err != nil || len(turns) != 1 || turns[0].ToolCalls[0].Command != "echo observed" {
				t.Fatal("command alias was not mapped", installedTarget, key)
			}
		}
	}
}

func TestTokenCountKeepsIntegersExactAndRejectsInvalidCounts(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  int64
	}{
		{json.Number("9007199254740993"), 9007199254740993},
		{"9007199254740993", 9007199254740993},
		{int64(math.MaxInt64), math.MaxInt64},
		{json.Number("9223372036854775808"), 0},
		{"9223372036854775808", 0},
		{float64(1.5), 0},
		{float64(math.Inf(1)), 0},
		{json.Number("-1"), 0},
	} {
		if got := tokenCount(tc.value); got != tc.want {
			t.Fatalf("tokenCount(%v)=%d want%d", tc.value, got, tc.want)
		}
	}
}

func TestNativeProjectsOnlyObservedModelRequestParameters(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 800)
	call := record(chatID, rootID, "chat", 200, 400)
	parameters := map[string]any{"gen_ai.request.temperature": 0.2, "gen_ai.request.top_p": 0.9, "gen_ai.request.max_tokens": int64(1024), "gen_ai.request.stop_sequences": []any{"END", "STOP"}}
	for name, value := range parameters {
		call.Attributes[name] = value
	}
	turns, err := BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
	if err != nil || len(turns) != 1 {
		t.Fatal(err)
	}
	for name, want := range parameters {
		if !reflect.DeepEqual(turns[0].LLMCalls[0].ExtraAttributes[name], want) {
			t.Fatal("observed model parameter lost", name)
		}
	}
	call.Attributes = map[string]any{"gen_ai.operation.name": "chat"}
	turns, err = BuildTurns([]Record{root, call}, Options{Target: target.CLI, CaptureContent: "full"})
	if err != nil || len(turns) != 1 {
		t.Fatal(err)
	}
	for name := range parameters {
		if _, ok := turns[0].LLMCalls[0].ExtraAttributes[name]; ok {
			t.Fatal("invented model parameter", name)
		}
	}
}

func TestExplicitInternalChildrenDoNotEnterBusinessTreeOrUsage(t *testing.T) {
	for _, classification := range []string{"title", "summary", "heartbeat", "compaction"} {
		for _, expected := range []int{1, 2} {
			t.Run(classification+"/"+string(rune('0'+expected)), func(t *testing.T) {
				root := record(rootID, "", "invoke_agent", 100, 900)
				root.Attributes["github.copilot.turn_count"] = expected
				// The aggregate may include internal work and cannot safely fill
				// missing token fields on the business call.
				for _, name := range []string{"input_tokens", "output_tokens", "cache_read.input_tokens", "cache_creation.input_tokens", "reasoning_tokens"} {
					root.Attributes["gen_ai.usage."+name] = int64(999)
				}
				call := record(chatID, rootID, "chat", 200, 350)
				call.Attributes["gen_ai.request.model"] = "business-model"
				call.Attributes["gen_ai.usage.input_tokens"] = int64(11)
				call.Attributes["gen_ai.output.messages"] = "Business answer"
				tool := record(toolID, chatID, "execute_tool", 350, 400)
				tool.Attributes["gen_ai.tool.name"] = "business-tool"
				internal := record("eeeeeeeeeeeeeeee", rootID, "chat", 450, 800)
				internal.Attributes["github.copilot.request.type"] = classification
				internal.Attributes["gen_ai.request.model"] = "internal-model"
				internal.Attributes["gen_ai.usage.input_tokens"] = int64(900)
				internal.Attributes["gen_ai.usage.output_tokens"] = int64(900)
				internal.Attributes["gen_ai.output.messages"] = "Internal output"
				internal.Events = []Event{{Name: "github.copilot.session.abort"}, {Name: "github.copilot.skill.invoked", Attributes: map[string]any{"gen_ai.skill.name": "internal-skill"}}}
				inheritedTool := record("ffffffffffffffff", internal.SpanID, "execute_tool", 500, 550)
				inheritedTool.Attributes["gen_ai.tool.name"] = "internal-child-tool"
				explicitTool := record("9999999999999999", rootID, "execute_tool", 600, 650)
				explicitTool.Attributes["copilot.request.type"] = classification
				explicitTool.Attributes["gen_ai.tool.name"] = "internal-explicit-tool"
				turns, err := BuildTurns([]Record{root, call, tool, internal, inheritedTool, explicitTool}, Options{Target: target.CLI, CaptureContent: "full"})
				if err != nil || len(turns) != 1 {
					t.Fatalf("received internal chat must not make root permanently pending: %#v %v", turns, err)
				}
				turn := turns[0]
				if len(turn.LLMCalls) != 1 || turn.LLMCalls[0].CallID != chatID || len(turn.ToolCalls) != 1 || turn.ToolCalls[0].SpanID != toolID {
					t.Fatalf("internal model/tool entered business tree: %#v", turn)
				}
				if turn.Usage != (model.Usage{InputTokens: 11}) || turn.OutputPreview != "Business answer" || turn.FinalStatus != model.FinalStatusCompleted {
					t.Fatalf("internal usage/output/cancellation leaked: %#v", turn)
				}
				if _, exists := turn.ExtraAttributes["copilot.skill.invoked"]; exists {
					t.Fatal("internal skill metadata entered business tree")
				}
				spans := (semantic.Builder{ScopeName: "copilot-test"}).Build(turn)
				llmCount := 0
				for _, span := range spans {
					if span.Name == "llm" {
						llmCount++
						if span.Attributes["gen_ai.request.model"] != "business-model" {
							t.Fatal("internal model span was exported")
						}
					}
				}
				var tokenSum float64
				for _, point := range metrics.Build(spans) {
					if point.Name == "gen_ai.client.token.usage" {
						tokenSum += point.Value
					}
				}
				if llmCount != 1 || tokenSum != 11 {
					t.Fatalf("internal spans/tokens exported: llms=%d tokens=%v", llmCount, tokenSum)
				}
			})
		}
	}
}
