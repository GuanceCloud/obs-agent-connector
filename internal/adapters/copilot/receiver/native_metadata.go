package receiver

import (
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

// Association is metadata only. It never changes a Trace ID, parent or body.
// Only this invocation's explicit producer values can annotate its root.
func annotateNativeInteraction(turn *model.Turn, root native.Record) {
	delete(turn.ExtraAttributes, "github.copilot.interaction_id")
	values := map[string]bool{}
	invalid := false
	add := func(value any) {
		if value == nil || value == "" {
			return
		}
		id, ok := value.(string)
		if !ok || len(id) > 36 || !validID(strings.ReplaceAll(id, "-", ""), 16) {
			invalid = true
			return
		}
		values[id] = true
	}
	add(root.Attributes["github.copilot.interaction_id"])
	for _, event := range root.Events {
		if event.Name == "github.copilot.user.message" {
			add(event.Attributes["github.copilot.user.message.interaction_id"])
		}
	}
	for _, call := range turn.LLMCalls {
		add(call.ExtraAttributes["github.copilot.interaction_id"])
	}
	state := "unavailable"
	if invalid {
		state = "invalid"
	} else if len(values) > 1 {
		state = "conflict"
	} else if len(values) == 1 {
		state = "explicit"
		for id := range values {
			turn.ExtraAttributes["github.copilot.interaction_id"] = id
		}
	}
	turn.ExtraAttributes["copilot.interaction.association"] = state
}
