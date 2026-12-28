package integration_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	claudeconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/config"
	claudehook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestClaudePrivacyOTLP(t *testing.T) {
	categories := map[string][]string{
		"userInput":          {"privacy-user-marker", phone},
		"assistantOutput":    {"privacy-assistant-marker", "privacy-final-marker", "privacy-api-error-marker"},
		"toolArguments":      {"privacy-command-marker", "privacy-arguments-marker", "privacy-skill-arguments-marker"},
		"toolResults":        {"privacy-result-marker", "privacy-skill-result-marker"},
		"systemInstructions": {"privacy-system-marker"},
		"attachments":        {"privacy-attachment-marker"},
	}
	for _, agent := range []string{"claude", "claude-desktop"} {
		t.Run(agent, func(t *testing.T) {
			for _, disabled := range []string{"", "userInput", "assistantOutput", "toolArguments", "toolResults", "systemInstructions", "attachments", "none", "invalid"} {
				name := disabled
				if name == "" {
					name = "default"
				}
				t.Run(name, func(t *testing.T) {
					mode, policy := "preview", ""
					switch disabled {
					case "none":
						mode = "none"
					case "invalid":
						policy = `{"privacy":{"defaults":{"rules":[{"id":"broken","pattern":"[","action":"drop"}]}}}`
					case "":
					default:
						body, err := json.Marshal(map[string]any{
							"privacy": map[string]any{
								"agents": map[string]any{
									agent: map[string]any{"categories": map[string]bool{disabled: false}},
								},
							},
						})
						if err != nil {
							t.Fatal(err)
						}
						policy = string(body)
					}
					got := runClaudePrivacy(t, agent, mode, policy, false)
					for category, markers := range categories {
						present := disabled != category && disabled != "none" && disabled != "invalid"
						// Tool results carry Claude's injected context and image blocks.
						if disabled == "toolResults" && (category == "systemInstructions" || category == "attachments") {
							present = false
						}
						for _, marker := range markers {
							got.assertTraceMarker(t, marker, present)
						}
					}
					if disabled == "toolArguments" || disabled == "none" || disabled == "invalid" {
						got.assertTraceMarker(t, "fixture-weather", false)
					}
					got.assertTraceMarker(t, credential, false)
					if disabled == "none" || disabled == "invalid" {
						got.assertTraceMarker(t, findingsKey, false)
					}
				})
			}
			t.Run("redaction", func(t *testing.T) {
				runClaudePrivacy(t, agent, "full", redactionPolicy, false).assertRedacted(t)
			})
		})
	}
	t.Run("desktop-override-on-code-hook", func(t *testing.T) {
		policy := `{"privacy":{"agents":{"claude-desktop":{"categories":{"assistantOutput":false}}}}}`
		got := runClaudePrivacy(t, "claude", "preview", policy, true)
		got.assertTraceMarker(t, "privacy-assistant-marker", false)
		got.assertTraceMarker(t, "privacy-result-marker", true)
	})
}

func runClaudePrivacy(t *testing.T, agent, mode, policy string, detectDesktop bool) upload {
	t.Helper()
	profile := t.TempDir()
	t.Setenv("HOME", profile)
	t.Setenv("USERPROFILE", profile)
	connectorConfig := filepath.Join(profile, "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", connectorConfig)
	if policy != "" {
		writeFile(t, connectorConfig, []byte(policy))
	}

	endpoint, requests := startReceiver(t, false, nil)
	runtimeConfig := agentfiles.ConfigPath(profile, agent)
	if err := os.MkdirAll(filepath.Dir(runtimeConfig), 0700); err != nil {
		t.Fatal(err)
	}
	writeRuntimeConfig(t, runtimeConfig, endpoint, mode)
	isDesktop := agent == "claude-desktop"
	cfg := claudeconfig.Resolve(claudeconfig.ResolveOptions{Home: profile, Cwd: profile, Desktop: isDesktop, Env: map[string]string{}})
	transcript := filepath.Join(profile, "claude.jsonl")
	writeFile(t, transcript, fixture(t, "privacy-claude.jsonl"))
	options := claudehook.RunOptions{
		Config:   &cfg,
		SkipWait: true,
		Desktop:  isDesktop,
		Payload: map[string]any{
			"session_id": "privacy-fixture-session", "transcript_path": transcript,
			"hook_event_name": "Stop", "cwd": profile,
		},
	}
	if isDesktop || detectDesktop {
		options.Entrypoint = "claude-desktop"
	}
	if err := claudehook.RunWithOptions(options); err != nil {
		t.Fatal(err)
	}
	got := decodeUpload(t, requests())
	wantRuntime := agent
	if detectDesktop {
		wantRuntime = "claude-desktop"
	}
	for key, want := range map[string]string{
		"agent_runtime": wantRuntime, "username": "fixture-user", "user.email": "fixture-user@example.invalid",
	} {
		if value := attribute(got.resource, key).StringValue; value == nil || *value != want {
			t.Errorf("resource field %s was omitted or changed", key)
		}
	}
	log, err := os.ReadFile(cfg.HookLogFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"privacy-assistant-marker", "privacy-command-marker", "privacy-result-marker", credential} {
		if bytes.Contains(log, []byte(marker)) {
			t.Errorf("content leaked into the hook log: %s", marker)
		}
	}
	return got
}

func TestClaudeAttachmentCategory(t *testing.T) {
	for _, agent := range []string{"claude", "claude-desktop"} {
		got := runClaudePrivacy(t, agent, "full", `{"privacy":{"defaults":{"rules":[{"id":"image","category":"attachments","pattern":"privacy-[a-z]+-marker","action":"mask"}]}}}`, false)
		got.assertTraceMarker(t, "privacy-attachment-marker", false)
		got.assertTraceMarker(t, "privacy-result-marker", true)
	}
}
