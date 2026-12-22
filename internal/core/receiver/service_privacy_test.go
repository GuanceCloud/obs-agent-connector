package receiver

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUserServiceRetainsSelectedConnectorPrivacyConfig(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, _ := testUserService(t, platform)
			selected := filepath.Join(s.homeDir, "privacy & settings", "selected connector.json")
			t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", selected)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, err := s.paths()
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(p.definition)
			if err != nil {
				t.Fatal(err)
			}
			if platform == "linux" {
				if !strings.Contains(string(body), `--connector-config "`+selected+`"`) {
					t.Fatal("systemd unit did not preserve the selected privacy source")
				}
			} else {
				// Inspect decoded XML text so ampersands/spaces must survive
				// both the launchd and Task Scheduler serialization layers.
				decoded := decodedServiceDefinition(t, platform, body)
				// The bytes have already been transcoded to UTF-8 for Go's XML reader.
				decoded = strings.Replace(decoded, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
				decoder := xml.NewDecoder(strings.NewReader(decoded))
				var text strings.Builder
				for {
					token, err := decoder.Token()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					if chars, ok := token.(xml.CharData); ok {
						text.Write(chars)
					}
				}
				if !strings.Contains(text.String(), "--connector-config") || !strings.Contains(text.String(), selected) {
					t.Fatal("service XML did not preserve the selected privacy source")
				}
			}
			var owner serviceDefinition
			body, err = os.ReadFile(p.owner)
			if err != nil || json.Unmarshal(body, &owner) != nil || owner.ConnectorConfig != selected {
				t.Fatal("service ownership did not retain the privacy configuration")
			}
			// Upgrade/reconcile can run from a terminal with a different policy
			// source. It must not silently change the installed service's policy.
			t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(t.TempDir(), "different.json"))
			if err := s.Stop(); err != nil {
				t.Fatal(err)
			}
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			resumed, err := s.paths()
			if err != nil || resumed.connectorConfig != selected {
				t.Fatal("restart changed the receiver privacy source")
			}
		})
	}
}

func TestUserServiceUsesDefaultConnectorPrivacyConfig(t *testing.T) {
	s, _ := testUserService(t, "darwin")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", "")
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(s.homeDir, ".obs-agent-connector", "config.json"); p.connectorConfig != want {
		t.Fatalf("privacy source = %q, want %q", p.connectorConfig, want)
	}
}
