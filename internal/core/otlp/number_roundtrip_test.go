package otlp_test

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func TestJSONNumberAttributesRoundTrip(t *testing.T) {
	// Decode the same way as native tool JSON, including nested maps and arrays.
	decoder := json.NewDecoder(strings.NewReader(`{"max_length":1000,"limits":{"ratio":0.25,"large":9007199254740993},"items":[-1,1e3,"1000",true]}`))
	decoder.UseNumber()
	var arguments map[string]any
	if err := decoder.Decode(&arguments); err != nil {
		t.Fatal(err)
	}
	input := `[{"role":"user","content":"<user_xml>unchanged</user_xml>"}]`
	legacyJSON := `{"max_length":1000,"ratio":0.25}`
	attributes := map[string]any{
		"gen_ai.tool.call.arguments": arguments,
		"gen_ai.tool.call.result":    legacyJSON,
		"gen_ai.input.messages":      input,
		"gen_ai.usage.input_tokens":  int64(14203),
		"ordinary": map[string]any{
			"int": int(7), "int64": int64(-9), "float64": float64(0.5),
			"float32": float32(0.25), "whole_float": float64(8),
			"string": "1000", "bool": true, "bytes": []byte("kept"),
		},
	}
	want := map[string]any{
		"gen_ai.tool.call.arguments": map[string]any{
			"max_length": int64(1000),
			"limits":     map[string]any{"ratio": 0.25, "large": int64(9007199254740993)},
			"items":      []any{int64(-1), float64(1000), "1000", true},
		},
		"gen_ai.input.messages":     input,
		"gen_ai.tool.call.result":   legacyJSON,
		"gen_ai.usage.input_tokens": int64(14203),
		"ordinary": map[string]any{
			"int": int64(7), "int64": int64(-9), "float64": float64(0.5),
			"float32": float64(0.25), "whole_float": int64(8),
			"string": "1000", "bool": true, "bytes": []byte("kept"),
		},
	}
	for _, signal := range []string{"traces", "metrics"} {
		t.Run(signal, func(t *testing.T) {
			got := attributeValues(roundTripAttributes(t, signal, attributes))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("typed attributes changed during protobuf round trip:\ngot: %#v\nwant: %#v", got, want)
			}
		})
	}
	if arguments["max_length"] != json.Number("1000") || attributes["gen_ai.input.messages"] != input {
		t.Fatal("conversion mutated the source arguments or model input")
	}
}

func TestJSONNumberBoundariesRoundTrip(t *testing.T) {
	cases := []struct {
		literal string
		want    any
	}{
		{"0", int64(0)}, {"-42", int64(-42)},
		{"9223372036854775807", int64(9223372036854775807)},
		{"-9223372036854775808", int64(-9223372036854775808)},
		{"9223372036854775808", "9223372036854775808"},
		{"-9223372036854775809", "-9223372036854775809"},
		{"0.0", float64(0)}, {"0e-4000", float64(0)},
		{"1.0", float64(1)}, {"1e3", float64(1000)}, {"-2.5e-2", -0.025},
		{"5e-324", float64(5e-324)}, {"1e-324", "1e-324"},
		{"1e309", "1e309"}, {"1e-4000", "1e-4000"},
		{"NaN", "NaN"}, {"+Inf", "+Inf"}, {"invalid", "invalid"},
		{"01", "01"}, {"+1", "+1"}, {"0x1p2", "0x1p2"}, {"", ""},
	}
	for _, signal := range []string{"traces", "metrics"} {
		t.Run(signal, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.literal, func(t *testing.T) {
					got := attributeValues(roundTripAttributes(t, signal, map[string]any{"number": json.Number(tc.literal)}))["number"]
					if !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("%q became %T(%v), want %T(%v)", tc.literal, got, got, tc.want, tc.want)
					}
				})
			}
		})
	}
}

func TestAnyValueExplicitZeroRoundTrip(t *testing.T) {
	attributes := map[string]any{
		"int": int64(0), "double": float32(0), "bool": false, "string": "",
		"nested": []any{map[string]any{"zero": json.Number("0"), "empty": ""}},
	}
	want := map[string]any{
		"int": int64(0), "double": float64(0), "bool": false, "string": "",
		"nested": []any{map[string]any{"zero": int64(0), "empty": ""}},
	}
	for _, signal := range []string{"traces", "metrics"} {
		t.Run(signal, func(t *testing.T) {
			if got := attributeValues(roundTripAttributes(t, signal, attributes)); !reflect.DeepEqual(got, want) {
				t.Fatalf("explicit oneof values lost:\ngot: %#v\nwant: %#v", got, want)
			}
		})
	}
}

func roundTripAttributes(t *testing.T, signal string, attributes map[string]any) []otlp.KeyValue {
	t.Helper()
	if signal == "traces" {
		request := otlp.SpansToProtoRequest([]model.Span{{Attributes: attributes}})
		decoded, err := wire.DecodeExportTraceServiceRequest(wire.EncodeExportTraceServiceRequest(request))
		if err != nil {
			t.Fatal(err)
		}
		return decoded.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes
	}
	request := otlp.MetricsToProtoRequest([]model.Metric{{Name: "operations", Type: "sum", Value: 1, Attributes: attributes}})
	decoded, err := wire.DecodeExportMetricsServiceRequest(wire.EncodeExportMetricsServiceRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	return decoded.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].Sum.DataPoints[0].Attributes
}

func attributeValues(attributes []otlp.KeyValue) map[string]any {
	values := make(map[string]any, len(attributes))
	for _, attribute := range attributes {
		values[attribute.Key] = plainValue(attribute.Value)
	}
	return values
}

func plainValue(value otlp.AnyValue) any {
	switch {
	case value.StringValue != nil:
		return *value.StringValue
	case value.BoolValue != nil:
		return *value.BoolValue
	case value.IntValue != nil:
		return *value.IntValue
	case value.DoubleValue != nil:
		return *value.DoubleValue
	case value.BytesValue != nil:
		return bytes.Clone(value.BytesValue)
	case value.KVListValue != nil:
		return attributeValues(value.KVListValue.Values)
	case value.ArrayValue != nil:
		values := make([]any, 0, len(value.ArrayValue.Values))
		for _, item := range value.ArrayValue.Values {
			values = append(values, plainValue(item))
		}
		return values
	default:
		return nil
	}
}
