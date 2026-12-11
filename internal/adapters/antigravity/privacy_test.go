package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestRedactionBeforeLimitsAndCaptureModes(t *testing.T) {
	const (
		hookSecret    = "fixture-hook-header-secret"
		apiSecret     = "fixture-api-argument-secret"
		bearerSecret  = "fixture-bearer-credential"
		noCaptureText = "fixture-content-for-capture"
	)
	for _, test := range []struct {
		mode       string
		wantLength int
	}{{"none", 0}, {"preview", 256}, {"full", 600}} {
		t.Run(test.mode, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, map[string]any{"captureContent": test.mode, "maxChars": 600})
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			prompt := noCaptureText + " X-Token: " + hookSecret + "\n" + strings.Repeat("a", 1000)
			command := "run --api-key " + apiSecret + " Bearer " + bearerSecret
			writeSteps(t, path, baseUser(prompt),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": "run_command"}}}),
				map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": "Test output"},
				basePlanner(3, "DONE", map[string]any{"content": "Fixture response."}),
			)
			h.hook(t, path, preToolUse, 200, map[string]any{
				"stepIdx": 2, "toolCall": map[string]any{"id": "synthetic-command", "name": "run_command",
					"args": map[string]any{"CommandLine": command, "credentials": map[string]any{"X-Token": hookSecret}}},
			})
			h.hook(t, path, postToolUse, 350, map[string]any{
				"stepIdx": 2, "toolCall": map[string]any{"id": "synthetic-command", "name": "run_command"},
				"error": "Authorization: Bearer " + bearerSecret,
			})
			id := h.stop(t, path, 1000, "NO_TOOL_CALL")
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wires := r.snapshot()
			if len(wires) != 2 {
				t.Fatalf("expected two signals, got %d", len(wires))
			}
			journal, err := os.ReadFile(h.store.journalPath(fixtureSession))
			if err != nil {
				t.Fatal(err)
			}
			for _, source := range [][]byte{journal, wires[0].body, wires[1].body} {
				for _, secret := range []string{hookSecret, apiSecret, bearerSecret, path} {
					if bytes.Contains(source, []byte(secret)) {
						t.Fatal("private fixture material reached storage or OTLP")
					}
				}
			}
			if bytes.Contains(journal, []byte(noCaptureText)) || bytes.Contains(journal, []byte("synthetic-artifacts")) ||
				bytes.Contains(journal, []byte("/workspace/fixture")) {
				t.Fatal("hook journal retained raw prompts or paths")
			}
			spans := traceRequest(t, wires[0]).ResourceSpans[0].ScopeSpans[0].Spans
			root, tool := spanNamed(t, spans, "invoke_agent"), spanNamed(t, spans, "tool:run_command")
			preview := stringAttr(root.Attributes, "input_preview")
			if len(preview) != test.wantLength {
				t.Fatalf("preview length = %d, want %d", len(preview), test.wantLength)
			}
			if test.mode == "none" {
				for _, element := range []string{"reason", "error.message", "tool_command", "gen_ai.tool.call.arguments"} {
					if stringAttr(tool.Attributes, element) != "" || attribute(tool.Attributes, element).KVListValue != nil ||
						attribute(tool.Attributes, element).ArrayValue != nil {
						t.Fatalf("disabled capture emitted %s", element)
					}
				}
				if bytes.Contains(wires[0].body, []byte(noCaptureText)) || bytes.Contains(journal, []byte("CommandLine")) {
					t.Fatal("capture none retained content")
				}
			} else if stringAttr(tool.Attributes, "tool_command") != "run --api-key [REDACTED] Bearer [REDACTED]" {
				t.Fatal("safe command was not exported after journal replay")
			}
		})
	}
}

func TestJournalRedactsBeforeTruncatingAndBoundsUTF8(t *testing.T) {
	h := newHarness(t, "", map[string]any{"captureContent": "full", "maxChars": 19})
	path := useFixture(t, "single-turn", "antigravity")
	h.hook(t, path, preToolUse, 200, map[string]any{
		"stepIdx": 2, "toolCall": map[string]any{"id": "fixture-tool", "name": "run_command",
			"args": map[string]any{"CommandLine": "X-Token: synthetic-secret-tail", "Text": strings.Repeat("é", 30)}},
	})
	events, err := h.store.events(fixtureSession, path)
	if err != nil || len(events) != 1 {
		t.Fatalf("journal read: %v", err)
	}
	args := argumentObject(events[0].Content.Payload(nil, journalFields)["args"])
	command, _ := args["CommandLine"].(string)
	if !strings.Contains(command, "[REDACTED]") || strings.Contains(command, "synthetic") {
		t.Fatal("token was clipped before it was redacted")
	}
	text, _ := args["Text"].(string)
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) != 19 {
		t.Fatal("journal clipped multibyte text incorrectly")
	}
}

func TestChangedPolicySuppressesPriorJournalContent(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, map[string]any{"captureContent": "full"})
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeSteps(t, path, baseUser("Observe one tool."),
		basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": "run_command"}}}),
		map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE"},
		basePlanner(3, "DONE", nil),
	)
	h.hook(t, path, preToolUse, 200, map[string]any{
		"stepIdx": 2, "toolCall": map[string]any{"id": "fixture-tool", "name": "run_command",
			"args": map[string]any{"CommandLine": "fixture-prior-content"}},
	})
	id := h.stop(t, path, 1000, "NO_TOOL_CALL")
	configPath := filepath.Join(h.config.root, "gtrace.json")
	body, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	raw["captureContent"] = "none"
	writeJSONFixture(t, configPath, raw)
	cfg, err := ResolveConfig(h.options)
	if err != nil {
		t.Fatal(err)
	}
	if err := processJob(h.store, cfg, id, RunOptions{SkipWait: true}); err != nil && !errors.Is(err, errPending) {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 || bytes.Contains(wire[0].body, []byte("fixture-prior-content")) {
		t.Fatal("past journal content bypassed the current privacy policy")
	}
}

func TestRequiredCredentialMaskingSurvivesPolicyOverrides(t *testing.T) {
	h := newHarness(t, "", map[string]any{"captureContent": "full", "maxChars": 64})
	writeFixture(t, filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json"), []byte(`{
		"privacy":{"agents":{"antigravity":{"rules":[
			{"id":"credential-key","enabled":false},
			{"id":"credential-bearer","enabled":false},
			{"id":"keep-command","fieldPath":"gen_ai.tool.call.arguments.CommandLine","action":"keep"}
		]}}}
	}`))
	path := useFixture(t, "single-turn", "antigravity")
	h.hook(t, path, preToolUse, 200, map[string]any{
		"stepIdx": 2, "toolCall": map[string]any{"id": "fixture-tool", "name": "run_command", "args": map[string]any{
			"CommandLine": "GOOGLE_API_KEY=fixture-environment-secret Bearer\u00a0fixture-unicode-secret",
			"X-Token":     "fixture-structured-secret",
		}},
	})
	journal, err := os.ReadFile(h.store.journalPath(fixtureSession))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(journal, []byte("[REDACTED]")) {
		t.Fatal("journal did not record credential masks")
	}
	for _, secret := range []string{"fixture-environment-secret", "fixture-unicode-secret", "fixture-structured-secret"} {
		if bytes.Contains(journal, []byte(secret)) {
			t.Fatal("a policy override exposed a fixture credential")
		}
	}
}
