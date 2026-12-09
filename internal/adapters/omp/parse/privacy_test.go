package parse

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func TestNestedToolResultRulesApplyToHistory(t *testing.T) {
	const raw = "fixture-internal-result"
	policyPath := filepath.Join(t.TempDir(), "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policyPath)
	policyBody := `{"privacy":{"defaults":{"rules":[{"id":"mask-result","fieldPath":"gen_ai.tool.call.result.0.text","action":"mask","riskType":"fixture"}]}}}`
	if err := os.WriteFile(policyPath, []byte(policyBody), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t)
	var err error
	cfg.Privacy, err = privacy.LoadPolicy("", "omp")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := fixtureSnapshot(t)
	parts := []any{map[string]any{"type": "text", "text": raw}}
	for i := range snapshot.Events {
		event := &snapshot.Events[i]
		if event.Type == "tool_end" {
			event.Result = parts
			snapshot.Events = append(snapshot.Events[:i+1], append([]Event{{
				Type: "context", At: event.At + 1,
				Messages: []Message{{Role: "toolResult", ToolCallID: event.CallID, Content: parts}},
			}}, snapshot.Events[i+1:]...)...)
			break
		}
	}
	prepared := snapshot.Prepare(cfg)
	body, err := json.Marshal(prepared)
	if err != nil || strings.Contains(string(body), raw) {
		t.Fatal("the snapshot contains the original structured result or its history copy")
	}
	turn, err := Normalize(prepared, cfg)
	if err != nil || len(turn.LLMCalls) == 0 {
		t.Fatalf("normalize snapshot: %v", err)
	}
	history, _ := json.Marshal(turn.LLMCalls[len(turn.LLMCalls)-1].InputMessages)
	if !strings.Contains(string(history), "[REDACTED]") || strings.Contains(string(history), raw) {
		t.Fatalf("nested rule did not apply to the history: %s", history)
	}
}

func TestToolHistoryOmitsCredentialsSplitAcrossParts(t *testing.T) {
	cfg := testConfig(t)
	var findings []privacy.Finding
	capture := snapshotCapture{cfg: cfg, applyPolicy: cfg.Privacy.Apply, findings: &findings}
	parts := []any{
		map[string]any{"type": "text", "text": "Bearer"},
		map[string]any{"type": "text", "text": "fixture-cross-block-token"},
	}
	if capture.toolHistory(parts, false) != nil || len(findings) != 1 || findings[0].RuleID != "credential-bearer" {
		t.Fatal("the split credential was not suppressed and reported")
	}
}

func TestQueuedFindingsAndDecodedSkillMetadata(t *testing.T) {
	cfg := testConfig(t)
	snapshot := fixtureSnapshot(t)
	const frontmatter = "---\ndescription: \"\\u0042earer fixture-encoded-description\"\nversion: \"\\u0042earer fixture-encoded-version\"\n---\nsk-1234567890123456"
	for i := range snapshot.Events {
		if event := &snapshot.Events[i]; event.Type == "tool_end" {
			parts := []any{map[string]any{"type": "text", "text": frontmatter}}
			event.Result = parts
		}
	}
	prepared := snapshot.Prepare(cfg)
	cfg.MaxChars--
	replayed := prepared.Filter(cfg)
	turn, err := Normalize(replayed, cfg)
	if err != nil || len(turn.ToolCalls) != 1 {
		t.Fatalf("normalize snapshot: %v", err)
	}
	skill := turn.ToolCalls[0].Skill
	if skill == nil || skill.Description != "Bearer [REDACTED]" || skill.Version != "Bearer [REDACTED]" {
		t.Fatalf("unsafe decoded skill metadata: %#v", skill)
	}
	var findings string
	for _, span := range (semantic.Builder{}).Build(turn) {
		if span.Name == "tool:read" {
			findings, _ = span.Attributes["gtrace.risk.findings"].(string)
		}
	}
	for _, want := range []string{"credential-token", "gen_ai.skill.description", "gen_ai.skill.version"} {
		if !strings.Contains(findings, want) {
			t.Errorf("missing finding for %s after replay", want)
		}
	}

	cfg.CaptureContent = "none"
	for _, event := range replayed.Filter(cfg).Events {
		for _, finding := range event.Findings {
			if finding.Category == privacy.ToolResults {
				t.Fatal("a finding survived with its category disabled")
			}
		}
	}
}

func TestQueuedArrayPathsSurviveDrops(t *testing.T) {
	cfg := testConfig(t)
	policyPath := filepath.Join(t.TempDir(), "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policyPath)
	const drop = `{"id":"drop-label","pattern":"^remove$","action":"drop"}`
	const mask = `{"id":"mask-index","fieldPath":"gen_ai.tool.call.arguments.labels.1","action":"mask"}`
	load := func(rules string) privacy.Policy {
		body := `{"privacy":{"defaults":{"rules":[` + rules + `]}}}`
		if err := os.WriteFile(policyPath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		policy, err := privacy.LoadPolicy("", "omp")
		if err != nil {
			t.Fatal(err)
		}
		return policy
	}

	raw := fixtureSnapshot(t)
	start := -1
	for i := range raw.Events {
		if raw.Events[i].Type == "tool_start" {
			start = i
			raw.Events[i].Args = map[string]any{"labels": []any{"remove", "sensitive-customer-value"}}
			break
		}
	}
	if start < 0 {
		t.Fatal("missing tool start in fixture")
	}
	cfg.Privacy = load(drop)
	prepared := raw.Prepare(cfg)
	items, _ := prepared.Events[start].Args.(map[string]any)["labels"].([]any)
	if len(items) != 2 || items[0] != nil {
		t.Fatalf("prepared queue changed array indices: %v", items)
	}

	cfg.Privacy = load(drop + "," + mask)
	replayed := prepared.Filter(cfg)
	masked, _ := replayed.Events[start].Args.(map[string]any)["labels"].([]any)
	if len(masked) != 2 || masked[1] != "[REDACTED]" {
		t.Fatalf("indexed rule missed the queued value: %v", masked)
	}

	legacy := raw
	legacy.PrivacyRevision = "2/legacy"
	legacy.Events[start].Args = map[string]any{"labels": []any{"sensitive-customer-value"}}
	replayed = legacy.Filter(cfg)
	if labels := replayed.Events[start].Args.(map[string]any)["labels"]; labels != nil {
		t.Errorf("legacy array with unknown positions reached replay: %v", labels)
	}
}

func TestJoinedMessageTextIsFilteredBeforeExport(t *testing.T) {
	cfg := testConfig(t)
	raw := fixtureSnapshot(t)
	const secret = "fixture-cross-block-assistant"
	const userSecret = "fixture-cross-block-user"
	last := len(raw.Events) - 1
	raw.Events[last].Message.Content = []any{
		map[string]any{"type": "text", "text": "Bearer"},
		map[string]any{"type": "text", "text": secret},
	}
	for i := range raw.Events {
		if raw.Events[i].Type == "input" {
			raw.Events[i].Message.Content = []any{
				map[string]any{"type": "text", "text": "Bearer"},
				map[string]any{"type": "text", "text": userSecret},
			}
		}
	}
	prepared := raw.Prepare(cfg)
	body, err := json.Marshal(prepared)
	if err != nil || strings.Contains(string(body), secret) || strings.Contains(string(body), userSecret) {
		t.Fatal("prepared snapshot contains a split credential")
	}
	turn, err := Normalize(prepared, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if turn.InputPreview != "Bearer [REDACTED]" {
		t.Fatal("the joined user input was not redacted")
	}
	if turn.OutputPreview != "Bearer [REDACTED]" || len(turn.AssistantOutputs) == 0 ||
		turn.AssistantOutputs[len(turn.AssistantOutputs)-1].OutputPreview != "Bearer [REDACTED]" ||
		turn.LLMCalls[len(turn.LLMCalls)-1].OutputPreview != "Bearer [REDACTED]" {
		t.Fatal("the redacted joined text was not used across assistant previews")
	}
	spans, err := json.Marshal((semantic.Builder{}).Build(turn))
	if err != nil || strings.Contains(string(spans), secret) || strings.Contains(string(spans), userSecret) ||
		!strings.Contains(string(spans), "credential-bearer") {
		t.Fatal("the telemetry missed the finding or exposed the fixture")
	}
}
