package receiver

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

func waitCapacityPacket(t *testing.T, body []byte, trace, session string) []byte {
	t.Helper()
	body = bytes.ReplaceAll(body, []byte(testTrace), []byte(trace))
	return bytes.ReplaceAll(body, []byte("session-1"), []byte(session))
}

func waitCapacityChild(t *testing.T, trace, session string) []byte {
	t.Helper()
	return waitCapacityPacket(t, ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}}), trace, session)
}

func waitCapacityProcessor(t *testing.T, name string, now *time.Time) *Processor {
	t.Helper()
	cfg := fakeConfig()
	cfg.Target = name
	return processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return *now }})
}

func TestWaitCapacityDefaultThirtyMinutesPreservesLateParents(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, delay := range []time.Duration{35 * time.Second, 15 * time.Minute, 29 * time.Minute} {
				t.Run(fmt.Sprintf("%s/%s/%s", name, media, delay), func(t *testing.T) {
					now := time.Unix(1800000000, 0)
					p := waitCapacityProcessor(t, name, &now)
					if p.engine.o.AncestryWait != 30*time.Minute || p.engine.o.IncompleteTTL < 30*time.Minute {
						t.Fatal("the old short ancestry or incomplete-data expiry remains active", p.engine.o)
					}
					ancestryProcess(t, p, media, waitCapacityChild(t, testTrace, "session-late"))
					ancestryPrepare(t, p, 1)
					now = now.Add(delay)
					ancestryPrepare(t, p, 2)
					if len(p.engine.batches) != 0 || len(p.engine.traces) != 1 {
						t.Fatal("a normally delayed parent caused early detachment or data expiry")
					}
					parent := waitCapacityPacket(t, ancestryParentPacket(t, name), testTrace, "session-late")
					ancestryProcess(t, p, media, parent)
					ancestryPrepare(t, p, 6)
					spans := ancestryByID(t, p)
					root, child := spans[ancestryMain.root], spans[ancestryChild.root]
					if len(spans) != 6 || !bytes.Equal(root.TraceID, child.TraceID) || hex.EncodeToString(child.ParentSpanID) != ancestryMain.tool {
						t.Fatal("the delayed child did not join its real parent")
					}
					ancestryUsage(t, p, 2)
				})
			}
		}
	}
}

func TestWaitCapacityThirtyMinuteExpiryDistinguishesCompleteAndIncomplete(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/complete=%t", name, complete), func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				p := waitCapacityProcessor(t, name, &now)
				body := ancestrySubset(t, nativeRequest(true), 1)
				if complete {
					body = waitCapacityChild(t, testTrace, "session-timeout")
				}
				ancestryProcess(t, p, "application/json", body)
				ancestryPrepare(t, p, 1)
				now = now.Add(30*time.Minute - time.Second)
				ancestryPrepare(t, p, 2)
				if len(p.engine.batches) != 0 || len(p.engine.traces) != 1 {
					t.Fatal("data was expired before its thirty-minute deadline")
				}
				now = now.Add(time.Second)
				ancestryPrepare(t, p, 4)
				if len(p.engine.traces) != 0 {
					t.Fatal("expired native records remain buffered")
				}
				spans := ancestryByID(t, p)
				if complete {
					child := spans[ancestryChild.root]
					if len(spans) != 3 || hex.EncodeToString(child.ParentSpanID) != ancestryMain.tool || stringAttr(child, "copilot.parent.resolution") != "unresolved" {
						t.Fatal("completed child expired without its marked native ancestry")
					}
					ancestryUsage(t, p, 1)
				} else if len(spans) != 0 || p.engine.stats.IncompleteSpans.Load() != 1 {
					t.Fatal("incomplete invocation was fabricated or not counted as expired")
				}
			})
		}
	}
}

func TestWaitCapacityOldSessionIsEvictedForNewSession(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				p := waitCapacityProcessor(t, name, &now)
				ancestryProcess(t, p, media, waitCapacityChild(t, testTrace, "session-old"))
				ancestryPrepare(t, p, 1)
				budget := p.engine.used
				p.engine.o.MemoryMaxBytes = budget
				now = now.Add(time.Minute)
				freshTrace := "22222222222222222222222222222222"
				ancestryProcess(t, p, media, waitCapacityChild(t, freshTrace, "session-new"))
				if p.engine.traces[testTrace] != nil || p.engine.traces[freshTrace] == nil {
					t.Fatal("old session prevented new session admission")
				}
				if p.engine.used > budget || len(p.engine.seen) > p.engine.o.MaxIdentities {
					t.Fatal("eviction exceeded the original memory or identity budget")
				}
				if p.Stats().EvictedTraces != 1 || p.Stats().EvictedSpans != 3 {
					t.Fatal("capacity eviction did not report the discarded old data", p.Stats())
				}
				for id := range p.engine.seen {
					if strings.HasPrefix(id, testTrace+"/") {
						t.Fatal("evicted pending identities still occupy the admission budget")
					}
				}
			})
		}
	}
}

