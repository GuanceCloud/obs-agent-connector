package install

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestCopilotCLISettingsPreserveNestedJSONCAndPrivacyControls(t *testing.T) {
	body := []byte(`{
  // Keep the user's editor preferences.
  "model": "preferred-model",
  "telemetry": {
    // Explicit capture classes take precedence over the broad switch.
    "capture": { "identity": false, "prompts": false, "responses": true, },
    "headersProvider": { "path": "custom-helper", "args": ["literal argument"] },
    "captureContent": false,
  },
}`)
	entry, next, err := prepareCopilotCLISettings("/settings.json", body, true, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, unchanged := range []string{
		"// Keep the user's editor preferences.",
		"// Explicit capture classes take precedence over the broad switch.",
		`"capture": { "identity": false, "prompts": false, "responses": true, }`,
		`"headersProvider": { "path": "custom-helper", "args": ["literal argument"] }`,
		`"model": "preferred-model"`,
	} {
		if !bytes.Contains(next, []byte(unchanged)) {
			t.Fatalf("unrelated content changed: %s", unchanged)
		}
	}
	assertCopilotCLICapture(t, next, "true")
	if len(entry.Keys) != 1 || !bytes.Equal(entry.Keys["captureContent"].Previous, []byte("false")) {
		t.Fatal("receipt owns unrelated settings or lost the original capture switch")
	}
	restored, remove, err := restoreCopilotCLISettings(next, entry)
	if err != nil || remove || !bytes.Equal(restored, body) {
		t.Fatalf("unchanged settings did not restore byte for byte: remove=%t err=%v", remove, err)
	}
}

func TestCopilotCLISettingsCreationReinstallAndCaptureDisabled(t *testing.T) {
	first, installed, err := prepareCopilotCLISettings("/settings.json", nil, false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	assertCopilotCLICapture(t, installed, "true")
	again, repeated, err := prepareCopilotCLISettings(first.Path, installed, true, &first, true)
	if err != nil || !bytes.Equal(installed, repeated) || again.OriginalExists || len(again.Original) != 0 {
		t.Fatalf("reinstall changed settings or restoration baseline: %v", err)
	}
	disabled, changed, err := prepareCopilotCLISettings(first.Path, repeated, true, &again, false)
	if err != nil {
		t.Fatal(err)
	}
	assertCopilotCLICapture(t, changed, "false")
	restored, remove, err := restoreCopilotCLISettings(changed, disabled)
	if err != nil || !remove || len(restored) != 0 {
		t.Fatalf("connector-created settings should be removed: remove=%t err=%v", remove, err)
	}
}

func TestCopilotCLISettingsReinstallPreservesUserFileCreationAndDeletion(t *testing.T) {
	first, _, err := prepareCopilotCLISettings("/settings.json", nil, false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	// A user may replace a connector-created file with an empty file.
	reinstalled, next, err := prepareCopilotCLISettings(first.Path, []byte{}, true, &first, true)
	if err != nil || !reinstalled.OriginalExists {
		t.Fatalf("reinstall lost the user's empty settings file: %v", err)
	}
	restored, remove, err := restoreCopilotCLISettings(next, reinstalled)
	if err != nil || remove || len(restored) != 0 {
		t.Fatalf("restore should leave the user's empty file: remove=%t err=%v", remove, err)
	}
	previous, _, err := prepareCopilotCLISettings(first.Path, []byte(`{"model":"deleted-by-user"}`), true, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	// Deleting an original file is also a user edit; do not restore that file
	// after a later reinstall.
	reinstalled, next, err = prepareCopilotCLISettings(previous.Path, nil, false, &previous, true)
	if err != nil || reinstalled.OriginalExists {
		t.Fatalf("reinstall retained a deleted file's ownership: %v", err)
	}
	_, remove, err = restoreCopilotCLISettings(next, reinstalled)
	if err != nil || !remove {
		t.Fatalf("restore should remove the recreated managed file: remove=%t err=%v", remove, err)
	}
}

func TestCopilotCLISettingsRestoreKeepsLaterNestedAndRootEdits(t *testing.T) {
	for _, original := range []string{`{"model":"keep"}`, `{"model":"keep","telemetry":{"captureContent":false}}`} {
		t.Run(original, func(t *testing.T) {
			entry, next, err := prepareCopilotCLISettings("/settings.json", []byte(original), true, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			telemetry, _, _, err := copilotCLITelemetry(next)
			if err != nil {
				t.Fatal(err)
			}
			provider := json.RawMessage(`{"path":"later-helper"}`)
			telemetry, err = patchCopilotJSONC(telemetry, map[string]*json.RawMessage{"headersProvider": &provider})
			if err != nil {
				t.Fatal(err)
			}
			telemetryValue, later := json.RawMessage(telemetry), json.RawMessage(`"later"`)
			next, err = patchCopilotJSONC(next, map[string]*json.RawMessage{"telemetry": &telemetryValue, "theme": &later})
			if err != nil {
				t.Fatal(err)
			}
			restored, remove, err := restoreCopilotCLISettings(next, entry)
			if err != nil || remove {
				t.Fatalf("restore after user edits: remove=%t err=%v", remove, err)
			}
			_, values, _, err := copilotCLITelemetry(restored)
			if err != nil || !copilotJSONEqual(values["headersProvider"], provider) {
				t.Fatal("restore lost a later telemetry edit")
			}
			_, root, _, _, err := copilotJSONC(restored)
			if err != nil || !copilotJSONEqual(root["theme"], later) {
				t.Fatal("restore lost a later root edit")
			}
			wantCapture := ""
			if bytes.Contains([]byte(original), []byte("captureContent")) {
				wantCapture = "false"
			}
			assertCopilotCLICapture(t, restored, wantCapture)
		})
	}
}

func TestCopilotCLISettingsRestoreKeepsUserCaptureAndComments(t *testing.T) {
	entry, next, err := prepareCopilotCLISettings("/settings.json", []byte(`{"model":"keep"}`), true, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Replace(next, []byte(`"captureContent": true`), []byte(`"captureContent": false`), 1)
	restored, remove, err := restoreCopilotCLISettings(edited, entry)
	if err != nil || remove || !bytes.Equal(restored, edited) {
		t.Fatal("restore overwrote the user's capture change")
	}
	edited = bytes.Replace(next, []byte(`"captureContent": true`), []byte("// Later user note.\n  \"captureContent\": true"), 1)
	restored, remove, err = restoreCopilotCLISettings(edited, entry)
	if err != nil || remove || !bytes.Contains(restored, []byte("// Later user note.")) {
		t.Fatal("restore lost a user comment in the created telemetry object")
	}
	assertCopilotCLICapture(t, restored, "")
}

func TestCopilotCLISettingsRestoreRemovesCreatedContainerAfterRootEdit(t *testing.T) {
	entry, next, err := prepareCopilotCLISettings("/settings.json", []byte(`{"model":"keep"}`), true, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	theme := json.RawMessage(`"later"`)
	next, err = patchCopilotJSONC(next, map[string]*json.RawMessage{"theme": &theme})
	if err != nil {
		t.Fatal(err)
	}
	restored, remove, err := restoreCopilotCLISettings(next, entry)
	if err != nil || remove {
		t.Fatal(err)
	}
	_, values, _, _, err := copilotJSONC(restored)
	if err != nil || len(values["telemetry"]) != 0 || !copilotJSONEqual(values["theme"], theme) {
		t.Fatal("restore left its created container or lost root edits")
	}
}

func TestCopilotCLISettingsRestoreAfterInterruptedUpdate(t *testing.T) {
	original := []byte(`{"telemetry":{"captureContent":false,"capture":{"identity":false}}}`)
	first, oldBody, err := prepareCopilotCLISettings("/settings.json", original, true, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	pending, _, err := prepareCopilotCLISettings(first.Path, oldBody, true, &first, false)
	if err != nil {
		t.Fatal(err)
	}
	// The receipt was saved, but the second settings write did not happen.
	restored, remove, err := restoreCopilotCLISettings(oldBody, pending)
	if err != nil || remove {
		t.Fatalf("interrupted update restoration: remove=%t err=%v", remove, err)
	}
	assertCopilotCLICapture(t, restored, "false")
	_, values, _, err := copilotCLITelemetry(restored)
	if err != nil || !copilotJSONEqual(values["capture"], json.RawMessage(`{"identity":false}`)) {
		t.Fatal("interrupted update changed privacy controls")
	}
}

func TestCopilotCLISettingsRejectMalformedDocuments(t *testing.T) {
	for _, body := range []string{
		`{"telemetry":`, `{"telemetry":null}`, `{"telemetry":true}`, `{"telemetry":[]}`,
		`{"telemetry":{"captureContent":true,"captureContent":false}}`,
		`{"telemetry":{},"telemetry":{}}`, `null`, `[]`,
	} {
		if _, _, err := prepareCopilotCLISettings("/settings.json", []byte(body), true, nil, true); err == nil {
			t.Fatalf("malformed settings accepted: %s", body)
		}
	}
}

func assertCopilotCLICapture(t *testing.T, body []byte, want string) {
	t.Helper()
	_, values, _, err := copilotCLITelemetry(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(values["captureContent"]) != want {
		t.Fatalf("captureContent=%s, want %s", values["captureContent"], want)
	}
}
