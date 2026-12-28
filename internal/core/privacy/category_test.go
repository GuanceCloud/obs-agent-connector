package privacy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func TestSafePolicyDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "PRIVATE.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	for _, tc := range []struct{ rule, want string }{
		{`{"id":"PRIVATE","pattern":"PRIVATE"}`, "action: required"},
		{`{"id":"PRIVATE","category":"PRIVATE","action":"drop"}`, "category: use"},
		{`{"id":"PRIVATE","category":["PRIVATE"]}`, "category: expected a string"},
		{`{"id":"PRIVATE","pattern":"[PRIVATE","action":"mask"}`, "pattern: invalid"},
		{`{"id":"PRIVATE","fieldPath":"PRIVATE..text","action":"mask"}`, "fieldPath: use"},
		{`{"id":"PRIVATE","enabled":null}`, "enabled: expected"},
		{`{"id":"PRIVATE","replacement":123}`, "replacement: expected"},
		{`{"id":"PRIVATE","PRIVATE":true}`, "unknown field"},
	} {
		body := `{"x_token":"PRIVATE","privacy":{"agents":{"PRIVATE":{"rules":[{"id":"phone-number","enabled":true},` + tc.rule + `]}}}}`
		writeTestConfig(t, path, []byte(body))
		p, err := LoadPolicy("", "codex")
		for _, e := range []error{err, CheckPolicy()} {
			if e == nil || strings.Contains(e.Error(), "PRIVATE") || !strings.Contains(e.Error(), "privacy.agents[0].rules[1]") || !strings.Contains(e.Error(), tc.want) {
				t.Errorf("unexpected diagnostic %v", e)
			}
		}
		if p.Allows("full", UserInput) || !strings.Contains(err.Error(), "metadata collection continues") {
			t.Fatal("runtime must fail closed with a warning")
		}
	}
	writeTestConfig(t, path, []byte("{\n  \"PRIVATE\": !}"))
	if err := CheckPolicy(); err == nil || !strings.Contains(err.Error(), "line 2, byte column 14") || strings.Contains(err.Error(), "PRIVATE") {
		t.Errorf("syntax location: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := CheckPolicy(); err == nil || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatal("missing file was accepted or exposed")
	}
}

func TestCategoryInheritanceAndReplay(t *testing.T) {
	const settings = `{"defaults":{"rules":[{"id":"n","category":"userInput","pattern":"123","action":"mask","riskType":"number"}]},"agents":{"codex":{"rules":[{"id":"n","fieldPath":"future.*.text","action":"replace","replacement":"ok"}]}}}`
	p := testPolicy(t, settings)
	for _, tc := range []struct {
		cat        Category
		path, want string
	}{
		{UserInput, "future.0.text", "number ok"},
		{AssistantOutput, "future.0.text", "number 123"},
		{ToolResults, "future.0.text", "number 123"},
		{UserInput, "future.0.other", "number 123"},
	} {
		v, f := p.ApplyObserved("preview", tc.cat, tc.path, "number 123", 0)
		if v != tc.want || (len(f) == 1) != (tc.want == "number ok") {
			t.Errorf("unexpected edit or finding: %v %v", v, f)
		}
	}
	_, found := p.ApplyBridge("full", UserInput, "future.0.text", "123", 100)
	next := testPolicy(t, strings.Replace(settings, "userInput", "assistantOutput", 1))
	if p.Fingerprint() == next.Fingerprint() || len(next.RetainFindings("full", found)) != 0 || len(p.RetainFindings("full", append(found, found...))) != 1 {
		t.Fatal("category did not invalidate cached policy or findings")
	}
	for _, mode := range []string{"none", "full"} {
		policy := p
		if mode == "full" {
			policy = testPolicy(t, strings.Replace(settings, `"defaults":{`, `"defaults":{"categories":{"userInput":false},`, 1))
		}
		if v, f := policy.ApplyQueued(mode, UserInput, "future.0.text", "123", 100); v != nil || len(f) != 0 {
			t.Fatal("disabled category retained content")
		}
	}
}

func TestScopedMixedHistory(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"rules":[
 {"id":"number","category":"userInput","pattern":"123","action":"replace","replacement":"123-safe","riskType":"test"},
 {"id":"preview","category":"toolResults","fieldPath":"input_preview","pattern":"123","action":"mask","riskType":"test"},
 {"id":"omit","category":"assistantOutput","action":"drop"}
 ]}}}`)
	messages := []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "123"}}},
		map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "text", "content": "omit"}, map[string]any{"type": "tool_call", "arguments": "123"}}},
		map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "tool_call_response", "response": "123"}}},
	}
	turn := model.Turn{InputMessages: messages, InputPreview: FormatPreview(messages, 0)}
	var q QueuedTurn
	q.Protect(c, &turn)
	f := q.Current(c, &turn)[0]
	data, _ := json.Marshal(turn.InputMessages)
	if strings.Contains(string(data), "omit") || strings.Contains(string(data), "REDACTED") || !strings.Contains(turn.InputPreview, `"response":"[REDACTED]"`) || !strings.Contains(turn.InputPreview, `"arguments":"123"`) || !strings.Contains(turn.InputPreview, `"content":"123-safe"`) || len(f) != 2 {
		t.Fatalf("unexpected history: %s %s %v", data, turn.InputPreview, f)
	}
}

func TestScopedAttachmentsAndToolResults(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"rules":[
 {"id":"image","category":"attachments","pattern":"123","action":"mask"},
 {"id":"text","category":"toolResults","pattern":"123","action":"replace","replacement":"ok"}
 ]}}}`)
	result := c.Prepare(ToolResults, Result, `[{"type":"image","data":"123"},{"type":"text","text":"123"}]`)
	if result.Value != `[{"data":"[REDACTED]","type":"image"},{"text":"ok","type":"text"}]` {
		t.Fatal(result.Value)
	}
}

func TestWorkerPolicyLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "PRIVATE.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	writeTestConfig(t, path, []byte(`{"privacy":{"defaults":{"rules":[{"id":"PRIVATE","category":"userInput"}]}}}`))
	log := filepath.Join(dir, "hook.log")
	c := NewHookCollector("kiro", "full", 200, log)
	data, err := os.ReadFile(log)
	if err != nil || c.Policy.Allows("full", UserInput) || strings.Contains(string(data), "PRIVATE") {
		t.Fatal("unsafe diagnostic or policy")
	}
	for _, want := range []string{"PRIVACY_POLICY_INVALID", "content disabled", "metadata collection continues", "privacy.defaults.rules[0].action"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s in hook log", want)
		}
	}
}

func TestCategoryOverrideInvalidatesQueuedContent(t *testing.T) {
	const settings = `{"privacy":{"defaults":{"rules":[{"id":"n","category":"systemInstructions","pattern":"123","action":"mask","riskType":"test"}]},"agents":{"fixture":{"rules":[{"id":"n","category":"assistantOutput"}]}}}}`
	before := testCollector(t, settings)
	after := testCollector(t, strings.Replace(settings, "assistantOutput", "userInput", 1))
	turn := model.Turn{SessionID: "retained", InputPreview: "123", OutputPreview: "123"}
	var q QueuedTurn
	q.Protect(before, &turn)
	if turn.InputPreview != "123" || turn.OutputPreview != masked || len(q.PrivacyFindings[0]) != 1 {
		t.Fatal("wrong effective category")
	}
	q.Current(after, &turn)
	if turn.SessionID != "retained" || turn.InputPreview != "" || turn.OutputPreview != "" || len(q.PrivacyFindings[0]) != 0 {
		t.Fatal("old revision survived category change")
	}
}
