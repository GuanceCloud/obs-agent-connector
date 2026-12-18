package receiver

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

func TestLateOldSessionBodyDoesNotDisplacePendingNewSession(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }})
			ancestryProcess(t, p, "application/json", ancestryParentPacket(t, name))
			ancestryPrepare(t, p, 1)
			pending := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
			pendingTrace := "22222222222222222222222222222222"
			pending = bytes.ReplaceAll(pending, []byte(testTrace), []byte(pendingTrace))
			ancestryProcess(t, p, "application/json", pending)
			ancestryPrepare(t, p, 1)
			p.engine.o.MemoryMaxBytes = p.engine.used + identityBytes
			packet, spans := processorJSON(t, ancestrySubset(t, nativeRequest(true), 2))
			late := spans[0].(map[string]any)
			late["spanId"] = "9999999999999999"
			addProcessorAttr(late, "gen_ai.tool.call.result", strings.Repeat("late-body", 100))
			if err := p.Process(context.Background(), "traces", "application/json", encoded(packet)); !errors.Is(err, ErrCapacity) {
				t.Fatal("oversized late operation was not refused", err)
			}
			if p.Stats().EvictedTraces != 0 || p.engine.traces[pendingTrace] == nil {
				t.Fatal("discarded late payload displaced a waiting new Session")
			}
			if p.engine.used > p.engine.o.MemoryMaxBytes {
				t.Fatal("late-span identity exceeded the unchanged memory budget")
			}
		})
	}
}
