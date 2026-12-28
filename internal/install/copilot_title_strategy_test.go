package install

import (
	"bytes"
	"encoding/json"
	"testing"
)

func titleStrategyValues(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	_, values, _, _, err := copilotJSONC(body)
	if err != nil {
		t.Fatal(err)
	}
	return values
}

func titleStrategyPrevious(entry copilotManagedSettings) copilotRegistration {
	return copilotRegistration{Target: "copilot-vscode", ActivationVersion: copilotScopedActivationVersion, Settings: []copilotManagedSettings{entry}}
}

func TestCopilotTitleDefaultInstallsOnceAndRestoresJSONC(t *testing.T) {
	original := []byte("{\n // keep editor preferences\n \"editor.fontSize\": 14,\n}\n")
	body := original
	previous := copilotRegistration{}
	var entry copilotManagedSettings
	for i := 0; i < 3; i++ {
		var err error
		entry, body, err = prepareCopilotScopedSettings("fixture", body, true, previous, "managed-runtime-shim")
		if err != nil {
			t.Fatal(err)
		}
		if string(titleStrategyValues(t, body)[copilotHarnessTitleKey]) != `"activeAgent"` || !entry.TitleStrategyHandled {
			t.Fatal("selected Harness did not receive its default title strategy")
		}
		if _, owned := entry.Keys[copilotHarnessTitleKey]; !owned {
			t.Fatal("connector-added title default did not retain uninstall ownership")
		}
		previous = titleStrategyPrevious(entry)
	}
	restored, remove, err := restoreCopilotSettings(body, entry)
	if err != nil || remove || !bytes.Equal(restored, original) {
		t.Fatalf("unmodified defaults did not restore the original JSONC: %s; %v", restored, err)
	}
}

func TestCopilotTitleDefaultPreservesExplicitChoices(t *testing.T) {
	for _, choice := range []string{`"utility"`, `"activeAgent"`, `"futureStrategy"`, `null`} {
		t.Run(choice, func(t *testing.T) {
			original := []byte("{\n // preserve explicit preference\n \"" + copilotHarnessTitleKey + "\": " + choice + ",\n \"editor.fontSize\": 18\n}\n")
			body := original
			previous := copilotRegistration{}
			var entry copilotManagedSettings
			for i := 0; i < 3; i++ {
				var err error
				entry, body, err = prepareCopilotScopedSettings("fixture", body, true, previous, "managed-runtime-shim")
				if err != nil {
					t.Fatal(err)
				}
				if string(titleStrategyValues(t, body)[copilotHarnessTitleKey]) != choice || !entry.TitleStrategyHandled {
					t.Fatal("explicit customer preference was replaced")
				}
				if _, owned := entry.Keys[copilotHarnessTitleKey]; owned {
					t.Fatal("preexisting title strategy became connector-owned")
				}
				previous = titleStrategyPrevious(entry)
			}
			restored, remove, err := restoreCopilotSettings(body, entry)
			if err != nil || remove || !bytes.Equal(restored, original) {
				t.Fatalf("removal did not retain the preexisting strategy and JSONC: %s; %v", restored, err)
			}
		})
	}
}

func TestCopilotTitleCustomerEditOrDeletionSurvivesReinstall(t *testing.T) {
	for _, name := range []string{"utility", "deleted"} {
		t.Run(name, func(t *testing.T) {
			entry, body, err := prepareCopilotScopedSettings("fixture", []byte(`{"editor.fontSize":14}`), true, copilotRegistration{}, "managed-runtime-shim")
			if err != nil {
				t.Fatal(err)
			}
			var title *json.RawMessage
			if name == "utility" {
				value := json.RawMessage(`"utility"`)
				title = &value
			}
			font := json.RawMessage(`22`)
			body, err = patchCopilotJSONC(body, map[string]*json.RawMessage{copilotHarnessTitleKey: title, "editor.fontSize": &font})
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				entry, body, err = prepareCopilotScopedSettings("fixture", body, true, titleStrategyPrevious(entry), "managed-runtime-shim")
				if err != nil {
					t.Fatal(err)
				}
				values := titleStrategyValues(t, body)
				if (name == "deleted" && values[copilotHarnessTitleKey] != nil) || (name == "utility" && string(values[copilotHarnessTitleKey]) != `"utility"`) || string(values["editor.fontSize"]) != "22" {
					t.Fatal("reinstall replaced a later customer change")
				}
				if _, owned := entry.Keys[copilotHarnessTitleKey]; owned || !entry.TitleStrategyHandled {
					t.Fatal("customer opt-out was not retained independently from managed keys")
				}
			}
			restored, _, err := restoreCopilotSettings(body, entry)
			if err != nil {
				t.Fatal(err)
			}
			values := titleStrategyValues(t, restored)
			if values[copilotHarnessRuntimeKey] != nil || string(values["editor.fontSize"]) != "22" || (name == "deleted" && values[copilotHarnessTitleKey] != nil) || (name == "utility" && string(values[copilotHarnessTitleKey]) != `"utility"`) {
				t.Fatal("removal changed a customer opt-out or unrelated preference")
			}
		})
	}
}

