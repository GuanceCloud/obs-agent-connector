package devin

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/devin/buildinfo"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

const syntheticDuration = "devin.synthetic_duration"

type batch struct {
	FilteredLengths                   bool
	SessionHash                       string
	Trace, Metrics                    []byte
	SpanCount, PointCount             int
	Status, Surface, Source, Revision string
}

func encode(turn model.Turn, cfg Config, c privacy.Collector, source string) batch {
	turn.Resource = maps.Clone(cfg.Resource)
	for _, key := range []string{"user_id", "user_name"} {
		if tag, ok := turn.Resource[key].(string); ok && !allowedTag(c.Policy, key, tag) {
			delete(turn.Resource, key)
		}
	}
	turn.AgentName = text(cfg.Resource["agent_name"])
	turn.AgentVersion = text(cfg.Resource["agent_version"])
	// Skill names are argument-derived. Check the same policy before
	// FilterTurn assigns findings by span position.
	turn.ToolCalls = slices.Clone(turn.ToolCalls)
	for i := range turn.ToolCalls {
		tool := &turn.ToolCalls[i]
		if tool.Skill != nil {
			prepared, ok := tool.Arguments.(privacy.Prepared)
			if !ok {
				prepared = c.Prepare(privacy.ToolArguments, privacy.Arguments, tool.Arguments)
			}
			a := obj(prepared.Value)
			if tool.Skill.Name != firstText(text(a["skill"]), text(a["name"])) {
				tool.Skill = nil
			}
		}
	}
	findings := c.FilterTurn(&turn)
	for i := range turn.ToolCalls {
		tool := &turn.ToolCalls[i]
		// The generic builder omits empty strings, but an observed empty result
		// is distinct from an absent result or one suppressed by policy.
		if v, ok := tool.Result.(string); ok && v == "" {
			tool.AnnotateSpan = func(s *model.Span) { s.Attributes[privacy.Result] = "" }
		}
	}
	spans := (semantic.Builder{ScopeName: "gtrace-devin-collector", ScopeVersion: buildinfo.Version}).Build(turn)
	if len(spans) == 0 {
		return batch{}
	}
	key := digest("devin\x00" + turn.SessionID + "\x00" + turn.TurnID)
	ids := map[string]string{}
	syntheticTools := map[string]bool{}
	for i, s := range spans {
		ids[s.SpanID] = digest(key + ":" + strconv.Itoa(i))[:16]
		if strings.HasPrefix(s.Name, "tool:") && s.Attributes[syntheticDuration] == true {
			syntheticTools[s.SpanID] = true
		}
	}
	for i := range spans {
		s := &spans[i]
		// The builder copies the parent tool's interval to the skill, but
		// the two spans have separate attributes. Use the original IDs here.
		if strings.HasPrefix(s.Name, "skill:") && syntheticTools[s.ParentID] {
			s.Attributes[syntheticDuration] = true
		}
		if s.Name == "llm" {
			omitUnknownTotal(s.Attributes)
		}
		s.TraceID = key[:32]
		s.SpanID = ids[s.SpanID]
		s.ParentID = ids[s.ParentID]
		a := s.Attributes
		if old := text(a["triggered_by.llm_span_id"]); old != "" {
			a["triggered_by.llm_span_id"] = ids[old]
		}
		for _, field := range []string{"input", "output"} {
			// Only the final, filtered preview may contribute a length,
			// including on the root. A dropped preview has no length.
			if preview := text(a[field+"_preview"]); preview != "" {
				a[field+"_length"] = utf8.RuneCountInString(preview)
			} else {
				delete(a, field+"_length")
			}
		}
		if a["status"] == "unset" {
			s.Status.Code = "STATUS_CODE_UNSET"
		}
	}
	findings.Attach(spans)
	var points []model.Metric
	for i := range spans {
		attrs := spans[i].Attributes
		for _, point := range metrics.Build(spans[i : i+1]) {
			// A placeholder orders spans. A measured interval of the same
			// length is still a valid observation.
			if point.Name == "gen_ai.agent.operation.duration" && attrs[syntheticDuration] == true {
				continue
			}
			// Core defaults non-errors to ok, including unknown dispositions.
			if attrs["status"] == "unset" {
				delete(point.Attributes, "status")
			}
			delete(point.Attributes, "gen_ai.conversation.id")
			delete(point.Attributes, "session_id")
			points = append(points, point)
		}
	}
	return batch{
		FilteredLengths: true,
		SessionHash:     digest(turn.SessionID)[:12],
		Trace:           proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans)),
		Metrics:         proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(points)),
		SpanCount:       len(spans), PointCount: len(points),
		Status: string(turn.FinalStatus), Surface: text(turn.ExtraAttributes["devin_surface"]),
		Source: source, Revision: c.Revision(),
	}
}

