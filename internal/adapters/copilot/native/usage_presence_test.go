package native

import (
	"encoding/json"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func TestNativeSuppliedZeroUsageIsDistinctFromUnknown(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, tc := range []struct {
			name  string
			value any
			known bool
		}{
			{"integer_zero", int64(0), true}, {"json_zero", json.Number("0"), true},
			{"float_zero", float64(0), true}, {"string_zero", "0", true},
			{"missing", nil, false}, {"invalid", "unknown", false},
			{"boolean", false, false}, {"negative", int64(-1), false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				root := record(rootID, "", "invoke_agent", 100, 800)
				call := record(chatID, rootID, "chat", 200, 400)
				call.Attributes["gen_ai.usage.cache_write.input_tokens"] = int64(0)
				if tc.value != nil {
					call.Attributes["gen_ai.usage.input_tokens"] = tc.value
				}
				turns, err := BuildTurns([]Record{root, call}, Options{Target: name, CaptureContent: "full"})
				if err != nil || len(turns) != 1 {
					t.Fatal("actual invocation was lost", err)
				}
				spans := (semantic.Builder{}).Build(turns[0])
				if len(spans) != 2 {
					t.Fatal("native model call was lost")
				}
				value, present := spans[1].Attributes["gen_ai.usage.input_tokens"]
				if present != tc.known || (present && value != int64(0)) {
					t.Fatal("measured zero and unknown usage were confused", value, present)
				}
				if _, present := spans[1].Attributes["gen_ai.usage.output_tokens"]; present {
					t.Fatal("missing output usage was fabricated")
				}
				if value, present := spans[1].Attributes["gen_ai.usage.cache_creation.input_tokens"]; !present || value != int64(0) {
					t.Fatal("supplied zero cache-write usage lost its standard mapping")
				}
				for _, metric := range metrics.Build(spans) {
					if metric.Name == "gen_ai.client.token.usage" {
						t.Fatal("zero or unknown usage generated a positive Token sample")
					}
				}
			})
		}
	}
}
