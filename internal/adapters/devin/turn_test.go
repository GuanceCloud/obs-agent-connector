package devin

import (
	"context"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func sample() journal {
	at := time.Now().UnixNano()
	j := journal{Session: "s", Prompt: "p", Events: []event{{Name: submit, At: at, Exact: true, Surface: "cli"}, {Name: stop, At: at + 10000000, Exact: true, Surface: "cli"}}}
	j.Events[0].Output.Observed = true
	j.Events[0].Output.Value = "question"
	j.Events[1].Output.Observed = true
	j.Events[1].Output.Value = "answer"
	return j
}
func TestBranchAndReplay(t *testing.T) {
	sandbox(t, `{}`)
	db := fixtureDB(t)
	j := sample()
	row(t, db, 1, userRow)
	row(t, db, 2, `{"message_id":"internal","role":"assistant","metadata":{"generation_model":"compactor","metrics":{"input_tokens":3000}}}`)
	row(t, db, 3, userRow)
	if _, err := db.Exec(`UPDATE message_nodes SET metadata='{"extensions":{"compact/prior_node_ids":[1]}}' WHERE row_id=3`); err != nil {
		t.Fatal(err)
	}
	row(t, db, 4, answerRow)
	row(t, db, 5, `{"message_id":"rewrite","role":"assistant","content":"answer","metadata":{"request_id":"final","metrics":{"output_tokens":7}}}`)
	row(t, db, 6, `{"message_id":"next","role":"user","content":"next","metadata":{"is_user_input":true}}`)
	row(t, db, 7, `{"message_id":"again","role":"assistant","content":"other","metadata":{"metrics":{"output_tokens":99}}}`)
	row(t, db, 8, "{")
	rows, err := readSession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := normalize(j, rows, false)
	if err != nil || len(turn.LLMCalls) != 1 || turn.LLMCalls[0].Usage.OutputTokens != 7 || turn.LLMCalls[0].Usage.InputTokens != 10 || turn.OutputPreview != "answer" {
		t.Fatalf("replay: %v %#v", err, turn)
	}
	if _, err := normalize(j, rows[:2], false); err == nil {
		t.Fatal("early stop")
	}
	j.Events = j.Events[:1]
	if _, err := normalize(j, rows, false); err != nil {
		t.Fatal("missing stop recovery", err)
	}
	if _, err := normalize(j, nil, true); err == nil {
		t.Fatal("SessionEnd alone")
	}
}
func TestHookFallback(t *testing.T) {
	j := sample()
	j.Events[1].Surface = "desktop"
	turn, err := normalize(j, nil, true)
	if err != nil || turn.ExtraAttributes["devin_surface"] != nil || len(turn.LLMCalls) != 0 || turn.FinalStatus != model.FinalStatusCompleted {
		t.Fatal(err, turn)
	}
	j.Events = append(j.Events, event{Name: pre, Tool: "read", At: j.Events[0].At + 1})
	if _, err = normalize(j, nil, true); err == nil {
		t.Fatal("unclosed tool")
	}
}

func TestCrossTurnRequestRewrite(t *testing.T) {
	sandbox(t, `{}`)
	db := fixtureDB(t)
	row(t, db, 1, userRow)
	row(t, db, 2, answerRow)
	row(t, db, 3, `{"message_id":"later","role":"user","content":"followup","metadata":{"is_user_input":true}}`)
	row(t, db, 4, `{"message_id":"rewrite","role":"assistant","content":"stale","metadata":{"request_id":"final","finish_reason":"stop","metrics":{"output_tokens":200}}}`)
	row(t, db, 5, `{"message_id":"last","role":"assistant","content":"answer","metadata":{"request_id":"fresh","finish_reason":"stop","metrics":{"output_tokens":3}}}`)
	j := sample()
	j.Events[0].Output.Value = "followup"
	turn, _, err := stable(j, 0)
	if err != nil || len(turn.LLMCalls) != 1 || turn.LLMCalls[0].Usage.OutputTokens != 3 {
		t.Fatal(err, "cross-turn token replay")
	}
}

func TestForeignSessionsAndEmptyPrompts(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	db := fixtureDB(t)
	row(t, db, 1, userRow)
	row(t, db, 2, answerRow)
	for _, backend := range []string{"cloud", "remote", "cascade"} {
		if _, err := db.Exec("UPDATE sessions SET backend_type=?", backend); err != nil {
			t.Fatal(err)
		}
		if _, err := readSession(context.Background(), "s"); err != errExcluded {
			t.Fatal(backend, err)
		}
	}
	t.Setenv("DEVIN_CLOUD_CONNECTOR_ID", "synthetic")
	run([]string{submit}, forbiddenReader{})
	if cfg.Enabled == false {
		t.Fatal("invalid setup")
	}
}
