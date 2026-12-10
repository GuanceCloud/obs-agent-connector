package receiver

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

type keyValue struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type jsonScope struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type jsonSpan struct {
	TraceID    string          `json:"traceId"`
	SpanID     string          `json:"spanId"`
	ParentID   string          `json:"parentSpanId"`
	Name       string          `json:"name"`
	Start      json.RawMessage `json:"startTimeUnixNano"`
	End        json.RawMessage `json:"endTimeUnixNano"`
	Attributes []keyValue      `json:"attributes"`
	Status     struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"status"`
	Events []struct {
		Name       string          `json:"name"`
		At         json.RawMessage `json:"timeUnixNano"`
		Attributes []keyValue      `json:"attributes"`
	} `json:"events"`
}

func decodeRecords(body []byte, cfg config.Config) ([]native.Record, int, error) {
	var request struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []keyValue `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Scope jsonScope         `json:"scope"`
				Spans []json.RawMessage `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if err := d.Decode(&request); err != nil {
		return nil, 0, fmt.Errorf("invalid OTLP JSON")
	}
	var trailing any
	if d.Decode(&trailing) != io.EOF {
		return nil, 0, fmt.Errorf("unexpected trailing OTLP JSON")
	}
	var records []native.Record
	filtered, total := 0, 0
	for _, resource := range request.ResourceSpans {
		if len(resource.Resource.Attributes) > 256 {
			return nil, 0, fmt.Errorf("too many resource attributes")
		}
		rattrs := map[string]any{}
		for _, attr := range resource.Resource.Attributes {
			if resourceAttribute(attr.Key) {
				v, err := anyValue(attr.Value, 512, 0)
				if err != nil {
					return nil, 0, err
				}
				rattrs[attr.Key] = sanitize(v, 512)
			}
		}
		for _, scope := range resource.ScopeSpans {
			for _, raw := range scope.Spans {
				total++
				if total > 2048 {
					return nil, 0, fmt.Errorf("OTLP request exceeds 2048 spans")
				}
				var span jsonSpan
				if err := json.Unmarshal(raw, &span); err != nil {
					return nil, 0, fmt.Errorf("invalid OTLP span")
				}
				if len(span.Attributes) > 256 || len(span.Events) > 128 {
					return nil, 0, fmt.Errorf("OTLP span exceeds attribute or event limit")
				}
				op := ""
				for _, attr := range span.Attributes {
					if attr.Key == "gen_ai.operation.name" {
						v, _ := anyValue(attr.Value, 64, 0)
						op, _ = v.(string)
					}
				}
				anchor := span.Name == "vscode.agent_host.session"
				if !anchor && op != "invoke_agent" && op != "chat" && op != "execute_tool" && op != "plan" {
					filtered++
					continue
				}
				if !anchor && scope.Scope.Name != "" && scope.Scope.Name != "github.copilot" {
					filtered++
					continue
				}
				if !validID(span.TraceID, 16) || !validID(span.SpanID, 8) || (span.ParentID != "" && strings.Trim(span.ParentID, "0") != "" && !validID(span.ParentID, 8)) || strings.EqualFold(span.ParentID, span.SpanID) {
					return nil, 0, fmt.Errorf("invalid native span identity")
				}
				start, e1 := nano(span.Start)
				end, e2 := nano(span.End)
				if e1 != nil || e2 != nil || start <= 0 || end < start {
					return nil, 0, fmt.Errorf("invalid native span time window")
				}
				attrs := map[string]any{}
				for _, attr := range span.Attributes {
					if !recordAttribute(attr.Key) || (contentAttribute(attr.Key) && cfg.CaptureContent == "none") {
						continue
					}
					v, err := anyValue(attr.Value, cfg.MaxChars, 0)
					if err != nil {
						return nil, 0, err
					}
					attrs[attr.Key] = sanitize(v, cfg.MaxChars)
				}
				status := model.SpanStatus{Code: "STATUS_CODE_UNSET"}
				if span.Status.Code == 1 {
					status.Code = "STATUS_CODE_OK"
				}
				if span.Status.Code == 2 {
					status.Code = "STATUS_CODE_ERROR"
				}
				if cfg.CaptureContent != "none" {
					status.Message = privacy.CaptureText(span.Status.Message, cfg.MaxChars)
				}
				rec := native.Record{TraceID: strings.ToLower(span.TraceID), SpanID: strings.ToLower(span.SpanID), ParentSpanID: strings.ToLower(span.ParentID), Name: clip(span.Name, 256), StartUnixNano: start, EndUnixNano: end, Attributes: attrs, Resource: rattrs, Status: status, Scope: model.Scope{Name: clip(scope.Scope.Name, 128), Version: clip(scope.Scope.Version, 128)}}
				if strings.Trim(rec.ParentSpanID, "0") == "" {
					rec.ParentSpanID = ""
				}
				for _, event := range span.Events {
					switch event.Name {
					case "github.copilot.session.abort", "gen_ai.client.operation.exception", "github.copilot.skill.invoked", "github.copilot.user.message":
					default:
						continue
					}
					if len(event.Attributes) > 64 {
						return nil, 0, fmt.Errorf("too many event attributes")
					}
					ea := map[string]any{}
					for _, attr := range event.Attributes {
						switch attr.Key {
						case "abort_reason", "github.copilot.abort_reason", "exception.type", "github.copilot.error_type", "github.copilot.skill.name", "github.copilot.skill.plugin_version", "github.copilot.skill.plugin_name", "gen_ai.skill.name", "gen_ai.skill.version", "github.copilot.skill.source", "github.copilot.skill.invocation_trigger":
						case "exception.message", "github.copilot.message", "github.copilot.skill.path", "gen_ai.skill.description", "gen_ai.skill.source.uri", "github.copilot.skill.content":
							if cfg.CaptureContent == "none" {
								continue
							}
						default:
							continue
						}
						v, err := anyValue(attr.Value, cfg.MaxChars, 0)
						if err != nil {
							return nil, 0, err
						}
						ea[attr.Key] = sanitize(v, cfg.MaxChars)
					}
					at, _ := nano(event.At)
					rec.Events = append(rec.Events, native.Event{Name: event.Name, TimeUnixNano: at, Attributes: ea})
				}
				records = append(records, rec)
			}
		}
	}
	return records, filtered, nil
}

func anyValue(raw json.RawMessage, maxChars, depth int) (any, error) {
	if depth > 8 {
		return nil, fmt.Errorf("OTLP attribute nesting exceeds limit")
	}
	var value struct {
		String *string         `json:"stringValue"`
		Int    json.RawMessage `json:"intValue"`
		Double *float64        `json:"doubleValue"`
		Bool   *bool           `json:"boolValue"`
		Array  *struct {
			Values []json.RawMessage `json:"values"`
		} `json:"arrayValue"`
		Map *struct {
			Values []keyValue `json:"values"`
		} `json:"kvlistValue"`
	}
	if json.Unmarshal(raw, &value) != nil {
		return nil, fmt.Errorf("invalid OTLP attribute")
	}
	switch {
	case value.String != nil:
		return *value.String, nil
	case len(value.Int) > 0:
		n, err := strconv.ParseInt(strings.Trim(string(value.Int), `"`), 10, 64)
		return n, err
	case value.Double != nil:
		return *value.Double, nil
	case value.Bool != nil:
		return *value.Bool, nil
	case value.Array != nil:
		if len(value.Array.Values) > 100 {
			return nil, fmt.Errorf("OTLP array exceeds limit")
		}
		out := make([]any, 0, len(value.Array.Values))
		for _, v := range value.Array.Values {
			x, e := anyValue(v, maxChars, depth+1)
			if e != nil {
				return nil, e
			}
			out = append(out, x)
		}
		return out, nil
	case value.Map != nil:
		if len(value.Map.Values) > 100 {
			return nil, fmt.Errorf("OTLP map exceeds limit")
		}
		out := map[string]any{}
		for _, v := range value.Map.Values {
			x, e := anyValue(v.Value, maxChars, depth+1)
			if e != nil {
				return nil, e
			}
			out[v.Key] = x
		}
		return out, nil
	}
	return nil, nil
}

