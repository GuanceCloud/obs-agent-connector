package receiver

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func requestFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, e := os.ReadFile(filepath.Join("testdata", "interaction", name+".json"))
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func requestAttr(s map[string]any, key string) any {
	for _, v := range s["attributes"].([]any) {
		a := v.(map[string]any)
		if a["key"] == key {
			m := a["value"].(map[string]any)
			if v, ok := m["stringValue"]; ok {
				return v
			}
			if v, ok := m["intValue"]; ok {
				n, _ := strconv.ParseInt(v.(string), 10, 64)
				return n
			}
		}
	}
	return nil
}
func requestSetAttr(s map[string]any, key, value string) {
	for _, v := range s["attributes"].([]any) {
		a := v.(map[string]any)
		if a["key"] == key {
			a["value"] = map[string]any{"stringValue": value}
			return
		}
	}
	addProcessorAttr(s, key, value)
}
func requestSubset(t *testing.T, body []byte, predicate func(map[string]any) bool) []byte {
	t.Helper()
	packet, spans := processorJSON(t, body)
	var selected []any
	for _, v := range spans {
		if predicate(v.(map[string]any)) {
			selected = append(selected, v)
		}
	}
	packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = selected
	return encoded(packet)
}
