package native

import (
	"encoding/json"
	"strconv"
)

// The shared model uses zero for unknown usage. Keep a producer's explicit zero
// separately, without turning absent or malformed usage into a measured value.
func preserveKnownZeroUsage(source, attributes map[string]any) {
	for _, field := range []string{
		"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens",
		"gen_ai.usage.cache_read.input_tokens", "gen_ai.usage.cache_write.input_tokens",
		"gen_ai.usage.reasoning.output_tokens",
	} {
		value, exists := source[field]
		if !exists || value == nil {
			continue
		}
		var number float64
		var err error
		switch value := value.(type) {
		case int:
			number = float64(value)
		case int64:
			number = float64(value)
		case float64:
			number = value
		case json.Number:
			number, err = value.Float64()
		case string:
			number, err = strconv.ParseFloat(value, 64)
		default:
			continue
		}
		if err == nil && number == 0 {
			if field == "gen_ai.usage.cache_write.input_tokens" {
				field = "gen_ai.usage.cache_creation.input_tokens"
			}
			attributes[field] = int64(0)
		}
	}
}
