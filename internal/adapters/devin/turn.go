package devin

import (
	"reflect"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

type journal struct {
	Session, Prompt, Revision string
	Events                    []event
}

func text(v any) string { s, _ := v.(string); return s }
func obj(v any) object  { m, _ := v.(object); return m }
func msg(role string, parts ...any) []any {
	if len(parts) == 0 {
		return nil
	}
	return []any{object{"role": role, "parts": parts}}
}
func plain(s any) object { return object{"type": "text", "content": s} }
func messages(role, s string) any {
	if s == "" {
		return nil
	}
	return msg(role, plain(s))
}

func (j journal) bounds() (start, last event, surface string) {
	conflict := false
	for _, e := range j.Events {
		if e.Conflict {
			conflict = true
		}
		if e.Surface != "" {
			if surface != "" && surface != e.Surface {
				conflict = true
			}
			surface = e.Surface
		}
		if e.Name == submit && (start.At == 0 || e.At < start.At) {
			start = e
		}
		if e.Name == stop && e.At > last.At {
			last = e
		}
	}
	if conflict {
		surface = ""
	}
	return
}

func internal(m message) bool {
	if (m.Role != "tool" && m.Meta.Extensions["subagent/agent_id"] != nil) || m.Meta.Extensions["devin-rs/summary"] != nil {
		return true
	}
	switch strings.ToLower(m.Meta.Model) {
	case "compactor", "summarizer", "heartbeat", "title", "review":
		return true
	}
	return false
}

// Associate by native prompt ID where available. On 3000.18.2 ACP the DB
// user message has a different ID. Require a unique exact unedited
// prompt or a newly committed user row after the submission watermark. Follow parent edges, never a nearby row.
func selectBranch(j journal, start event, rows []message) ([]message, error) {
	var user string
	seen := map[string]bool{}
	for _, m := range rows {
		if m.Role != "user" || !m.Meta.User || m.ID == "" || internal(m) || strings.TrimSpace(text(m.Content)) == "" {
			continue
		}
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if m.Meta.Prompt != "" {
			if m.Meta.Prompt != j.Prompt {
				continue
			}
		} else if m.ID != j.Prompt {
			delta := time.Duration(m.At - start.At)
			if delta < -5*time.Second || delta > 5*time.Second || (!start.Exact && start.Watermark == nil) || (start.Watermark != nil && m.Row <= *start.Watermark) {
				continue
			}
		}
		if start.Exact && start.Output.Value != text(m.Content) {
			continue
		}
		if user != "" && m.ID != user {
			return nil, errPending
		}
		user = m.ID
	}
	if user == "" {
		return nil, errPending
	}
	active := map[int64]string{}
	requestOwners := map[string]string{}
	messageOwners := map[string]string{}
	messages := map[string]int{}
	requests := map[string]int{}
	var out []message
	for _, m := range rows {
		var owner string
		if m.Parent.Valid {
			owner = active[m.Parent.Int64]
		}
		if m.Role == "user" && m.Meta.User {
			owner = m.ID
		}
		active[m.Node] = owner
		// Compaction can replay either identity after another prompt, even
		// when the other ID is missing. An internal call owns no user usage.
		if m.Role == "assistant" && owner != "" && !internal(m) {
			priorRequest, priorMessage := requestOwners[m.Meta.Request], messageOwners[m.ID]
			if (priorRequest != "" && priorRequest != owner) || (priorMessage != "" && priorMessage != owner) {
				continue
			}
			if m.ID != "" {
				messageOwners[m.ID] = owner
			}
			if m.Meta.Request != "" {
				requestOwners[m.Meta.Request] = owner
			}
		}
		if owner != user {
			continue
		}
		if m.Role == "invalid" || len(m.Calls) > 256 || len(out) > 1024 {
			return nil, errPending
		}
		if internal(m) || m.Role == "system" || m.Role == "user" && !m.Meta.User {
			continue
		}
		if m.Meta.Prompt != "" && m.Meta.Prompt != j.Prompt {
			return nil, errPending
		}
		prev, duplicate := messages[m.ID]
		if m.Role == "assistant" && m.Meta.Request != "" {
			if index, known := requests[m.Meta.Request]; known {
				if duplicate && prev != index {
					return nil, errPending
				}
				prev, duplicate = index, true
			}
		}
		if duplicate {
			if m.Role != out[prev].Role {
				return nil, errPending
			}
			if m.Role == "assistant" {
				old := &out[prev]
				if m.Meta.Request != "" && old.Meta.Request != "" && m.Meta.Request != old.Meta.Request {
					return nil, errPending
				}
				old.Meta.Metrics.merge(m.Meta.Metrics)
				if m.Meta.Request != "" {
					old.Meta.Request = m.Meta.Request
					requests[m.Meta.Request] = prev
				}
				if m.Meta.Finish != "" {
					old.Meta.Finish = m.Meta.Finish
				}
				if m.Meta.Model != "" {
					old.Meta.Model = m.Meta.Model
				}
				if text(m.Content) != "" {
					old.Content = m.Content
				}
				if len(m.Calls) > 0 {
					old.Calls = m.Calls
				}
			}
			if m.ID != "" {
				messages[m.ID] = prev
			}
			continue
		}
		if m.ID != "" {
			messages[m.ID] = len(out)
		}
		if m.Role == "assistant" && m.Meta.Request != "" {
			requests[m.Meta.Request] = len(out)
		}
		out = append(out, m)
	}
	if len(out) < 2 || out[0].Role != "user" {
		return nil, errPending
	}
	return out, nil
}

const millisecond = int64(time.Millisecond)

func normalize(j journal, rows []message, hookOnly bool) (model.Turn, error) {
	var turn model.Turn
	start, last, surface := j.bounds()
	if start.At <= 0 || !start.Output.Observed {
		return turn, errPending
	}
	turn = model.Turn{
		SessionID: j.Session, TurnID: j.Prompt, AgentRuntime: agentName,
		StartUnixNano: start.At, EndUnixNano: max(start.At+millisecond, last.At),
		ObservedContent: true, ExtraAttributes: object{},
	}
	if surface != "" {
		turn.ExtraAttributes["devin_surface"] = surface
	}
	if hookOnly {
		if last.At == 0 || !last.Output.Observed {
			return turn, errPending
		}
		tools, ok := fallbackTools(j.Events, last.At)
		if !ok {
			return turn, errPending
		}
		turn.ToolCalls = tools
		turn.InputPreview = text(start.Output.Value)
		turn.OutputPreview = text(last.Output.Value)
		turn.FinalStatus = model.FinalStatusCompleted
		// Keep the policy-filtered source and its findings through FilterTurn.
		turn.InputMessages = msg("user", plain(start.Output))
		turn.OutputMessages = msg("assistant", plain(last.Output))
		addAssistant(&turn, "", turn.OutputPreview, turn.EndUnixNano)
		if len(turn.AssistantOutputs) > 0 {
			turn.AssistantOutputs[0].OutputMessages = turn.OutputMessages
		}
	} else {
		branch, err := selectBranch(j, start, rows)
		if err != nil {
			return turn, err
		}
		turn.TurnID = "message:" + branch[0].ID
		turn.InputPreview = text(branch[0].Content)
		if err := replay(&turn, branch[1:], j.Events, last); err != nil {
			return turn, err
		}
		turn.InputMessages = messages("user", turn.InputPreview)
		turn.OutputMessages = messages("assistant", turn.OutputPreview)
	}
	// A Post can arrive before Submit or have no matching Pre. Keep a
	// complete synthetic interval inside this turn, even at its left edge.
	for i := range turn.ToolCalls {
		tool := &turn.ToolCalls[i]
		if tool.StartUnixNano < turn.StartUnixNano || tool.EndUnixNano-tool.StartUnixNano <= 1 {
			tool.EndUnixNano = max(turn.StartUnixNano+millisecond, tool.EndUnixNano)
			tool.StartUnixNano = tool.EndUnixNano - millisecond
			tool.ExtraAttributes[syntheticDuration] = true
		}
		turn.EndUnixNano = max(turn.EndUnixNano, tool.EndUnixNano)
	}
	return turn, nil
}

func addAssistant(turn *model.Turn, id, body string, at int64) {
	if strings.TrimSpace(body) == "" {
		return
	}
	turn.AssistantOutputs = append(turn.AssistantOutputs, model.AssistantOutput{
		TriggeringLLMCall: id, StartUnixNano: at, EndUnixNano: at + millisecond,
		OutputPreview: body, OutputMessages: messages("assistant", body), OutputKind: "text",
		ExtraAttributes: object{syntheticDuration: true},
	})
	turn.EndUnixNano = max(turn.EndUnixNano, at+millisecond)
}

func provider(name string) string {
	switch {
	case strings.HasPrefix(name, "claude-"):
		return "anthropic"
	case strings.HasPrefix(name, "gpt-"):
		return "openai"
	case strings.HasPrefix(name, "gemini-"):
		return "google"
	}
	return ""
}

// Build one model boundary per distinct assistant request, retaining only
// responses to the immediately preceding batch. A request by itself is not
// evidence of an execution.
func replay(turn *model.Turn, rows []message, events []event, last event) error {
	hooks := correlate(events, rows)
	var incoming []any
	for i := 0; i < len(rows); {
		m := rows[i]
		if m.Role != "assistant" || m.ID == "" && m.Meta.Request == "" {
			return errPending
		}
		i++
		begin := i
		for i < len(rows) && rows[i].Role == "tool" {
			i++
		}
		id := firstText(m.Meta.Request, m.ID)
		body := text(m.Content)
		at := max(turn.StartUnixNano+millisecond, m.At)
		name := label(m.Meta.Model)
		// The DB has a creation instant, not a measured inference interval.
		call := model.LLMCall{
			CallID: id, StartUnixNano: at - millisecond, EndUnixNano: at,
			ResponseModel: name, Provider: provider(name), Usage: m.Meta.Metrics.usage(),
			ExtraAttributes: object{syntheticDuration: true},
		}
		if !m.Meta.Metrics.complete() {
			call.AnnotateSpan = func(s *model.Span) { removePartialTotal(s.Attributes) }
		}
		if len(turn.LLMCalls) == 0 {
			call.InputMessages = messages("user", turn.InputPreview)
			call.InputPreview = turn.InputPreview
		} else if len(incoming) > 0 {
			call.InputMessages = incoming
			call.InputPreview = privacy.FormatPreview(incoming, 0)
		}
		var parts []any
		if body != "" {
			parts = append(parts, plain(body))
			call.OutputKind = "text"
			call.OutputPreview = body
		}
		for k := range m.Calls {
			req := &m.Calls[k]

			part := object{"type": "tool_call"}
			if req.ID != "" {
				part["id"] = req.ID
			}
			if req.Name != "" {
				part["name"] = req.Name
			}
			if req.Args != nil {
				part["arguments"] = req.Args
			}
			parts = append(parts, part)
		}
		if len(m.Calls) > 0 {
			call.OutputKind = "tool_call"
			if body != "" {
				call.OutputKind = "mixed"
			}
			call.OutputPreview = privacy.FormatPreview(parts, 0)
		}
		if len(parts) > 0 {
			call.OutputMessages = msg("assistant", parts...)
		}
		finish := strings.ToLower(label(m.Meta.Finish))
		switch finish {
		case "end_turn":
			finish = "stop"
		case "canceled":
			finish = "cancelled"
		case "tool_calls", "tool_use":
			finish = "tool_call"
		}
		if finish != "" {
			call.FinishReasons = []string{finish}
		}
		if finish == "error" || finish == "cancelled" {
			call.ErrorType = finish
		}
		turn.LLMCalls = append(turn.LLMCalls, call)
		turn.EndUnixNano = max(turn.EndUnixNano, at)
		addAssistant(turn, id, body, at)
		var cancelled bool
		incoming, cancelled = toolsForCall(turn, id, at, m.Calls, rows[begin:i], hooks)
		if i < len(rows) {
			continue
		}
		switch {
		case finish == "cancelled" || cancelled:
			turn.FinalStatus = model.FinalStatusCancelled
			turn.ErrorType = "cancelled"
		case finish == "error":
			turn.FinalStatus = model.FinalStatusCompleted
			turn.ErrorType = "model_error"
		case len(m.Calls) == 0 && begin == i && strings.TrimSpace(body) != "" && (finish == "stop" || finish == "" && last.At != 0):
			if last.Exact && !reflect.DeepEqual(last.Output.Value, body) {
				return errPending
			}
			for _, e := range events {
				if (e.Name == pre || e.Name == post) && e.At > last.At && last.At != 0 {
					return errPending
				}
			}
			turn.OutputPreview = body
			turn.FinalStatus = model.FinalStatusCompleted
		default:
			return errPending
		}
	}
	if turn.FinalStatus == "" {
		return errPending
	}
	return nil
}
