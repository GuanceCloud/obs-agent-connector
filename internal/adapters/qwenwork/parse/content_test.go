package parse

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/qwenwork/config"
)

func TestReadMessageContentFormats(t *testing.T) {
	for _, tc := range []struct {
		name, humanInput, userContent, assistantContent string
	}{
		{
			name:        "desktop hook strings",
			userContent: `"first line\nsecond line"`, assistantContent: `"probe reply"`,
		},
		{
			name:             "user blocks and assistant string",
			userContent:      `[{"type":"text","text":"<system-reminder>private context</system-reminder>first line"},{"type":"image","data":"not text"},{"type":"text","text":"second line"}]`,
			assistantContent: `"probe reply"`,
		},
		{
			name:             "user string and assistant blocks",
			userContent:      `"first line\nsecond line"`,
			assistantContent: `[{"type":"thinking","thinking":"not visible"},{"type":"text","text":"probe reply"}]`,
		},
		{
			name:             "user and assistant blocks",
			userContent:      `[{"type":"text","text":"first line"},{"type":"text","text":"second line"}]`,
			assistantContent: `[{"type":"text","text":"probe reply"}]`,
		},
		{
			name:             "legacy human input takes precedence",
			humanInput:       `,"humanInput":{"text":"first line\nsecond line"}`,
			userContent:      `[{"type":"text","text":"ignored fallback"}]`,
			assistantContent: `[{"type":"text","text":"probe reply"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := fmt.Sprintf(`{"type":"user","sessionId":"session","uuid":"user-1","promptId":"prompt-1","timestamp":"2026-12-02T08:25:06.171Z","message":{"role":"user","content":%s}%s}`, tc.userContent, tc.humanInput)
			assistant := fmt.Sprintf(`{"type":"assistant","sessionId":"session","uuid":"assistant-1","timestamp":"2026-12-02T08:25:08.938Z","message":{"role":"assistant","id":"call-1","model":"standard","stop_reason":"end_turn","content":%s}}`, tc.assistantContent)
			in, cfg := messageContentFixture(t, user, assistant)
			turns, pending, err := Read(in, cfg, nil)
			if err != nil || pending || len(turns) != 1 {
				t.Fatalf("turns=%d pending=%v err=%v", len(turns), pending, err)
			}
			turn := turns[0]
			if turn.TurnID != "user-1" || turn.InputPreview != "first line second line" || turn.OutputPreview != "probe reply" {
				t.Fatalf("id=%q input=%q output=%q", turn.TurnID, turn.InputPreview, turn.OutputPreview)
			}
			if len(turn.LLMCalls) != 1 || len(turn.AssistantOutputs) != 1 || turn.AssistantOutputs[0].OutputPreview != "probe reply" {
				t.Fatal("visible reply did not produce one LLM call and one Assistant output")
			}
		})
	}
}

func TestMessageContentDoesNotStartInternalTurns(t *testing.T) {
	const user = `{"type":"user","uuid":"user-1","timestamp":"2026-12-02T08:25:06.171Z","message":{"role":"user","content":"probe prompt"}}`
	const assistant = `{"type":"assistant","uuid":"assistant-1","timestamp":"2026-12-02T08:25:08.938Z","message":{"role":"assistant","id":"call-1","content":"probe reply"}}`
	for _, tc := range []struct{ name, record string }{
		{"system reminder", `"message":{"role":"user","content":"<system-reminder>private context</system-reminder>"}`},
		{"tool result with text", `"message":{"role":"user","content":[{"type":"text","text":"tool context"},{"type":"tool_result","tool_use_id":"tool-1","content":"result"}]}`},
		{"structured tool result", `"toolUseResult":{"kind":"tool-status"},"message":{"role":"user","content":"tool result"}`},
		{"interruption", `"message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}`},
		{"meta record", `"isMeta":true,"message":{"role":"user","content":"internal note"}`},
		{"sidechain", `"isSidechain":true,"message":{"role":"user","content":"internal note"}`},
		{"non-human origin", `"origin":{"kind":"system"},"message":{"role":"user","content":"internal note"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			internal := `{"type":"user","uuid":"internal-1","timestamp":"2026-12-02T08:25:07Z",` + tc.record + `}`
			in, cfg := messageContentFixture(t, user, internal, assistant)
			turns, pending, err := Read(in, cfg, nil)
			if err != nil || pending || len(turns) != 1 {
				t.Fatalf("turns=%d pending=%v err=%v", len(turns), pending, err)
			}
			if turns[0].TurnID != "user-1" || turns[0].InputPreview != "probe prompt" {
				t.Fatalf("internal record became a prompt: id=%q input=%q", turns[0].TurnID, turns[0].InputPreview)
			}
		})
	}
}

func messageContentFixture(t *testing.T, lines ...string) (HookInput, config.Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return HookInput{
		Event: "Stop", SessionID: "session", TranscriptPath: path,
		ObservedAt: time.Date(2026, 12, 2, 8, 25, 9, 178919000, time.UTC).UnixNano(),
	}, config.Config{CaptureContent: "preview", MaxChars: 160}
}
