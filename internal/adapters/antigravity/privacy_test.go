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
	}{{"none", 0}, {"preview", 600}, {"full", 600}} {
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
				for _, span := range spans {
					if span.Name != "llm" {
						continue
					}
					for _, key := range []string{"gen_ai.input.messages", "gen_ai.output.messages", "input_preview", "output_preview", "gtrace.observation.input", "gtrace.observation.output"} {
						if stringAttr(span.Attributes, key) != "" {
							t.Fatalf("disabled capture emitted LLM %s", key)
						}
					}
				}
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

func TestLLMToolMessagesHonorToolPrivacy(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	writeFixture(t, filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json"), []byte(`{
		"privacy":{"agents":{"antigravity":{"categories":{"toolArguments":false,"toolResults":false}}}}
	}`))
	path := useFixture(t, "tool-turn", "antigravity")
	if err := processJob(h.store, h.config, h.stop(t, path, 3000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected traces and metrics, got %d requests", len(wire))
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 8 || stringAttr(spans[1].Attributes, "input_preview") == "" || stringAttr(spans[2].Attributes, "output_preview") == "" {
		t.Fatal("tool privacy suppressed unrelated user or assistant text")
	}
	if stringAttr(spans[1].Attributes, "gen_ai.output.messages") != "" || stringAttr(spans[2].Attributes, "gen_ai.input.messages") != "" ||
		bytes.Contains(wire[0].body, []byte("fixture-check")) || bytes.Contains(wire[0].body, []byte("Synthetic skill instructions.")) {
		t.Fatal("disabled tool content reached OTLP")
	}
}

func TestErrorOnlyToolDoesNotSupplyLLMInput(t *testing.T) {
	const (
		reason = "fixture-failure-detail"
		result = "fixture-actual-result"
		arg    = "fixture-path-argument"
	)
	for _, tc := range []struct {
		name, mode    string
		args, results bool
	}{
		{"preview", "preview", true, true},
		{"full", "full", true, true},
		{"no arguments", "preview", false, true},
		{"no results", "preview", true, false},
		{"no tool content", "preview", false, false},
		{"none", "none", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, map[string]any{"captureContent": tc.mode})
			if tc.mode != "none" {
				categories := map[string]bool{"toolArguments": tc.args, "toolResults": tc.results}
				writeJSONFixture(t, filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json"),
					map[string]any{"privacy": map[string]any{"defaults": map[string]any{"categories": categories}}})
			}
			request := func(id string) map[string]any {
				return map[string]any{"id": id, "name": "read_file", "args": map[string]any{"Path": arg + id}}
			}
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeSteps(t, path, baseUser("Check files."),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{request("a")}}),
				map[string]any{"step_index": 2, "type": "GENERIC", "status": "ERROR", "error": reason},
				basePlanner(3, "DONE", map[string]any{"content": "Trying again.", "tool_calls": []any{request("b"), request("c")}}),
				map[string]any{"step_index": 4, "type": "GENERIC", "status": "ERROR", "error": reason},
				map[string]any{"step_index": 5, "type": "GENERIC", "status": "DONE", "content": result},
				basePlanner(6, "DONE", map[string]any{"content": "Finished."}),
			)
			if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatalf("expected traces and metrics, got %d requests", len(wire))
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) != 8 || stringAttr(spans[0].Attributes, "status") != "ok" {
				t.Fatal("recovered tool failures changed the turn")
			}
			for marker, allowed := range map[string]bool{arg: tc.args, reason: tc.results, result: tc.results} {
				if bytes.Contains(wire[0].body, []byte(marker)) != allowed || bytes.Contains(wire[1].body, []byte(marker)) {
					t.Fatalf("unexpected tool content visibility for %s", marker)
				}
			}
			wantReason, wantInput := "", ""
			if tc.results {
				wantReason = reason
				wantInput = `[{"name":"read_file","parts":[{"id":"c","response":"fixture-actual-result","type":"tool_call_response"}],"role":"tool"}]`
			}
			for i, id := range []string{"a", "b"} {
				failed := spans[4+i]
				if failed.Name != "tool:read_file" || stringAttr(failed.Attributes, "gen_ai.tool.call.id") != id ||
					failed.Status.Code != 2 || stringAttr(failed.Attributes, "tool_result_status") != "error" ||
					stringAttr(failed.Attributes, "error.type") != "tool_error" || stringAttr(failed.Attributes, "gen_ai.tool.call.result") != "" {
					t.Fatalf("incorrect failure metadata for %s", id)
				}
				for _, key := range []string{"error.message", "reason", "output_preview", "gtrace.observation.output"} {
					if stringAttr(failed.Attributes, key) != wantReason {
						t.Errorf("unexpected failure detail in %s", key)
					}
				}
			}
			for _, key := range []string{"gen_ai.input.messages", "input_preview", "gtrace.observation.input"} {
				if stringAttr(spans[2].Attributes, key) != "" {
					t.Errorf("error-only batch fabricated %s", key)
				}
				if stringAttr(spans[3].Attributes, key) != wantInput {
					t.Errorf("mixed batch must supply only the captured result in %s", key)
				}
			}
			for _, key := range []string{"gen_ai.output.messages", "output_preview", "gtrace.observation.output"} {
				first := stringAttr(spans[1].Attributes, key)
				mixed := stringAttr(spans[2].Attributes, key)
				if strings.Contains(first, arg+"a") != tc.args || strings.Contains(mixed, "Trying again.") != (tc.mode != "none") ||
					strings.Contains(mixed, arg+"b") != tc.args || strings.Contains(mixed, arg+"c") != tc.args {
					t.Errorf("incorrect text or tool arguments in %s", key)
				}
			}
		})
	}
}

func TestExportedContentLimits(t *testing.T) {
	const secret = "fixture-output-header-credential"
	answer := "# Search summary and tool notes:\n" +
		strings.Repeat("The café's notes describe how to prepare the sample. ", 16) + "\nThe last detail remains visible."
	searchResult := "# Synthetic search results\n" +
		strings.Repeat("A café entry lists the sample and its source. ", 20) + "\nEnd of the search results."
	for _, test := range []struct {
		name, mode string
		maxChars   int
		redact     bool
	}{
		{"default preview preserves long output", "preview", 0, false},
		{"preview clips after redaction", "preview", 300, true},
		{"none suppresses content", "none", 0, true},
		{"full preserves output within the limit", "full", 1000, false},
		{"full respects the configured limit", "full", 600, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := map[string]any{"captureContent": test.mode}
			if test.maxChars > 0 {
				config["maxChars"] = test.maxChars
			}
			fixture := func(text string) (raw, want string) {
				raw, want = text, text
				if test.redact {
					// The raw credential crosses the 300-rune boundary. Its mask
					// leaves room for text after it only if redaction runs first.
					prefix := strings.Repeat("é", 264) + "\nX-Token"
					raw = prefix + ": " + secret + "\n" + text
					want = prefix + "=[REDACTED]\n" + text
				}
				if test.mode == "none" {
					return raw, ""
				}
				if test.maxChars > 0 {
					runes := []rune(want)
					want = string(runes[:min(len(runes), test.maxChars)])
				}
				return raw, want
			}
			rawAnswer, wantAnswer := fixture(answer)
			rawResult, wantResult := fixture(searchResult)

			r := newReceiver(t)
			h := newHarness(t, r.URL, config)
			if test.maxChars == 0 && h.config.MaxChars != 20_000 {
				t.Fatalf("default maxChars = %d, want 20000", h.config.MaxChars)
			}
			transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeSteps(t, transcript, baseUser("Summarize the search results."),
				basePlanner(1, "DONE", map[string]any{"tool_calls": []any{map[string]any{"name": "search_web"}}}),
				map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": rawResult},
				basePlanner(3, "DONE", map[string]any{"content": rawAnswer}),
			)
			if err := processJob(h.store, h.config, h.stop(t, transcript, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wires := r.snapshot()
			if len(wires) != 2 {
				t.Fatalf("expected two signals, got %d", len(wires))
			}
			if bytes.Contains(wires[0].body, []byte(secret)) {
				t.Fatal("fixture credential reached the trace export")
			}
			spans := traceRequest(t, wires[0]).ResourceSpans[0].ScopeSpans[0].Spans
			root := spanNamed(t, spans, "invoke_agent")
			wantLength := int64(utf8.RuneCountInString(rawAnswer))
			if test.mode == "none" {
				wantLength = -1
			}
			if got := intAttr(root.Attributes, "output_length"); got != wantLength {
				t.Errorf("output_length = %d, want %d", got, wantLength)
			}
			for _, output := range []struct{ name, text string }{
				{"invoke_agent", wantAnswer}, {"assistant", wantAnswer}, {"tool:search_web", wantResult},
			} {
				span := spanNamed(t, spans, output.name)
				wantPreview := strings.Join(strings.Fields(output.text), " ")
				for _, key := range []string{"output_preview", "gtrace.observation.output"} {
					if got := stringAttr(span.Attributes, key); got != wantPreview {
						t.Errorf("%s %s differs from expected %d-rune preview (got %d runes)", output.name, key,
							utf8.RuneCountInString(wantPreview), utf8.RuneCountInString(got))
					}
				}
				if output.name == "tool:search_web" {
					if got := stringAttr(span.Attributes, "gen_ai.tool.call.result"); got != output.text {
						t.Error("search result differs from expected exported text")
					}
					continue
				}

				messages := stringAttr(span.Attributes, "gen_ai.output.messages")
				if output.text == "" {
					if messages != "" {
						t.Errorf("%s exported output messages with capture disabled", output.name)
					}
					continue
				}
				var decoded []struct {
					Parts []struct{ Content string }
				}
				if err := json.Unmarshal([]byte(messages), &decoded); err != nil || len(decoded) != 1 || len(decoded[0].Parts) != 1 {
					t.Fatalf("%s has invalid output messages: %v", output.name, err)
				}
				if got := decoded[0].Parts[0].Content; got != output.text {
					t.Errorf("%s output message differs from expected exported text", output.name)
				}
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
