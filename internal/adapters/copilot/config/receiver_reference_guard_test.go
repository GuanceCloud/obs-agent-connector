package config

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSharedReceiverReferenceDoesNotEnablePrivateReceiver(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"path", "/isolated/shared-receiver/config.json"},
		{"empty", ""},
		{"invalid", 42},
		{"null", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			receiver := map[string]any{
				"configFile": tc.value,
				"endpoint":   "https://127.0.0.1:14318/agents/copilot",
				"caFile":     filepath.Join(home, "receiver", "ca.pem"),
				// Mixed legacy fields must never revive the private receiver.
				"enabled": true, "listen": "127.0.0.1:52221", "token": "synthetic-retired-token",
			}
			body, err := json.Marshal(map[string]any{
				"enabled": true, "endpoint": "https://upload.example.invalid",
				"headers": map[string]any{"X-Token": "synthetic-upload-token"}, "receiver": receiver,
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg := Resolve(ResolveOptions{Home: home, Env: map[string]string{}, ConfigJSON: body})
			if !reflect.DeepEqual(cfg.Receiver, ReceiverConfig{}) {
				t.Fatal("shared reference enabled or populated the private receiver")
			}
			if !cfg.Enabled || cfg.Transport.Endpoint != "https://upload.example.invalid" || cfg.Transport.Headers["X-Token"] != "synthetic-upload-token" {
				t.Fatal("shared reference changed cloud upload settings")
			}
		})
	}
}

func TestLegacyReceiverWithoutSharedReferenceRemainsReadable(t *testing.T) {
	receiver := map[string]any{
		"enabled": true, "listen": "127.0.0.1:52221",
		"endpoint": "http://127.0.0.1:52221", "token": "synthetic-retired-token",
	}
	cfg := resolveReceiver(receiver, t.TempDir())
	if !cfg.Enabled || cfg.Listen != receiver["listen"] || cfg.Endpoint != receiver["endpoint"] || cfg.Token != receiver["token"] {
		t.Fatal("legacy private receiver configuration lost compatibility")
	}
}
