package receiver

import (
	"encoding/hex"
	"errors"
	"math"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	logspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func validateIgnoredSignal(signal, media string, body []byte) error {
	var packet proto.Message
	if signal == "metrics" {
		packet = &metricspb.ExportMetricsServiceRequest{}
	} else {
		packet = &logspb.ExportLogsServiceRequest{}
	}
	var err error
	if media == "application/json" {
		err = (protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 64}).Unmarshal(body, packet)
	} else {
		err = (proto.UnmarshalOptions{RecursionLimit: 64}).Unmarshal(body, packet)
	}
	if err != nil {
		return errors.New("invalid Copilot OTLP signal payload")
	}
	return nil
}

func decodeProcessorRecords(media string, body []byte, cfg config.Config) ([]native.Record, int, error) {
	if media == "application/json" {
		return decodeRecords(body, cfg)
	}
	var packet tracespb.ExportTraceServiceRequest
	if (proto.UnmarshalOptions{RecursionLimit: 64}).Unmarshal(body, &packet) != nil {
		return nil, 0, errors.New("invalid Copilot OTLP Protobuf")
	}
	records := make([]native.Record, 0)
	filtered, total := 0, 0
	for _, resource := range packet.ResourceSpans {
		if len(resource.GetResource().GetAttributes()) > 256 {
			return nil, 0, errors.New("Copilot resource exceeds attribute limit")
		}
		rattrs := map[string]any{}
		for _, attribute := range resource.GetResource().GetAttributes() {
			if resourceAttribute(attribute.Key) {
				value, err := processorAnyValue(attribute.Value, 0)
				if err != nil {
					return nil, 0, err
				}
				rattrs[attribute.Key] = sanitize(value, 512)
			}
		}
		for _, scope := range resource.ScopeSpans {
			for _, span := range scope.Spans {
				total++
				if total > 2048 {
					return nil, 0, errors.New("Copilot OTLP request exceeds 2048 spans")
				}
				if len(span.Attributes) > 256 || len(span.Events) > 128 {
					return nil, 0, errors.New("Copilot span exceeds attribute or event limit")
				}
				op := ""
				for _, attribute := range span.Attributes {
					if attribute.Key == "gen_ai.operation.name" {
						op = attribute.Value.GetStringValue()
					}
				}
				anchor := span.Name == "vscode.agent_host.session"
				if !anchor && (op != "invoke_agent" && op != "chat" && op != "execute_tool" && op != "plan") {
					filtered++
					continue
				}
				if !anchor && scope.GetScope().GetName() != "" && scope.GetScope().GetName() != "github.copilot" {
					filtered++
					continue
				}
				traceID, spanID, parentID := hex.EncodeToString(span.TraceId), hex.EncodeToString(span.SpanId), hex.EncodeToString(span.ParentSpanId)
				if !validID(traceID, 16) || !validID(spanID, 8) || (parentID != "" && strings.Trim(parentID, "0") != "" && !validID(parentID, 8)) || parentID == spanID {
					return nil, 0, errors.New("invalid Copilot native span identity")
				}
				if span.StartTimeUnixNano == 0 || span.StartTimeUnixNano > math.MaxInt64 || span.EndTimeUnixNano > math.MaxInt64 || span.EndTimeUnixNano < span.StartTimeUnixNano {
					return nil, 0, errors.New("invalid Copilot native span time window")
				}
				attrs := map[string]any{}
				for _, attribute := range span.Attributes {
					if !recordAttribute(attribute.Key) || (contentAttribute(attribute.Key) && cfg.CaptureContent == "none") {
						continue
					}
					value, err := processorAnyValue(attribute.Value, 0)
					if err != nil {
						return nil, 0, err
					}
					attrs[attribute.Key] = sanitize(value, cfg.MaxChars)
				}
				status := model.SpanStatus{Code: "STATUS_CODE_UNSET"}
				if span.GetStatus().GetCode() == 1 {
					status.Code = "STATUS_CODE_OK"
				}
				if span.GetStatus().GetCode() == 2 {
					status.Code = "STATUS_CODE_ERROR"
				}
				if cfg.CaptureContent != "none" {
					status.Message = privacy.CaptureText(span.GetStatus().GetMessage(), cfg.MaxChars)
				}
				record := native.Record{TraceID: traceID, SpanID: spanID, ParentSpanID: parentID, Name: clip(span.Name, 256), StartUnixNano: int64(span.StartTimeUnixNano), EndUnixNano: int64(span.EndTimeUnixNano), Attributes: attrs, Resource: rattrs, Status: status, Scope: model.Scope{Name: clip(scope.GetScope().GetName(), 128), Version: clip(scope.GetScope().GetVersion(), 128)}}
				if strings.Trim(parentID, "0") == "" {
					record.ParentSpanID = ""
				}
				for _, event := range span.Events {
					if !processorEvent(event.Name) {
						continue
					}
					if len(event.Attributes) > 64 {
						return nil, 0, errors.New("Copilot event exceeds attribute limit")
					}
					values := map[string]any{}
					for _, attribute := range event.Attributes {
						if !processorEventAttribute(attribute.Key) || (eventContentAttribute(attribute.Key) && cfg.CaptureContent == "none") {
							continue
						}
						value, err := processorAnyValue(attribute.Value, 0)
						if err != nil {
							return nil, 0, err
						}
						values[attribute.Key] = sanitize(value, cfg.MaxChars)
					}
					at := int64(0)
					if event.TimeUnixNano <= math.MaxInt64 {
						at = int64(event.TimeUnixNano)
					}
					record.Events = append(record.Events, native.Event{Name: event.Name, TimeUnixNano: at, Attributes: values})
				}
				records = append(records, record)
			}
		}
	}
	return records, filtered, nil
}