func TestCopilotTitleDefaultRequiresSelectedRuntimeAndRespectsCustomerOverride(t *testing.T) {
	original := []byte(`{"editor.fontSize":14}`)
	entry, body, err := prepareCopilotScopedSettings("fixture", original, true, copilotRegistration{}, "")
	if err != nil || len(entry.Keys) != 0 || !bytes.Equal(body, original) {
		t.Fatal("a CLI-only or unselected Harness received application preferences", err)
	}
	entry, body, err = prepareCopilotScopedSettings("fixture", original, true, copilotRegistration{}, "managed-runtime-shim")
	if err != nil {
		t.Fatal(err)
	}
	custom := json.RawMessage(`"customer-runtime"`)
	body, err = patchCopilotJSONC(body, map[string]*json.RawMessage{copilotHarnessRuntimeKey: &custom})
	if err != nil {
		t.Fatal(err)
	}
	entry, body, err = prepareCopilotScopedSettings("fixture", body, true, titleStrategyPrevious(entry), "managed-runtime-shim")
	if err != nil || len(entry.Keys) != 0 || string(titleStrategyValues(t, body)[copilotHarnessRuntimeKey]) != `"customer-runtime"` {
		t.Fatal("title-only ownership kept an overridden native runtime activated", err)
	}
}

func TestCopilotTitleStrategyIsolatedUpdateAndTogglePreserveOptOut(t *testing.T) {
	for _, name := range []string{"utility", "deleted"} {
		t.Run(name, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			o.Target = "copilot-vscode"
			r, err := InstallCopilot(o)
			if err != nil {
				t.Fatal(err)
			}
			path := o.VSCodeSettingsFiles[0]
			if string(titleStrategyValues(t, readCopilotTestFile(t, path))[copilotHarnessTitleKey]) != `"activeAgent"` {
				t.Fatal("isolated installation did not apply the new default")
			}
			var title *json.RawMessage
			if name == "utility" {
				value := json.RawMessage(`"utility"`)
				title = &value
			}
			changed, err := patchCopilotJSONC(readCopilotTestFile(t, path), map[string]*json.RawMessage{copilotHarnessTitleKey: title})
			if err != nil {
				t.Fatal(err)
			}
			writeCopilotTestFile(t, path, changed)
			for i := 0; i < 2; i++ {
				o.NoConfig = true
				if _, err := InstallCopilot(o); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(readCopilotTestFile(t, path), changed) {
					t.Fatal("normal update changed customer product settings")
				}
			}
			config, _, err := readJSONObjectIfExists(r.ConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, enabled := range []bool{false, true} {
				config["enabled"] = enabled
				if err := writeJSONAtomic(r.ConfigFile, config); err != nil {
					t.Fatal(err)
				}
				if err := ReconcileCopilotSettings(o.Home, o.Target, func(string, string) error { return nil }); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(readCopilotTestFile(t, path), changed) {
					t.Fatal("enable/disable changed the customer's title preference")
				}
			}
			o.NoConfig = false
			for i := 0; i < 2; i++ {
				if _, err := InstallCopilot(o); err != nil {
					t.Fatal(err)
				}
				values := titleStrategyValues(t, readCopilotTestFile(t, path))
				if (name == "utility" && string(values[copilotHarnessTitleKey]) != `"utility"`) || (name == "deleted" && values[copilotHarnessTitleKey] != nil) {
					t.Fatal("explicit reinstall reset a recorded customer opt-out")
				}
			}
			if _, err := RemoveAdapter(o.Target, o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
				t.Fatal(err)
			}
			values := titleStrategyValues(t, readCopilotTestFile(t, path))
			if values[copilotHarnessRuntimeKey] != nil || (name == "utility" && string(values[copilotHarnessTitleKey]) != `"utility"`) || (name == "deleted" && values[copilotHarnessTitleKey] != nil) {
				t.Fatal("isolated uninstall changed the customer title choice")
			}
		})
	}
}
