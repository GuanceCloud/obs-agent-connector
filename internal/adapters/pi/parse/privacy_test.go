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
	policyBody := `{"privacy":{"defaults":{"rules":[{"id":"mask-result","fieldPath":"gen_ai.tool.call.result.content.0.text","action":"mask","riskType":"fixture"}]}}}`
	if err := os.WriteFile(policyPath, []byte(policyBody), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t)
	var err error
	cfg.Privacy, err = privacy.LoadPolicy("", "pi")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := fixtureSnapshot(t)
	parts := []any{map[string]any{"type": "text", "text": raw}}
	for i := range snapshot.Events {
		event := &snapshot.Events[i]
		if event.Type == "tool_end" {
			event.Result = map[string]any{"content": parts}
			break
		}
	}
	for i := range snapshot.Events {
		for j := range snapshot.Events[i].Messages {
			m := &snapshot.Events[i].Messages[j]
			if m.Role == "toolResult" {
				m.Content = parts
			}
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
			event.Result = map[string]any{"content": parts}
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
