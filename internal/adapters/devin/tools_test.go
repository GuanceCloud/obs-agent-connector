package devin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func TestToolFailuresAndEdges(t *testing.T) {
	for _, tc := range []struct{ ext, status string }{
		{`{"chisel/tool_result_meta":{"success":false,"failure_reason":"ToolError"}}`, "tool_error"},
		{`{"chisel/terminal_output":{"exit":{"exit_code":7}}}`, "command_failed"},
		{`{"chisel/tool_result_meta":{"failure_reason":"ValidationError"}}`, "validation_error"},
		{`{"chisel/tool_result_meta":{"failure_reason":{"Rejected":{"interactive":false}}}}`, "rejected"},
		{`{"chisel/tool_result_meta":{"failure_reason":"Canceled"}}`, "cancelled"},
	} {
		var m message
		if err := json.Unmarshal([]byte(tc.ext), &m.Meta.Extensions); err != nil {
			t.Fatal(err)
		}
		tool := execution(request{Name: "exec", Args: object{"command": "help"}}, evidence{approval: &event{}}, &m, 0)
		if tool.ErrorType != tc.status || tool.Status != "error" || tool.Command != "help" || tool.Result != nil {
			t.Fatal(tc, tool)
		}
		if tc.status != "rejected" && tool.ExtraAttributes["devin.approval_decision"] != nil {
			t.Fatal("inferred approval")
		}
	}
	for _, r := range []request{
		{Name: "read", Args: object{"path": "../SKILL.md"}},
		{Name: "exec", Args: object{"command": "list skills"}},
		{Name: "skill", Args: object{"name": "../../wrong"}},
		{Name: "run_subagent"}, {Name: "mcp__demo__tool"}, {Name: "mcp_call_tool"},
	} {
		yes := true
		tool := execution(r, evidence{after: &event{Success: &yes}}, nil, 0)
		if tool.Skill != nil || tool.ExtraAttributes["devin.subagent_id"] != nil {
			t.Fatal(r)
		}
		if strings.HasPrefix(r.Name, "mcp") && tool.ExtraAttributes["devin.mcp"] != true {
			t.Fatal(r)
		}
	}
	child := message{}
	child.Meta.Extensions = object{"subagent/agent_id": "child"}
	tool := execution(request{Name: "run_subagent"}, evidence{}, &child, 0)
	if tool.ExtraAttributes["devin.subagent_id"] != "child" {
		t.Fatal(tool)
	}
}

func TestMissingPostOrID(t *testing.T) {
	for _, value := range []any{nil, false, float64(0), ""} {
		turn := model.Turn{}
		responses, _ := toolsForCall(&turn, "origin", 10, []request{{ID: "id", Name: "read"}, {Name: "exec"}}, []message{{CallID: "id", Content: value}, {Content: "orphan"}}, nil)
		if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].ResultStatus != "unknown" || turn.ToolCalls[0].Result != value {
			t.Fatal(turn.ToolCalls)
		}
		if value == nil && len(responses) != 0 || value != nil && len(responses) != 1 {
			t.Fatal(responses)
		}
	}
	r := request{ID: "id", Name: "read", Args: object{"path": "a"}}
	e := event{Name: post, ID: "id", Tool: "read", Exact: true}
	e.Args.Value = object{"path": "b"}
	if matches(r, e) {
		t.Fatal("contradictory arguments")
	}
	e.ID = ""
	e.Exact = false
	e.Args.Value = r.Args
	if matches(r, e) {
		t.Fatal("redaction collision")
	}
}

func TestTerminalEvidence(t *testing.T) {
	for _, status := range []string{"cancelled", "error", "unset", "internal", "unclosed", "canceled-tool", "late-pre"} {
		t.Run(status, func(t *testing.T) {
			sandbox(t, `{}`)
			db := fixtureDB(t)
			row(t, db, 1, userRow)
			j := sample()
			switch status {
			case "internal":
				row(t, db, 2, strings.Replace(answerRow, "gpt-5", "summarizer", 1))
			case "unclosed", "canceled-tool":
				row(t, db, 2, callsRow)
				if status == "canceled-tool" {
					row(t, db, 3, `{"message_id":"r","role":"tool","tool_call_id":"read_12","metadata":{"extensions":{"chisel/tool_result_meta":{"failure_reason":"Canceled"}}}}`)
				}
			case "late-pre":
				row(t, db, 2, answerRow)
				j.Events = append(j.Events, event{Name: pre, At: j.Events[1].At + 1, Tool: "read"})
			default:
				row(t, db, 2, strings.Replace(answerRow, "stop", status, 1))
			}
			rows, err := readSession(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := normalize(j, rows, false)
			switch status {
			case "cancelled", "canceled-tool":
				if err != nil || turn.FinalStatus != model.FinalStatusCancelled {
					t.Fatal(err)
				}
			case "error":
				if err != nil || turn.ErrorType != "model_error" {
					t.Fatal(err)
				}
			default:
				if err == nil {
					t.Fatal("premature completion")
				}
			}
		})
	}
}

func TestPostPreservesEmptyResult(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	c := cfg.collector()
	for _, value := range []any{nil, false, float64(0), ""} {
		after := event{Name: post, Output: c.Prepare(privacy.ToolResults, privacy.Result, value)}
		tool := execution(request{Name: "read"}, evidence{after: &after}, nil, 123)
		if privacy.SourceValue(tool.Result) != value || tool.ResultStatus != "unknown" {
			t.Fatalf("lost result %#v", value)
		}
	}
}
