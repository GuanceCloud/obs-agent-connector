package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/omp/parse"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

// Parent roots and delegate tools must have stable IDs: a background child can
// finish after its parent's upload, in a different collector process.
func identityID(session, turn, kind, call string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s", session, turn, kind, call)))
	return hex.EncodeToString(sum[:8])
}

func linkedSpans(turn model.Turn, snapshot parse.Snapshot) []model.Span {
	turn.TraceID = snapshot.TraceID
	turn.RootSpanID = identityID(turn.SessionID, turn.TurnID, "root", "")
	for index := range turn.ToolCalls {
		if call := &turn.ToolCalls[index]; call.CallID != "" {
			call.SpanID = identityID(turn.SessionID, turn.TurnID, "tool", call.CallID)
		}
	}
	if parent := snapshot.Parent; parent != nil {
		turn.ParentSpanID = identityID(parent.SessionID, parent.TurnID, "tool", parent.ToolCallID)
	}
	return buildSpans(turn)
}
