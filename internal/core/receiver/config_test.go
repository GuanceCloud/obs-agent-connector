package receiver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestConfigRejectsUnsafeListenersAndDestinations(t *testing.T) {
	base := DefaultConfig()
	base.Enabled = true
	base.Endpoint = "http://127.0.0.1:4318"
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"port zero", func(c *Config) { c.Listen = "127.0.0.1:0" }},
		{"invalid port", func(c *Config) { c.Listen = "127.0.0.1:65536" }},
		{"remote opt in", func(c *Config) { c.Listen = "0.0.0.0:14318" }},
		{"remote TLS", func(c *Config) {
			c.Listen = "0.0.0.0:14318"
			c.AllowRemote = true
			c.AuthToken = strings.Repeat("a", 32)
		}},
		{"remote auth", func(c *Config) {
			c.Listen = "[::]:14318"
			c.AllowRemote = true
			c.TLSCertFile = "cert"
			c.TLSKeyFile = "key"
		}},
		{"destination URL", func(c *Config) { c.Endpoint = "http://%" }},
		{"destination credentials", func(c *Config) { c.Endpoint = "http://user:secret@example.com" }},
		{"local loop", func(c *Config) { c.Endpoint = "http://localhost:14318" }},
		{"header injection", func(c *Config) { c.Headers = map[string]string{"X-Test": "ok\r\nsecret"} }},
		{"transport header", func(c *Config) { c.Headers = map[string]string{"Content-Encoding": "gzip"} }},
		{"inconsistent budget", func(c *Config) { c.MaxQueueBytes = 1 }},
		{"missing destination", func(c *Config) { c.Endpoint = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.change(&cfg)
			if cfg.Validate() == nil {
				t.Fatal("unsafe receiver configuration accepted")
			}
		})
	}
	base.Listen = "0.0.0.0:14318"
	base.AllowRemote = true
	base.AuthToken = strings.Repeat("a", 32)
	base.TLSCertFile = "cert.pem"
	base.TLSKeyFile = "key.pem"
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigRoundTripPreservesExtensionsAndProtectsSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receiver", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"enabled":false,"future":{"keep":true},"auth_token":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = true
	cfg.Endpoint = "https://example.invalid/otlp?tenant=one"
	if err = SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err = json.Unmarshal(body, &object); err != nil {
		t.Fatal(err)
	}
	var extension map[string]bool
	if err = json.Unmarshal(object["future"], &extension); err != nil || !extension["keep"] {
		t.Fatal("unknown configuration lost")
	}
	loaded, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.AuthToken != cfg.AuthToken || loaded.SignalEndpoint("logs") != "https://example.invalid/otlp/v1/logs?tenant=one" {
		t.Fatal("configuration was not preserved")
	}
	info, _ := os.Stat(path)
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatal("receiver secrets are readable by other users")
	}
}

func TestReceiverDefaultPathUsesCustomConnectorDirectory(t *testing.T) {
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(t.TempDir(), "custom", "connector.json"))
	path, err := DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(filepath.Dir(os.Getenv("OBS_AGENT_CONNECTOR_CONFIG")), "receiver", "config.json") {
		t.Fatal("custom connector config directory ignored")
	}
	if DefaultConfig().Listen != "127.0.0.1:14318" {
		t.Fatal("default receiver port changed")
	}
}
