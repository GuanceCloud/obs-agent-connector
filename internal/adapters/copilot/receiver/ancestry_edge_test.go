package receiver

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

func TestAncestryMissingParentModelAppendsWithoutRootReplay(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }})
			parent := ancestryParentPacket(t, name)
			initial := ancestrySubset(t, parent, 0, 2)
			if name == target.VSCode {
				initial = ancestrySubset(t, parent, 0, 2, 3)
			}
			ancestryProcess(t, p, "application/json", initial)
			child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
			ancestryProcess(t, p, "application/json", child)
			ancestryPrepare(t, p, 3)
			if len(ancestryByID(t, p)) != 1 {
				t.Fatal("completed native root was blocked by an unexported model call")
			}
			now = now.Add(time.Second)
			ancestryProcess(t, p, "application/json", parent)
			ancestryPrepare(t, p, 5)
			spans := ancestryByID(t, p)
			if len(spans) != 6 || !bytes.Equal(spans[ancestryMain.root].TraceID, spans[ancestryChild.root].TraceID) {
				t.Fatal("late parent model call did not release its child")
			}
		})
	}
}

func TestAncestryWaitIsNotExtendedByDuplicatePacketsAndStaysWithinCapacity(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := processorForTest(t, processorOptions{Config: fakeConfig(), Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
	child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
	ancestryProcess(t, p, "application/json", child)
	ancestryPrepare(t, p, 1)
	used := p.engine.used
	p.engine.o.MemoryMaxBytes = used
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); !errors.Is(err, ErrCapacity) {
		t.Fatal("pending ancestry bypassed bounded request admission", err)
	}
	if p.engine.used != used || len(p.engine.seen) != 3 {
		t.Fatal("refused request changed memory ownership")
	}
	p.engine.o.MemoryMaxBytes = 16 << 20
	for i := 0; i < 3; i++ {
		now = now.Add(10 * time.Second)
		ancestryProcess(t, p, "application/json", child)
		ancestryPrepare(t, p, 2)
	}
	if spans := ancestryByID(t, p); len(spans) != 3 || hex.EncodeToString(spans[ancestryChild.root].ParentSpanID) != ancestryMain.tool {
		t.Fatal("duplicate exports extended the wait or detached native ancestry")
	}
}
