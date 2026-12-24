package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func TestContentAndCategoryControls(t *testing.T) {
	for _, tc := range []struct {
		mode          string
		args, results bool
	}{
		{"full", true, true}, {"preview", true, true}, {"preview", false, true}, {"preview", true, false}, {"preview", false, false}, {"none", false, false},
	} {
		t.Run(fmt.Sprintf("%s/%t/%t", tc.mode, tc.args, tc.results), func(t *testing.T) {
			cfg := sandbox(t, fmt.Sprintf(`{"enabled":true,"captureContent":%q}`, tc.mode))
			data := fmt.Sprintf(`{"privacy":{"defaults":{"categories":{"toolArguments":%t,"toolResults":%t}}}}`, tc.args, tc.results)
			if err := os.WriteFile(filepath.Join(cfg.root, "..", "config.json"), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			c := cfg.collector()
			fixtureRows(t)
			rows, err := readSession(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := normalize(sample(), rows, false)
			if err != nil {
				t.Fatal(err)
			}
			batch := encode(turn, cfg, c, "session")
			if len(batch.Trace) == 0 || bytes.Contains(batch.Trace, []byte("maskedFixture")) {
				t.Fatal("unfiltered trace")
			}
			for marker, want := range map[string]bool{"second": tc.args, "firstResult": tc.results, "skillResult": tc.results, "question": tc.mode != "none"} {
				if bytes.Contains(batch.Trace, []byte(marker)) != want {
					t.Fatal(marker, want)
				}
			}
			_, e, ok := parse(post, strings.NewReader(`{"hook_event_name":"PostToolUse","session_id":"s","prompt_id":"p","tool_name":"read","tool_input":{"path":"second","inner":[{"password":"maskedFixture"}]},"tool_response":{"error":"Bearer maskedFixture","output":{"cookie":"maskedFixture","ok":"firstResult"}}}`), c)
			raw, _ := json.Marshal(e)
			if !ok || e.Exact || bytes.Contains(raw, []byte("maskedFixture")) || bytes.Contains(raw, []byte("second")) != tc.args || bytes.Contains(raw, []byte("firstResult")) != tc.results {
				t.Fatal("journal content")
			}
		})
	}
}

func TestRedactBeforeClip(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	c := cfg.collector()
	for _, maxChars := range []int{20000, 350} {
		c.MaxChars = maxChars
		body := strings.Repeat("a", maxChars-13) + " password=maskedFixture" + strings.Repeat("b", 100)
		safe := text(c.Prepare(privacy.UserInput, privacy.InputText, body).Value)
		if len(safe) <= 256 || len(safe) > maxChars || strings.Contains(safe, "mas") {
			t.Fatal("clipping before redaction", len(safe))
		}
	}
}
func TestNoArgumentFingerprint(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true,"captureContent":"none"}`)
	c := cfg.collector()
	var last []byte
	for _, v := range []string{"one", "two"} {
		_, e, ok := parse(pre, strings.NewReader(fmt.Sprintf(`{"hook_event_name":"PreToolUse","session_id":"s","prompt_id":"p","tool_name":"read","tool_input":{"path":%q}}`, v)), c)
		e.At = 0
		b, _ := json.Marshal(e)
		if !ok || e.Exact || last != nil && !bytes.Equal(b, last) {
			t.Fatal("stored argument correlation")
		}
		last = b
	}
}

func TestSuppressedUserInputUsesCommitBoundary(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true,"captureContent":"none"}`)
	c := cfg.collector()
	db := fixtureDB(t)
	_, e, ok := parse(submit, strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"s","prompt_id":"p","prompt":"question","source":"user"}`), c)
	if !ok || e.Output.Value != nil || e.Exact {
		t.Fatal("suppression")
	}
	j := sample()
	j.Events[0] = e
	row(t, db, 1, userRow)
	row(t, db, 2, answerRow)
	turn, _, err := stable(j, 0)
	if err != nil || len(turn.LLMCalls) != 1 {
		t.Fatal("committed turn lost", err)
	}
	j.Events[0].At = time.Now().Add(-time.Hour).UnixNano()
	if _, _, err = stable(j, 0); err == nil {
		t.Fatal("old submission")
	}
}
