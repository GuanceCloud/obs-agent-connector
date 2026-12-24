package devin

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func (r *request) normalize() {
	if r.ID != "" && r.CallID != "" && r.ID != r.CallID {
		r.ID = ""
	} else {
		r.ID = label(firstText(r.ID, r.CallID))
	}
	r.Name = label(firstText(r.Name, r.Function.Name))
	if r.Args == nil {
		r.Args = r.Function.Args
	}
	if raw, ok := r.Args.(string); ok {
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) == nil {
			r.Args = decoded
		}
	}
}

type evidence struct{ before, after, approval *event }

func matches(r request, e event) bool {
	if r.Name != e.Tool || r.ID != "" && e.ID != "" && r.ID != e.ID {
		return false
	}
	if e.Exact && r.Args != nil {
		return reflect.DeepEqual(r.Args, e.Args.Value)
	}
	return e.ID != "" && r.ID == e.ID
}

// Only use a hook if exactly one model request can own it, across the
// entire turn. Short call IDs are reused by some providers.
func correlate(events []event, rows []message) map[*request]evidence {
	var calls []*request
	for _, m := range rows {
		for i := range m.Calls {
			r := &m.Calls[i]
			r.normalize()
			calls = append(calls, r)
		}
	}
	found := map[*request]evidence{}
	ambiguous := map[*request]bool{}
	for i := range events {
		e := &events[i]
		if e.Tool == "" {
			continue
		}
		var owner *request
		for _, r := range calls {
			if !matches(*r, *e) {
				continue
			}
			if owner != nil {
				owner = nil
				break
			}
			owner = r
		}
		if owner == nil || ambiguous[owner] {
			continue
		}
		v := found[owner]
		switch e.Name {
		case pre:
			ambiguous[owner] = v.before != nil
			v.before = e
		case post:
			ambiguous[owner] = v.after != nil
			v.after = e
		case permission:
			v.approval = e
		}
		if ambiguous[owner] {
			delete(found, owner)
		} else {
			found[owner] = v
		}
	}
	return found
}

func toolsForCall(turn *model.Turn, id string, at int64, calls []request, results []message, hooks map[*request]evidence) ([]any, bool) {
	var next []any
	cancelled := false
	counts := map[string]int{}
	for _, r := range calls {
		counts[r.ID]++
	}
	for i, r := range calls {
		if r.ID == "" || counts[r.ID] != 1 || r.Name == "" {
			continue
		}
		var result *message
		duplicate := false
		for i := range results {
			if results[i].CallID == r.ID {
				if result != nil {
					duplicate = true
					break
				}
				result = &results[i]
			}
		}
		if duplicate {
			continue
		}
		e := hooks[&calls[i]]
		if result == nil && e.after == nil {
			continue
		}
		tool := execution(r, e, result, at)
		tool.TriggeringLLMCall = id
		turn.ToolCalls = append(turn.ToolCalls, tool)
		turn.EndUnixNano = max(turn.EndUnixNano, tool.EndUnixNano)
		cancelled = cancelled || tool.ErrorType == "cancelled"
		if tool.Result != nil {
			next = append(next, object{"role": "tool", "name": tool.Name, "parts": []any{object{"type": "tool_call_response", "id": r.ID, "response": tool.Result}}})
		}
	}
	return next, cancelled
}

