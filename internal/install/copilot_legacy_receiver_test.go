package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	shared "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

func TestCopilotInstallUsesOnlyPublicReceiverReference(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := readJSONObject(r.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	assertCopilotPublicReceiverReference(t, cfg, map[string]any{
		"configFile": o.SharedReceiverConfigFile,
		"caFile":     filepath.Join(filepath.Dir(o.SharedReceiverConfigFile), "tls", "ca.pem"),
		"endpoint":   "https://" + shared.DefaultListen + "/agents/copilot",
	})
}

func TestCopilotInstallAndUpdateMigrateRetiredReceiverWithoutChangingUploadSettings(t *testing.T) {
	for _, noConfig := range []bool{false, true} {
		mode := "install"
		if noConfig {
			mode = "update"
		}
		for _, withRetiredReceiver := range []bool{false, true} {
			shape := "alias-only"
			if withRetiredReceiver {
				shape = "alias-and-retired-receiver"
			}
			t.Run(mode+"/"+shape, func(t *testing.T) {
				o := sharedCopilotTestOptions(t)
				r, err := InstallCopilot(o)
				if err != nil {
					t.Fatal(err)
				}
				before, reference := seedCopilotRetiredReceiverConfig(t, r.ConfigFile, withRetiredReceiver)
				foreign := filepath.Join(o.Home, ".obs-agent-connector", "another-agent", "gtrace.json")
				foreignBody := []byte("{\n  \"enabled\": true,\n  \"receiver\": {\"customer\": \"keep\"},\n  \"headers\": {\"X-Token\": \"foreign-fixture-token\"}\n}\n")
				writeCopilotTestFile(t, foreign, foreignBody)
				if err := shared.SetConsumer(o.SharedReceiverConfigFile, "another-agent", foreign, true); err != nil {
					t.Fatal(err)
				}
				if err := shared.SetConsumer(o.SharedReceiverConfigFile, "copilot", r.ConfigFile, true); err != nil {
					t.Fatal(err)
				}
				commonBefore, err := shared.LoadConfig(o.SharedReceiverConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				unchangedFiles := map[string][]byte{foreign: foreignBody}
				for _, path := range []string{commonBefore.TLSCertFile, commonBefore.TLSKeyFile,
					filepath.Join(filepath.Dir(commonBefore.TLSCertFile), "ca.pem"),
					filepath.Join(filepath.Dir(commonBefore.TLSCertFile), "ca-key.pem")} {
					unchangedFiles[path] = readCopilotTestFile(t, path)
				}

				o.NoConfig = noConfig
				o.Endpoint, o.XToken, o.CaptureContent = "", "", ""
				if noConfig {
					// Runtime upload overrides remain ignored during update.
					o.Endpoint, o.XToken, o.CaptureContent = "https://ignored.invalid", "ignored-token", "none"
				}
				if _, err := InstallCopilot(o); err != nil {
					t.Fatal(err)
				}
				after, err := readJSONObject(r.ConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				assertCopilotPublicReceiverReference(t, after, reference)
				delete(before, "receiver")
				delete(before, "sharedReceiver")
				delete(after, "receiver")
				if !reflect.DeepEqual(before, after) {
					t.Fatal("receiver migration changed upload, privacy, identity, or unknown settings")
				}
				commonAfter, err := shared.LoadConfig(o.SharedReceiverConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				oldConsumer, newConsumer := commonBefore.Consumers["copilot"], commonAfter.Consumers["copilot"]
				oldConsumer.Revision = newConsumer.Revision
				commonBefore.Consumers["copilot"] = oldConsumer
				if !reflect.DeepEqual(commonBefore, commonAfter) {
					t.Fatal("receiver migration changed common ingress or another consumer")
				}
				for path, body := range unchangedFiles {
					if !bytes.Equal(body, readCopilotTestFile(t, path)) {
						t.Fatal("receiver migration changed another Agent or common TLS material")
					}
				}

				// Once canonical, subsequent updates must not rewrite the config.
				canonical := readCopilotTestFile(t, r.ConfigFile)
				info, err := os.Stat(r.ConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				o.NoConfig = true
				if _, err := InstallCopilot(o); err != nil {
					t.Fatal(err)
				}
				nextInfo, err := os.Stat(r.ConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(canonical, readCopilotTestFile(t, r.ConfigFile)) || !os.SameFile(info, nextInfo) || !info.ModTime().Equal(nextInfo.ModTime()) {
					t.Fatal("a canonical configuration was rewritten by an idempotent update")
				}
			})
		}
	}
}

func TestCopilotReceiverMigrationFailureRestoresOriginalConfig(t *testing.T) {
	for _, noConfig := range []bool{false, true} {
		name := "install"
		if noConfig {
			name = "update"
		}
		t.Run(name, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			r, err := InstallCopilot(o)
			if err != nil {
				t.Fatal(err)
			}
			_, reference := seedCopilotRetiredReceiverConfig(t, r.ConfigFile, true)
			original := readCopilotTestFile(t, r.ConfigFile)
			if err := shared.SetConsumer(o.SharedReceiverConfigFile, "copilot", r.ConfigFile, true); err != nil {
				t.Fatal(err)
			}
			commonBefore, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("simulated shared service startup failure")
			o.NoConfig = noConfig
			o.Endpoint, o.XToken, o.CaptureContent = "", "", ""
			o.StartSharedReceiver = func(string, string) error {
				cfg, err := readJSONObject(r.ConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				assertCopilotPublicReceiverReference(t, cfg, reference)
				return failure
			}
			if _, err := InstallCopilot(o); !errors.Is(err, failure) {
				t.Fatal("service failure was not returned", err)
			}
			if !bytes.Equal(original, readCopilotTestFile(t, r.ConfigFile)) {
				t.Fatal("failed migration did not restore the original config bytes")
			}
			commonAfter, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(commonBefore, commonAfter) {
				t.Fatal("failed migration did not restore the common receiver demand")
			}
		})
	}
}

func TestCopilotCanonicalReceiverWinsOverObsoleteAlias(t *testing.T) {
	for _, noConfig := range []bool{false, true} {
		name := "install"
		if noConfig {
			name = "update"
		}
		t.Run(name, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			r, err := InstallCopilot(o)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := readJSONObject(r.ConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			reference := objectValue(cfg["receiver"])
			cfg["sharedReceiver"] = map[string]any{
				"configFile": filepath.Join(o.Home, "retired-receiver", "config.json"),
				"caFile":     filepath.Join(o.Home, "retired-receiver", "ca.pem"),
				"endpoint":   "http://127.0.0.1:52221/agents/copilot",
			}
			if err := writeJSONAtomic(r.ConfigFile, cfg); err != nil {
				t.Fatal(err)
			}
			o.NoConfig = noConfig
			o.SharedReceiverConfigFile = ""
			o.Endpoint, o.XToken, o.CaptureContent = "", "", ""
			if _, err := InstallCopilot(o); err != nil {
				t.Fatal("obsolete alias overrode the current public receiver", err)
			}
			after, err := readJSONObject(r.ConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			assertCopilotPublicReceiverReference(t, after, reference)
		})
	}
}

func TestCopilotReceiverReconcileAndSyncMigrateAliasAfterPortChange(t *testing.T) {
	for _, operation := range []string{"reconcile", "sync"} {
		for _, enabled := range []bool{false, true} {
			state := "disabled"
			if enabled {
				state = "enabled"
			}
			t.Run(operation+"/"+state, func(t *testing.T) {
				o := sharedCopilotTestOptions(t)
				r, err := InstallCopilot(o)
				if err != nil {
					t.Fatal(err)
				}
				before, reference := seedCopilotRetiredReceiverConfig(t, r.ConfigFile, true)
				before["enabled"] = enabled
				if err := writeJSONAtomic(r.ConfigFile, before); err != nil {
					t.Fatal(err)
				}
				registration, err := readCopilotRegistration(o.Home)
				if err != nil {
					t.Fatal(err)
				}
				const changedToken = "replacement-shared-ingress-fixture-token"
				if err := shared.UpdateConfig(o.SharedReceiverConfigFile, func(cfg *shared.Config) error {
					cfg.Listen = "127.0.0.1:24322"
					cfg.AuthToken = changedToken
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				calls := 0
				if operation == "reconcile" {
					err = reconcileCopilotShared(o.Home, registration, func(path, executable string) error {
						calls++
						if path != o.SharedReceiverConfigFile || executable != o.DestinationExecutable {
							t.Fatal("reconciliation escaped the isolated shared service")
						}
						return nil
					})
				} else {
					err = SyncCopilotSharedReceiver(o.Home, r.ConfigFile, o.SharedReceiverConfigFile)
				}
				if err != nil {
					t.Fatal(err)
				}
				if operation == "reconcile" && calls != 1 {
					t.Fatal("reconciliation did not use the supplied service callback")
				}
				reference["endpoint"] = "https://127.0.0.1:24322/agents/copilot"
				after, err := readJSONObject(r.ConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				assertCopilotPublicReceiverReference(t, after, reference)
				delete(before, "receiver")
				delete(before, "sharedReceiver")
				delete(after, "receiver")
				if !reflect.DeepEqual(before, after) {
					t.Fatal("ingress synchronization changed upload, privacy, or unknown settings")
				}
				current, err := shared.LoadConfig(o.SharedReceiverConfigFile)
				if err != nil {
					t.Fatal(err)
				}
				if current.Consumers["copilot"].Enabled != enabled {
					t.Fatal("ingress synchronization changed the configured enabled state")
				}
				ac, err := activation.Load(registration.ActivationFile)
				if err != nil {
					t.Fatal(err)
				}
				wantEnabled := "false"
				if enabled {
					wantEnabled = "true"
				}
				if ac.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] != reference["endpoint"] || ac.Environment["OTEL_EXPORTER_OTLP_CERTIFICATE"] != reference["caFile"] || ac.Environment["COPILOT_OTEL_ENABLED"] != wantEnabled || !strings.Contains(ac.Environment["OTEL_EXPORTER_OTLP_HEADERS"], changedToken) {
					t.Fatal("scoped activation retained retired ingress after synchronization")
				}
			})
		}
	}
}

func seedCopilotRetiredReceiverConfig(t *testing.T, path string, withRetired bool) (map[string]any, map[string]any) {
	t.Helper()
	cfg, err := readJSONObject(path)
	if err != nil {
		t.Fatal(err)
	}
	reference := objectValue(cfg["sharedReceiver"])
	if reference["configFile"] == nil {
		reference = objectValue(cfg["receiver"])
	}
	delete(cfg, "receiver")
	cfg["sharedReceiver"] = reference
	if withRetired {
		cfg["receiver"] = map[string]any{"enabled": false, "listen": "127.0.0.1:52221", "endpoint": "http://127.0.0.1:52221", "token": "retired-fixture-token"}
	}
	cfg["endpoint"] = "https://customer-upload.invalid"
	cfg["headers"] = map[string]any{"X-Token": "customer-fixture-token", "To-Headless": "true", "X-Customer": "keep"}
	cfg["tracePath"], cfg["metricsPath"] = "custom/traces", "custom/metrics"
	cfg["resourceAttributes"] = map[string]any{"agent_id": "customer-agent", "agent_name": "customer-name", "env": "test"}
	cfg["captureContent"], cfg["max_chars"], cfg["timeoutMs"], cfg["debug"] = "full", 12345, 17000, true
	cfg["privacy"] = map[string]any{"categories": map[string]any{"attachments": false}}
	cfg["future"] = map[string]any{"receiver": map[string]any{"customer": "keep"}, "values": []any{"preserve", true, 123}}
	body, err := json.MarshalIndent(cfg, "", "\t")
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, path, append(body, '\n'))
	cfg, err = readJSONObject(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, reference
}

func assertCopilotPublicReceiverReference(t *testing.T, cfg, reference map[string]any) {
	t.Helper()
	if _, exists := cfg["sharedReceiver"]; exists {
		t.Fatal("configuration retained the retired sharedReceiver alias")
	}
	if !reflect.DeepEqual(objectValue(cfg["receiver"]), reference) {
		t.Fatal("configuration did not keep only the public receiver reference")
	}
}
