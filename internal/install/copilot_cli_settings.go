package install

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// prepareCopilotCLISettings owns only the personal telemetry.captureContent
// setting. Fine-grained capture controls, authentication and other settings
// remain the user's responsibility and are never replaced as a whole object.
func prepareCopilotCLISettings(path string, body []byte, exists bool, previous *copilotManagedSettings, capture bool) (copilotManagedSettings, []byte, error) {
	baseline := body
	if previous != nil && previous.Path == path {
		var remove bool
		var err error
		baseline, remove, err = restoreCopilotCLISettings(body, *previous)
		if err != nil {
			return copilotManagedSettings{}, nil, err
		}
		exists = exists && !remove
	}
	_, originalValues, _, err := copilotCLITelemetry(baseline)
	if err != nil {
		return copilotManagedSettings{}, nil, err
	}
	telemetry, beforeValues, _, err := copilotCLITelemetry(body)
	if err != nil {
		return copilotManagedSettings{}, nil, err
	}
	captureJSON, _ := json.Marshal(capture)
	value := json.RawMessage(captureJSON)
	entry := copilotManagedSettings{
		Path: path, Original: baseline, OriginalExists: exists,
		Keys: map[string]copilotSettingValue{
			"captureContent": {Previous: originalValues["captureContent"], Installed: value, Before: beforeValues["captureContent"]},
		},
	}
	nextTelemetry, err := patchCopilotJSONC(telemetry, map[string]*json.RawMessage{"captureContent": &value})
	if err != nil {
		return copilotManagedSettings{}, nil, err
	}
	telemetryValue := json.RawMessage(nextTelemetry)
	next, err := patchCopilotJSONC(body, map[string]*json.RawMessage{"telemetry": &telemetryValue})
	entry.Installed = next
	return entry, next, err
}

// restoreCopilotCLISettings restores only a still-owned captureContent value.
// In particular, later edits to another telemetry property do not prevent the
// connector from removing its own setting or cause those edits to be lost.
func restoreCopilotCLISettings(body []byte, entry copilotManagedSettings) ([]byte, bool, error) {
	if bytes.Equal(body, entry.Installed) {
		return entry.Original, !entry.OriginalExists, nil
	}
	telemetry, values, present, err := copilotCLITelemetry(body)
	if err != nil {
		return nil, false, err
	}
	managed, owned := entry.Keys["captureContent"]
	if !present || !owned || !copilotOwnsSetting(values["captureContent"], managed) {
		return body, false, nil
	}
	_, _, originallyPresent, err := copilotCLITelemetry(entry.Original)
	if err != nil {
		return nil, false, err
	}
	var replacement *json.RawMessage
	if len(managed.Previous) > 0 {
		value := managed.Previous
		replacement = &value
	}
	nextTelemetry, err := patchCopilotJSONC(telemetry, map[string]*json.RawMessage{"captureContent": replacement})
	if err != nil {
		return nil, false, err
	}
	_, nextValues, _, _, err := copilotJSONC(nextTelemetry)
	if err != nil {
		return nil, false, err
	}
	telemetryValue := json.RawMessage(nextTelemetry)
	rootReplacement := &telemetryValue
	if !originallyPresent && len(nextValues) == 0 {
		installedTelemetry, _, _, installedErr := copilotCLITelemetry(entry.Installed)
		if installedErr != nil {
			return nil, false, installedErr
		}
		// Leave a subsequently edited empty object in place, including comments
		// the user added inside it. Otherwise remove the created container too.
		if bytes.Equal(telemetry, installedTelemetry) {
			rootReplacement = nil
		}
	}
	next, err := patchCopilotJSONC(body, map[string]*json.RawMessage{"telemetry": rootReplacement})
	return next, false, err
}

// Keep the original telemetry slice instead of the decoded RawMessage so its
// nested JSONC comments and formatting survive a one-property patch.
func copilotCLITelemetry(body []byte) ([]byte, map[string]json.RawMessage, bool, error) {
	original, _, fields, _, err := copilotJSONC(body)
	if err != nil {
		return nil, nil, false, err
	}
	for _, field := range fields {
		if field.key != "telemetry" {
			continue
		}
		telemetry := original[field.start:field.end]
		_, values, _, _, err := copilotJSONC(telemetry)
		if err != nil {
			return nil, nil, false, fmt.Errorf("telemetry must be a JSON object: %w", err)
		}
		return telemetry, values, true, nil
	}
	return []byte("{}"), map[string]json.RawMessage{}, false, nil
}
