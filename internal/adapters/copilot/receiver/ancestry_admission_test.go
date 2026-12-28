package receiver

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

func TestAncestryDoesNotLinkToRefusedParentBatch(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
			ancestryProcess(t, p, "application/json", ancestryParentPacket(t, name))
			budget := p.engine.o.MemoryMaxBytes
			// Ingress fits, but the normalized parent payload cannot enter the queue.
			p.engine.o.MemoryMaxBytes = 1
			ancestryPrepare(t, p, 1)
			if len(p.engine.batches) != 0 || p.Stats().DroppedBatches != 1 {
				t.Fatal("parent batch was not refused by the normalization budget")
			}
			for _, id := range []string{ancestryMain.root, ancestryMain.chat, ancestryMain.tool} {
				if p.engine.seen[testTrace+"/"+id].NormalizedTrace != "" {
					t.Fatal("a refused output span was cached as admitted")
				}
			}
			p.engine.o.MemoryMaxBytes = budget
			assertUnadmittedAncestryFallback(t, p, &now)
		})
	}
}

func TestAncestryDoesNotLinkToFilteredParentTool(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
			packet, spans := processorJSON(t, ancestryParentPacket(t, name))
			addProcessorAttr(spans[2].(map[string]any), "github.copilot.request.type", "title")
			ancestryProcess(t, p, "application/json", encoded(packet))
			ancestryPrepare(t, p, 1)
			parent := ancestryByID(t, p)
			if len(parent) != 2 || parent[ancestryMain.root].Name != "invoke_agent" {
				t.Fatal("expected the native tool to be filtered from the admitted parent")
			}
			if _, emitted := parent[ancestryMain.tool]; emitted {
				t.Fatal("classified internal tool was exported")
			}
			assertUnadmittedAncestryFallback(t, p, &now)
		})
	}
}

func assertUnadmittedAncestryFallback(t *testing.T, p *Processor, now *time.Time) {
	t.Helper()
	if p.engine.seen[testTrace+"/"+ancestryMain.tool].NormalizedTrace != "" {
		t.Fatal("unadmitted parent was cached as an output span")
	}
	before := len(p.engine.batches)
	child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
	ancestryProcess(t, p, "application/json", child)
	ancestryPrepare(t, p, 1)
	if len(p.engine.batches) != before {
		t.Fatal("child linked to a native parent that was never admitted")
	}
	*now = now.Add(31 * time.Second)
	ancestryPrepare(t, p, 1)
	root := ancestryByID(t, p)[ancestryChild.root]
	if root.Name != "invoke_agent" || hex.EncodeToString(root.ParentSpanID) != ancestryMain.tool {
		t.Fatal("unavailable parent was detached instead of being retained as native evidence")
	}
	if stringAttr(root, "copilot.parent.resolution") != "unresolved" || stringAttr(root, "copilot.native.parent_span_id") != ancestryMain.tool {
		t.Fatal("fallback lost its native causal link or unresolved marker")
	}
}
