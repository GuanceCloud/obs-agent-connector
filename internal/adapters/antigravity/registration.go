package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

const ManagedHookName = "obs-agent-connector"

func HooksPath(home string) string {
	return filepath.Join(home, ".gemini", "config", "hooks.json")
}

// ReadHookSettings preserves the JSON values of unrelated named hooks.
func ReadHookSettings(path string) (map[string]json.RawMessage, error) {
	body, err := readRegularFile(path, 4<<20)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]json.RawMessage), nil
	}
	if err != nil {
		return nil, err
	}
	body = bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\uFEFF")))
	if len(body) == 0 {
		return make(map[string]json.RawMessage), nil
	}
	var hooks map[string]json.RawMessage
	if json.Unmarshal(body, &hooks) != nil || hooks == nil {
		return nil, errors.New("Antigravity hooks.json must contain a JSON object")
	}
	return hooks, nil
}