func TestWaitCapacityEvictsByFirstArrivalRatherThanLastActivity(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := waitCapacityProcessor(t, name, &now)
			older := waitCapacityChild(t, testTrace, "session-one")
			second := "22222222222222222222222222222222"
			third := "33333333333333333333333333333333"
			ancestryProcess(t, p, "application/json", older)
			now = now.Add(time.Second)
			ancestryProcess(t, p, "application/json", waitCapacityChild(t, second, "session-two"))
			now = now.Add(time.Second)
			packet, spans := processorJSON(t, older)
			tool := spans[2].(map[string]any)
			tool["spanId"] = "9090909090909090"
			packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = []any{tool}
			ancestryProcess(t, p, "application/json", encoded(packet))
			if !p.engine.traces[testTrace].Last.After(p.engine.traces[second].Last) {
				t.Fatal("fixture failed to refresh the older trace")
			}
			p.engine.o.MemoryMaxBytes = p.engine.used
			now = now.Add(time.Second)
			ancestryProcess(t, p, "application/json", waitCapacityChild(t, third, "session-new"))
			if p.engine.traces[testTrace] != nil || p.engine.traces[second] == nil || p.engine.traces[third] == nil {
				t.Fatal("capacity eviction did not choose the oldest first arrival")
			}
			if p.Stats().EvictedSpans != 4 || p.Stats().EvictedTraces != 1 {
				t.Fatal("eviction did not discard one whole oldest trace", p.Stats())
			}
		})
	}
}

func TestWaitCapacityNewSessionStillNormalizesAfterOldWaitingDataFillsMemory(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := waitCapacityProcessor(t, name, &now)
			packet, spans := processorJSON(t, waitCapacityChild(t, testTrace, "session-old"))
			addProcessorAttr(spans[1].(map[string]any), "gen_ai.output.messages", strings.Repeat("pending", 16384))
			ancestryProcess(t, p, "application/json", encoded(packet))
			ancestryPrepare(t, p, 1)
			p.engine.o.MemoryMaxBytes = p.engine.used
			now = now.Add(time.Second)
			fresh := "22222222222222222222222222222222"
			parent := waitCapacityPacket(t, ancestryParentPacket(t, name), fresh, "session-new")
			ancestryProcess(t, p, "application/json", parent)
			ancestryPrepare(t, p, 4)
			if len(ancestryByID(t, p)) != 3 || p.Stats().EvictedTraces != 1 || len(p.engine.traces) != 0 {
				t.Fatal("old waiting data prevented a fresh complete session from being normalized", p.Stats())
			}
			ancestryUsage(t, p, 1)
		})
	}
}

func TestWaitCapacityOversizedRequestDoesNotEvictExistingData(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := waitCapacityProcessor(t, target.CLI, &now)
	ancestryProcess(t, p, "application/json", waitCapacityChild(t, testTrace, "session-old"))
	used, identities := p.engine.used, len(p.engine.seen)
	p.engine.o.MemoryMaxBytes = used
	packet, spans := processorJSON(t, waitCapacityChild(t, "22222222222222222222222222222222", "session-new"))
	addProcessorAttr(spans[1].(map[string]any), "gen_ai.output.messages", strings.Repeat("x", 8192))
	err := p.Process(context.Background(), "traces", "application/json", encoded(packet))
	if !errors.Is(err, ErrCapacity) || p.engine.used != used || len(p.engine.seen) != identities || p.engine.traces[testTrace] == nil || p.Stats().EvictedTraces != 0 {
		t.Fatal("intrinsically oversized request destroyed existing buffered data", err, p.Stats())
	}
}

func TestWaitCapacityEvictionDoesNotDiscardAdmittedUploadBatches(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := waitCapacityProcessor(t, target.CLI, &now)
	ancestryProcess(t, p, "application/json", waitCapacityPacket(t, nativeRequest(true), "33333333333333333333333333333333", "session-sent"))
	ancestryPrepare(t, p, 1)
	if len(p.engine.batches) != 1 {
		t.Fatal("fixture did not prepare an upload batch")
	}
	var admitted *batch
	for _, b := range p.engine.batches {
		admitted = b
	}
	ancestryProcess(t, p, "application/json", waitCapacityChild(t, testTrace, "session-old"))
	p.engine.o.MemoryMaxBytes = p.engine.used
	now = now.Add(time.Second)
	ancestryProcess(t, p, "application/json", waitCapacityChild(t, "22222222222222222222222222222222", "session-new"))
	if len(p.engine.batches) != 1 || p.engine.batches[admitted.ID] != admitted || p.Stats().EvictedTraces != 1 {
		t.Fatal("new data admission displaced an already prepared upload")
	}
}

func TestWaitCapacityIdentityLimitAlsoReleasesOldPendingData(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := waitCapacityProcessor(t, name, &now)
			p.engine.o.MaxIdentities = 3
			ancestryProcess(t, p, "application/json", waitCapacityChild(t, testTrace, "session-old"))
			now = now.Add(time.Second)
			fresh := "22222222222222222222222222222222"
			ancestryProcess(t, p, "application/json", waitCapacityChild(t, fresh, "session-new"))
			if len(p.engine.seen) != 3 || p.engine.traces[fresh] == nil || p.engine.traces[testTrace] != nil || p.Stats().EvictedTraces != 1 {
				t.Fatal("old pending identities blocked a new session", p.Stats())
			}
		})
	}
}
