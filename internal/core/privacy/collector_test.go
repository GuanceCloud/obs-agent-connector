package privacy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func TestCollectorPreparesJournalOnceAndAppliesHistoryAlias(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"rules":[
		{"id":"command","pattern":"FIXTURE","action":"replace","replacement":"FIXTURE-safe","riskType":"test_result"},
		{"id":"history","fieldPath":"gen_ai.input.messages.0.parts.0.arguments.private","action":"drop"}
	]}}}`)
	schema := map[string]Field{"args": {Category: ToolArguments, Path: Arguments}}
	payload := map[string]any{"args": map[string]any{"command": "FIXTURE command", "private": "only direct"}}
	journal := c.ProtectJournal(payload, schema)
	body, err := json.Marshal(journal)
	if err != nil || json.Unmarshal(body, &journal) != nil || strings.Contains(string(body), "FIXTURE command") {
		t.Fatalf("journal retained raw argument: %s", body)
	}
	source := c.OpenJournal(journal, nil, schema).Source(nil, "args")
	rawHistory := []any{map[string]any{"role": "assistant", "parts": []any{
		map[string]any{"type": "tool_call", "arguments": source},
	}}}
	turn := model.Turn{
		ToolCalls: []model.ToolCall{{Arguments: source, InputPreview: "original preview", Command: "FIXTURE command"}},
		LLMCalls:  []model.LLMCall{{InputMessages: rawHistory, InputPreview: CapturePreview(rawHistory, RawContent)}},
	}
	findings := c.FilterTurn(&turn)
	body, _ = json.Marshal(turn)
	if strings.Contains(string(body), "FIXTURE-safe-safe") || !strings.Contains(string(body), "FIXTURE-safe command") ||
		strings.Contains(string(body), "original preview") || strings.Count(string(body), "only direct") != 2 {
		t.Fatalf("unexpected prepared turn: %s", body)
	}
	if len(findings[1]) != 1 || len(findings[2]) != 1 {
		t.Fatalf("findings were lost or duplicated: %+v", findings)
	}
}

func TestCollectorDisablesAttachmentInsideAllowedResult(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"categories":{"attachments":false},"rules":[
		{"id":"image","pattern":"SYNTHETIC-IMAGE","riskType":"test_image","action":"keep"},
		{"id":"result","pattern":"SYNTHETIC-TEXT","riskType":"test_result","action":"mask"}
	]}}}`)
	value := []any{
		map[string]any{"type": "image", "source": map[string]any{"data": "SYNTHETIC-IMAGE"}},
		map[string]any{"type": "text", "text": "SYNTHETIC-TEXT"},
	}
	prepared := c.Prepare(ToolResults, Result, value)
	body, _ := json.Marshal(prepared)
	if strings.Contains(string(body), "SYNTHETIC") || !strings.Contains(string(body), "[REDACTED]") ||
		len(prepared.Findings) != 1 || prepared.Findings[0].Category != ToolResults {
		t.Fatalf("unexpected queued tool result: %s", body)
	}
	if values := prepared.Value.([]any); len(values) != 2 || values[0] != nil {
		t.Fatalf("attachment removal changed array positions: %#v", values)
	}
}

func TestCollectorStaleReplayPreservesMetadataAndDropsCachedContent(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"rules":[{"id":"fixture","pattern":"old marker","action":"keep","riskType":"old_risk"}]}}}`)
	schema := map[string]Field{"prompt": {Category: UserInput, Path: InputText}}
	journal := c.ProtectJournal(map[string]any{"prompt": "old marker"}, schema)
	turn := model.Turn{
		TraceID: "trace-identity", SessionID: "session-identity", Usage: model.Usage{InputTokens: 7},
		InputPreview: "old marker",
		LLMCalls: []model.LLMCall{{InputMessages: "old marker", ExtraAttributes: map[string]any{
			"dcode.input.messages": "old marker", "timing.source": "agent clock",
		}}},
		ToolCalls: []model.ToolCall{{CallID: "kept", Result: "old marker", Reason: "old marker"}},
	}
	var queue QueuedTurn
	queue.Protect(c, &turn)
	same := queue.Current(c, &turn)
	if turn.InputPreview == "" || !reflect.DeepEqual(same, queue.PrivacyFindings) {
		t.Fatal("current snapshot lost its filtered content or findings")
	}

	revised := testCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false}}}}`)
	carried, metadata := revised.CarryJournal(journal, map[string]any{"session_id": "fixture", "prompt": "old marker"}, schema)
	encoded, _ := json.Marshal(carried)
	if strings.Contains(string(encoded), "old marker") || metadata["prompt"] != nil || metadata["session_id"] != "fixture" {
		t.Fatal("journal handoff copied stale content or dropped metadata")
	}
	stale := queue.Current(revised, &turn)
	body, _ := json.Marshal(turn)
	for _, retained := range []string{"trace-identity", "session-identity", "agent clock", "kept"} {
		if !strings.Contains(string(body), retained) {
			t.Errorf("stale retry lost %q", retained)
		}
	}
	if strings.Contains(string(body), "old marker") || turn.Usage.InputTokens != 7 ||
		queue.PrivacyRevision != revised.Revision() {
		t.Fatalf("stale snapshot was not safely cleared: %s", body)
	}
	for _, group := range stale {
		if len(group) != 0 {
			t.Fatal("stale snapshot retained findings")
		}
	}
}

func testCollector(t *testing.T, config string) Collector {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "connector.json")
	t.Setenv("HOME", home)
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return NewCollector("fixture", "full", 4_096)
}
