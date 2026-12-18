package receiver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func cachedInteractionTurn(index int) model.Turn {
	return model.Turn{AgentRuntime: target.CLI, SessionID: "memory-session", ExtraAttributes: map[string]any{
		"copilot.interaction.association": "explicit", "github.copilot.interaction_id": fmt.Sprintf("%032x", index+1),
	}}
}

func cachedInteractionEntry(index int, now time.Time) *interactionInput {
	entry := &interactionInput{Messages: []byte(interactionMessages(strings.Repeat("safe", 64))), Preview: strings.Repeat("safe", 64), Length: 256,
		Trace: fmt.Sprintf("%032x", index+1), Span: fmt.Sprintf("%016x", index+1), Received: now, Expires: now.Add(interactionInputTTL), Fingerprint: sha256.Sum256([]byte(fmt.Sprint(index)))}
	return entry
}

func TestInteractionInputCacheSharesMemoryBudgetAndExpires(t *testing.T) {
	now := time.Unix(1800000000, 0)
	r := openTest(t, processorOptions{Config: interactionConfig(target.CLI), MemoryMaxBytes: 64 << 10, Now: func() time.Time { return now }})
	for i := 0; i < 40; i++ {
		turn := cachedInteractionTurn(i)
		key, _ := r.interactionKey(turn)
		entry := cachedInteractionEntry(i, now.Add(time.Duration(i)*time.Millisecond))
		entry.Bytes = interactionEntryBytes(key, entry)
		r.rememberInteractionInputLocked(turn, entry, now)
		if r.interactionBytes > r.o.MemoryMaxBytes/8 || r.used != r.interactionBytes {
			t.Fatal("cache exceeded or escaped the shared accounting", r.used, r.interactionBytes)
		}
	}
	first, _ := r.interactionKey(cachedInteractionTurn(0))
	last, _ := r.interactionKey(cachedInteractionTurn(39))
	if r.interactionInputs[first] != nil || r.interactionInputs[last] == nil {
		t.Fatal("bounded cache did not evict oldest input first")
	}
	before := r.interactionBytes
	if r.makeRoomLocked(r.o.MemoryMaxBytes+1, 0, nil) || r.interactionBytes != before {
		t.Fatal("an impossible admission destroyed advisory state")
	}
	if !r.makeRoomLocked(r.o.MemoryMaxBytes-before/2, 0, nil) || r.interactionBytes >= before {
		t.Fatal("native admission did not reclaim optional cache first")
	}
	now = now.Add(interactionInputTTL + time.Second)
	r.collectExpiredLocked(now)
	if r.used != 0 || r.interactionBytes != 0 || len(r.interactionInputs) != 0 {
		t.Fatal("expired cache retained accounted memory", r.used, r.interactionBytes)
	}
}

func TestInteractionInputCacheCloseReleasesBodiesWithoutWaitingForTTL(t *testing.T) {
	now := time.Now()
	p := newProcessor(processorOptions{Config: interactionConfig(target.CLI), SettleDelay: -1}, false)
	turn := cachedInteractionTurn(0)
	key, _ := p.engine.interactionKey(turn)
	entry := cachedInteractionEntry(0, now)
	entry.Bytes = interactionEntryBytes(key, entry)
	p.engine.rememberInteractionInputLocked(turn, entry, now)
	if p.Stats().MemoryBytes != entry.Bytes {
		t.Fatal("public memory statistics omitted cached input")
	}
	go p.work()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if p.engine.used != 0 || len(p.engine.interactionInputs) != 0 || p.engine.interactionBytes != 0 {
		t.Fatal("shutdown retained input content until its TTL")
	}
}

func TestInteractionInputRejectsAmbiguousUserTextContainers(t *testing.T) {
	for _, message := range []map[string]any{
		{"role": "user", "content": "hidden", "parts": []any{map[string]any{"type": "text", "content": "visible"}}},
		{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "visible", "text": "hidden"}}},
		{"role": "user", "content": []any{map[string]any{"type": "text", "content": "visible", "text": "hidden"}}},
	} {
		if _, accepted := interactionUserText([]any{message}); accepted {
			t.Fatal("an ambiguous user-message field was accepted for reuse")
		}
	}
}

func TestInteractionInputAmbiguousSourceNeverCachesMessageBody(t *testing.T) {
	for _, message := range []map[string]any{
		{"role": "user", "content": "uncertain-body", "parts": []any{map[string]any{"type": "text", "content": "question"}}},
		{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "question", "text": "uncertain-body"}}},
	} {
		now := time.Unix(1800000000, 0)
		p := interactionProcessor(t, interactionConfig(target.CLI), &now, nil)
		input := string(encoded([]any{message}))
		ancestryProcess(t, p, "application/json", interactionPacket(t, target.CLI, testTrace, "session-1", interactionID, &input, true))
		ancestryPrepare(t, p, 4)
		for _, entry := range p.engine.interactionInputs {
			if !entry.Blocked || len(entry.Messages) != 0 || entry.Preview != "" {
				t.Fatal("ambiguous body was retained for reuse")
			}
		}
		ancestryProcess(t, p, "application/json", interactionPacket(t, target.CLI, interactionTrace, "session-1", interactionID, nil, false))
		ancestryPrepare(t, p, 4)
		if root := interactionRoot(t, p, interactionTrace); stringAttr(root, "copilot.input.state") != "missing" || stringAttr(root, "input_preview") != "" {
			t.Fatal("an ambiguous source body was used as a user question")
		}
	}
}