func execution(r request, e evidence, result *message, at int64) model.ToolCall {
	attrs := object{}
	tool := model.ToolCall{Name: r.Name, CallID: r.ID, Arguments: r.Args, ExtraAttributes: attrs, ResultStatus: "unknown", Status: "unset"}
	validEnd := true
	var success *bool
	var reason string
	if e.approval != nil {
		attrs["devin.approval_requested"] = true
	}
	if e.after != nil {
		at = e.after.At
		success = e.after.Success
		if e.after.Output.Value != nil || len(e.after.Output.Findings) > 0 {
			tool.Result = e.after.Output
		}
		reason = text(e.after.Reason.Value)
		if e.after.Reason.Observed {
			tool.CapturedReason = e.after.Reason
		}
	}
	if result != nil {
		if e.after == nil {
			// Integer-second rows can predate the prompt or originating
			// model call. Never move its bounded completion time backwards.
			validEnd = result.At >= at
			at = max(at, result.At)
		}
		if result.Content != nil {
			tool.Result = result.Content
		}
		ext := result.Meta.Extensions
		meta := obj(ext["chisel/tool_result_meta"])
		if v, ok := meta["success"].(bool); ok {
			success = &v
		}
		failure := meta["failure_reason"]
		exit := obj(obj(ext["chisel/terminal_output"])["exit"])
		code, hasCode := exit["exit_code"].(float64)
		rejected, denied := obj(failure)["Rejected"]
		switch {
		case denied:
			tool.ErrorType = "rejected"
			attrs["devin.approval_decision"] = "rejected"
			if v, ok := obj(rejected)["interactive"].(bool); ok {
				attrs["devin.approval_interactive"] = v
			}
		case failure == "Canceled":
			tool.ErrorType = "cancelled"
		case failure == "ValidationError":
			tool.ErrorType = "validation_error"
		case hasCode && code != 0:
			tool.ErrorType = "command_failed"
		case failure != nil:
			tool.ErrorType = "tool_error"
		}
		if !denied {
			if by := label(text(ext["chisel/approved_by"])); by != "" {
				attrs["devin.approval_decision"] = "approved"
				switch strings.ToLower(by) {
				case "user", "rule", "policy", "auto":
					attrs["devin.approved_by"] = strings.ToLower(by)
				}
			}
		}
		if r.Name == "run_subagent" || r.Name == "read_subagent" {
			if child := label(text(ext["subagent/agent_id"])); child != "" {
				attrs["devin.subagent_id"] = child
			}
		}
	}
	if success != nil && !*success && tool.ErrorType == "" {
		tool.ErrorType = "tool_error"
	}
	if tool.ErrorType != "" {
		tool.Status, tool.ResultStatus = "error", "error"
		tool.Reason = firstText(reason, tool.ErrorType)
	} else if success != nil && *success {
		tool.Status, tool.ResultStatus = "ok", "success"
	}
	tool.StartUnixNano, tool.EndUnixNano = at-millisecond, at
	if validEnd && e.before != nil && e.before.At < at {
		tool.StartUnixNano = e.before.At
	} else {
		attrs[syntheticDuration] = true
	}
	args := obj(r.Args)
	tool.Command = firstText(text(args["command"]), text(args["cmd"]))
	tool.InputPreview = privacy.FormatPreview(r.Args, 0)
	tool.OutputPreview = privacy.FormatPreview(privacy.SourceValue(tool.Result), 0)
	if strings.HasPrefix(r.Name, "mcp__") || r.Name == "mcp_call_tool" {
		attrs["devin.mcp"] = true
	}
	if r.Name == "skill" && tool.Status == "ok" {
		if name := label(firstText(text(args["skill"]), text(args["name"]))); name != "" && name != ".." && name != "." {
			tool.Skill = &model.SkillUse{Name: name, CallID: r.ID, Status: "ok"}
		}
	}
	return tool
}

// Hook-only Post is itself execution evidence. Do not fabricate a call ID
// or a success from a Pre. An unresolved Pre prevents a fallback completion.
func fallbackTools(events []event, last int64) ([]model.ToolCall, bool) {
	var tools []model.ToolCall
	used := map[int]bool{}
	for i := range events {
		after := &events[i]
		if after.Name != post {
			continue
		}
		if after.At > last {
			return nil, false
		}
		e := evidence{after: after}
		r := request{Name: after.Tool, ID: after.ID, Args: after.Args.Value}
		for k := range events {
			before := &events[k]
			if before.Name != pre && before.Name != permission {
				continue
			}
			if !after.Exact && after.ID == "" || !matches(r, *before) {
				continue
			}
			if before.Name == permission {
				e.approval = before
				continue
			}
			if used[k] || e.before != nil {
				return nil, false
			}
			used[k] = true
			e.before = before
		}
		tool := execution(r, e, nil, after.At)
		tool.Arguments = after.Args
		tools = append(tools, tool)
	}
	for i, e := range events {
		if e.Name == pre && !used[i] {
			return nil, false
		}
	}
	return tools, true
}
