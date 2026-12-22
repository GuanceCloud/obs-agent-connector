package receiver

import (
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

// withNativeContext adds only the real, previously admitted ancestry needed to
// normalize a late operation. Context has no message bodies or usage and is
// bounded/accounted by the same expiring identity cache as deduplication.
func (r *engine) withNativeContext(records []native.Record) ([]native.Record, map[string]bool) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	contexts := map[string]bool{}
	known := make(map[string]bool, len(records))
	for _, rec := range records {
		known[recordID(rec)] = true
	}
	for i := 0; i < len(records); i++ {
		rec := records[i]
		id := rec.TraceID + "/" + rec.ParentSpanID
		if rec.ParentSpanID == "" || known[id] {
			continue
		}
		if prior := r.seen[id]; prior.NormalizedTrace != "" && prior.RecordContext != nil {
			records = append(records, *prior.RecordContext)
			known[id] = true
			contexts[id] = true
		}
	}
	return records, contexts
}

func (r *engine) unreportedSpans(spans []model.Span, contexts map[string]bool) []model.Span {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	out := spans[:0]
	for _, span := range spans {
		id := span.TraceID + "/" + span.SpanID
		if prior := r.seen[id]; !contexts[id] && prior.NormalizedTrace == "" {
			out = append(out, span)
		}
	}
	return out
}

func (r *engine) nativeContexts(spans []model.Span, records map[string]memoryRecord) (map[string]*native.Record, int64) {
	contexts := make(map[string]*native.Record)
	var bytes int64
	for _, span := range spans {
		id := span.TraceID + "/" + span.SpanID
		rec, exists := records[id]
		if !exists {
			continue
		}
		ctx := rec.Record
		ctx.Attributes = map[string]any{"gen_ai.operation.name": operation(ctx)}
		ctx.Events = nil
		ctx.Status.Message = ""
		if operation(ctx) == "invoke_agent" {
			ctx.Attributes["gen_ai.conversation.id"] = rec.Record.Attributes["gen_ai.conversation.id"]
		} else {
			ctx.Resource = nil
			ctx.Scope = model.Scope{}
		}
		contexts[id] = &ctx
		bytes += int64(len(encoded(&ctx))) + 96
	}
	return contexts, bytes
}

// The shared semantic builder uses a flat invocation layout. Copilot already
// supplies explicit business ancestry, so restore it after field adaptation.
func (r *engine) preserveNativeParents(spans []model.Span, records map[string]memoryRecord) {
	for i := range spans {
		span := &spans[i]
		rec, ok := records[span.TraceID+"/"+span.SpanID]
		if !ok || rec.Record.ParentSpanID == "" {
			continue
		}
		if span.Attributes["copilot.parent.resolution"] == "host_context" {
			span.ParentID = ""
			continue
		}
		parent := rec.Record.ParentSpanID
		span.Attributes["copilot.native.parent_span_id"] = parent
		for depth := 0; parent != "" && depth < 128; depth++ {
			p, exists := records[span.TraceID+"/"+parent]
			if !exists {
				break
			}
			if p.Record.Name == "vscode.agent_host.session" {
				parent = ""
				span.Attributes["copilot.parent.resolution"] = "host_context"
				break
			}
			if op := operation(p.Record); op == "invoke_agent" || op == "chat" || op == "execute_tool" {
				break
			}
			span.Attributes["copilot.parent.resolution"] = "native_context"
			parent = p.Record.ParentSpanID
		}
		span.ParentID = parent
	}
}