func sanitize(v any, maxChars int) any {
	if s, ok := v.(string); ok {
		var parsed any
		if strings.HasPrefix(strings.TrimSpace(s), "{") || strings.HasPrefix(strings.TrimSpace(s), "[") {
			decoder := json.NewDecoder(strings.NewReader(s))
			decoder.UseNumber()
			if decoder.Decode(&parsed) == nil {
				var extra any
				if decoder.Decode(&extra) == io.EOF {
					v = parsed
				}
			}
		}
	}
	return privacy.CaptureValue(v, maxChars)
}
func clip(s string, n int) string {
	if n <= 0 {
		n = 20000
	}
	if len(s) <= n {
		return s
	}
	i := 0
	for p := range s {
		if i == n {
			return s[:p]
		}
		i++
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return s
}
func validID(s string, n int) bool {
	if len(s) != n*2 || strings.Trim(s, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func nano(raw json.RawMessage) (int64, error) {
	return strconv.ParseInt(strings.Trim(string(raw), `"`), 10, 64)
}
func contentAttribute(k string) bool {
	return k == "gen_ai.input.messages" || k == "gen_ai.output.messages" || k == "gen_ai.system_instructions" || k == "gen_ai.tool.definitions" || k == "gen_ai.request.stop_sequences" || k == "gen_ai.tool.call.arguments" || k == "gen_ai.tool.call.result" || k == "gen_ai.skill.description" || k == "gen_ai.skill.source.uri" || k == "github.copilot.skill.content"
}
func recordAttribute(k string) bool {
	if strings.HasPrefix(k, "gen_ai.usage.") || contentAttribute(k) {
		return true
	}
	switch k {
	case "gen_ai.skill.name", "gen_ai.skill.version", "gen_ai.skill.source.type", "github.copilot.skill.name", "github.copilot.skill.path", "github.copilot.skill.source", "github.copilot.skill.invocation_trigger", "gen_ai.request.temperature", "gen_ai.request.top_p", "gen_ai.request.max_tokens", "gen_ai.request.stop_sequences", "gen_ai.operation.name", "gen_ai.conversation.id", "gen_ai.agent.id", "gen_ai.agent.name", "gen_ai.agent.version", "gen_ai.provider.name", "gen_ai.request.model", "gen_ai.response.model", "gen_ai.response.id", "gen_ai.response.finish_reasons", "gen_ai.response.time_to_first_chunk", "gen_ai.tool.name", "gen_ai.tool.call.id", "error.type", "github.copilot.agent.type", "github.copilot.turn_id", "github.copilot.turn_count", "github.copilot.interaction_id", "github.copilot.request.type", "copilot.request.type", "copilot.stop_reason", "copilot.entrypoint":
		return true
	}
	return false
}

func resourceAttribute(key string) bool {
	switch key {
	case "service.name", "service.namespace", "service.version", "telemetry.sdk.name", "telemetry.sdk.version", "telemetry.sdk.language", "host.name", "host.id", "os.type", "deployment.environment":
		return true
	}
	return false
}
