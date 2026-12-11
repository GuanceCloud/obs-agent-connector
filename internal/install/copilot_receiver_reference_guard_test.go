package install

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCopilotSharedReferenceNeverPreparesPrivateReceiver(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"path", "/isolated/shared-receiver/config.json"},
		{"empty", ""},
		{"invalid", 42},
		{"null", nil},
	} {
		for _, configure := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/preserve", true: "/configure"}[configure], func(t *testing.T) {
				cfg := map[string]any{"receiver": map[string]any{
					"configFile": tc.value,
					"endpoint":   "https://127.0.0.1:14318/agents/copilot",
					// Invalid legacy values must not be validated or regenerated.
					"enabled": "retired", "listen": "retired-listener", "token": "synthetic-retired-token",
				}}
				body, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if copilotReceiverEnabled(cfg) {
					t.Fatal("shared reference enabled private receiver")
				}
				writes, err := prepareCopilotReceiver(t.TempDir(), cfg, configure)
				after, marshalErr := json.Marshal(cfg)
				if err != nil || marshalErr != nil || len(writes) != 0 || !bytes.Equal(body, after) {
					t.Fatal("shared reference prepared private TLS or changed configuration", err)
				}
			})
		}
	}
}

func TestCopilotLegacyReceiverWithoutReferenceKeepsValidation(t *testing.T) {
	cfg := map[string]any{"receiver": map[string]any{"enabled": true}}
	if !copilotReceiverEnabled(cfg) {
		t.Fatal("legacy enabled receiver was disabled")
	}
	if _, err := prepareCopilotReceiver(t.TempDir(), cfg, false); err == nil || !strings.Contains(err.Error(), "receiver.listen is missing") {
		t.Fatal("legacy private receiver validation was bypassed", err)
	}
}