func processorEvent(name string) bool {
	switch name {
	case "github.copilot.session.abort", "gen_ai.client.operation.exception", "github.copilot.skill.invoked", "github.copilot.user.message", "github.copilot.system.notification":
		return true
	}
	return false
}
func eventContentAttribute(name string) bool {
	switch name {
	case "exception.message", "github.copilot.message", "github.copilot.skill.path":
		return true
	}
	return contentAttribute(name)
}

func processorEventAttribute(name string) bool {
	if name == "github.copilot.user.message.interaction_id" || name == "github.copilot.user.message.turn_id" || name == "github.copilot.user.message.source" {
		return true
	}
	switch name {
	case "github.copilot.system.notification.type", "github.copilot.system.notification.agent_id", "github.copilot.system.notification.agent_type", "abort_reason", "github.copilot.abort_reason", "exception.type", "exception.message", "github.copilot.error_type", "github.copilot.message", "github.copilot.skill.name", "github.copilot.skill.path", "github.copilot.skill.plugin_name", "github.copilot.skill.plugin_version", "gen_ai.skill.name", "gen_ai.skill.version", "gen_ai.skill.description", "gen_ai.skill.source.uri", "github.copilot.skill.content", "github.copilot.skill.source", "github.copilot.skill.invocation_trigger":
		return true
	}
	return false
}
func processorAnyValue(value *commonpb.AnyValue, depth int) (any, error) {
	if depth > 8 {
		return nil, errors.New("Copilot OTLP attribute nesting exceeds limit")
	}
	if value == nil {
		return nil, nil
	}
	switch current := value.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return current.StringValue, nil
	case *commonpb.AnyValue_IntValue:
		return current.IntValue, nil
	case *commonpb.AnyValue_DoubleValue:
		return current.DoubleValue, nil
	case *commonpb.AnyValue_BoolValue:
		return current.BoolValue, nil
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(current.BytesValue), nil
	case *commonpb.AnyValue_ArrayValue:
		if len(current.ArrayValue.Values) > 100 {
			return nil, errors.New("Copilot OTLP array exceeds limit")
		}
		out := make([]any, 0, len(current.ArrayValue.Values))
		for _, v := range current.ArrayValue.Values {
			x, err := processorAnyValue(v, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, nil
	case *commonpb.AnyValue_KvlistValue:
		if len(current.KvlistValue.Values) > 100 {
			return nil, errors.New("Copilot OTLP map exceeds limit")
		}
		out := map[string]any{}
		for _, v := range current.KvlistValue.Values {
			x, err := processorAnyValue(v.Value, depth+1)
			if err != nil {
				return nil, err
			}
			out[v.Key] = x
		}
		return out, nil
	}
	return nil, nil
}