// The shared builder sums available token fields. When Devin omits input
// because cache inclusion is unknown, output alone is not a complete total.
func omitUnknownTotal(attrs object) {
	if attrs["gen_ai.usage.input_tokens"] != nil ||
		(attrs["gen_ai.usage.cache_read.input_tokens"] == nil && attrs["gen_ai.usage.cache_creation.input_tokens"] == nil) {
		return
	}
	removePartialTotal(attrs)
}

func removePartialTotal(attrs object) {
	raw := text(attrs["gtrace.usage"])
	if !strings.Contains(raw, `"total"`) {
		return
	}
	var usage map[string]json.RawMessage
	delete(attrs, "gtrace.usage")
	if json.Unmarshal([]byte(raw), &usage) == nil {
		delete(usage, "total")
		if b, err := json.Marshal(usage); err == nil && len(usage) > 0 {
			attrs["gtrace.usage"] = string(b)
		}
	}
}

// Installation labels are independent of capture mode. In addition to the
// mandatory checks at config load, honor credential rules such as opt-in JWT.
func allowedTag(policy privacy.Policy, key, value string) bool {
	safe, _ := policy.WithRequiredCredentials().Apply("full", privacy.UserInput, "resourceAttributes."+key, value, 0)
	return safe == value
}

// Older snapshots predate tag filtering. A policy change after trace delivery
// can also affect the remaining metrics. Preserve unaffected bytes exactly.
func filterQueuedTags(signal string, body []byte, policy privacy.Policy) ([]byte, error) {
	if !bytes.Contains(body, []byte("user_id")) && !bytes.Contains(body, []byte("user_name")) {
		return body, nil
	}
	filter := func(r *otlp.Resource) bool {
		n := len(r.Attributes)
		r.Attributes = slices.DeleteFunc(r.Attributes, func(a otlp.KeyValue) bool {
			return (a.Key == "user_id" || a.Key == "user_name") &&
				(a.Value.StringValue == nil || !allowedTag(policy, a.Key, *a.Value.StringValue))
		})
		return len(r.Attributes) != n
	}
	if signal == "traces" {
		req, err := proto.DecodeExportTraceServiceRequest(body)
		if err != nil || len(req.ResourceSpans) != 1 {
			return nil, errExcluded
		}
		if filter(&req.ResourceSpans[0].Resource) {
			return proto.EncodeExportTraceServiceRequest(req), nil
		}
	} else {
		req, err := proto.DecodeExportMetricsServiceRequest(body)
		if err != nil || len(req.ResourceMetrics) != 1 {
			return nil, errExcluded
		}
		if filter(&req.ResourceMetrics[0].Resource) {
			return proto.EncodeExportMetricsServiceRequest(req), nil
		}
	}
	return body, nil
}

// Older frozen traces can contain the original lengths after a drop or
// replacement. Repair those copies before retrying, without replaying the
// session, reapplying privacy rules or changing span and trace identities.
func (b *batch) repairLengths() error {
	req, err := proto.DecodeExportTraceServiceRequest(b.Trace)
	if err != nil || len(req.ResourceSpans) != 1 || len(req.ResourceSpans[0].ScopeSpans) != 1 {
		return errExcluded
	}
	spans := req.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) == 0 || spans[0].Name != "invoke_agent" {
		return errExcluded
	}
	attrs := spans[0].Attributes
	lengths := map[string]int64{}
	for _, a := range attrs {
		if (a.Key == "input_preview" || a.Key == "output_preview") && a.Value.StringValue != nil {
			lengths[strings.TrimSuffix(a.Key, "_preview")+"_length"] = int64(utf8.RuneCountInString(*a.Value.StringValue))
		}
	}
	kept := attrs[:0]
	for _, a := range attrs {
		if a.Key == "input_length" || a.Key == "output_length" {
			n := lengths[a.Key]
			if n == 0 {
				continue
			}
			a.Value = otlp.AnyValue{IntValue: &n}
		}
		kept = append(kept, a)
	}
	spans[0].Attributes = kept
	b.Trace = proto.EncodeExportTraceServiceRequest(req)
	b.FilteredLengths = true
	return nil
}
