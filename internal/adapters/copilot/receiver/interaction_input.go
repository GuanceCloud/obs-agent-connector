package receiver

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const (
	interactionInputTTL      = 30 * time.Minute
	interactionInputMax      = 512 << 10
	interactionInputEntryMax = 8 << 10
	interactionInputOverhead = 384
)

type interactionInputKey struct{ Target, Agent, Session, Interaction string }

type interactionInput struct {
	Messages          []byte
	Preview           string
	Length            int
	Trace, Span       string
	Fingerprint       [32]byte
	Expires, Received time.Time
	Bytes             int64
	Blocked           bool
}

type interactionInputSource struct {
	Fingerprint [32]byte
	Present     bool
	TextOnly    bool
}

// Source recognition occurs before filtering so two different questions that
// redact to the same string still conflict. Only a digest survives filtering.
func interactionSource(turn model.Turn) interactionInputSource {
	if turn.ExtraAttributes["copilot.invocation.trigger"] != "user" || turn.ExtraAttributes["copilot.input.state"] != "present" {
		return interactionInputSource{}
	}
	_, textOnly := interactionUserText(turn.InputMessages)
	return interactionInputSource{Present: true, TextOnly: textOnly, Fingerprint: sha256.Sum256(encoded(turn.InputMessages))}
}

func interactionMainRoot(turn model.Turn, root native.Record) bool {
	if turn.ParentSpanID != "" || turn.ParentToolCallID != "" || turn.ExtraAttributes["copilot.parent.resolution"] == "unresolved" || root.Name != "invoke_agent" {
		return false
	}
	// Both observed main and child invocations can be builtin. Named Agents,
	// custom Agents and unresolved native ancestry cannot supply main input.
	if nativeString(root.Attributes["gen_ai.agent.id"]) != "" || nativeString(root.Attributes["gen_ai.agent.name"]) != "" {
		return false
	}
	kind := nativeString(root.Attributes["github.copilot.agent.type"])
	return kind == "" || kind == "builtin"
}

func interactionUserTrigger(root native.Record) bool {
	user := false
	for _, event := range root.Events {
		if event.Name == "github.copilot.system.notification" {
			return false
		}
		if event.Name == "github.copilot.user.message" {
			if event.Attributes["github.copilot.user.message.source"] != "user" {
				return false
			}
			user = true
		}
	}
	return user
}

func interactionUserText(value any) (string, bool) {
	messages, ok := value.([]any)
	if !ok || len(messages) != 1 {
		return "", false
	}
	message, ok := messages[0].(map[string]any)
	if !ok || message["role"] != "user" {
		return "", false
	}
	for key := range message {
		if key != "role" && key != "parts" && key != "content" {
			return "", false
		}
	}
	content, hasParts := message["parts"]
	if _, hasContent := message["content"]; hasParts && hasContent {
		return "", false
	}
	if !hasParts {
		content = message["content"]
	}
	if text, ok := content.(string); ok {
		return text, strings.TrimSpace(text) != ""
	}
	parts, ok := content.([]any)
	if !ok || len(parts) == 0 {
		return "", false
	}
	var text []string
	for _, value := range parts {
		part, ok := value.(map[string]any)
		if !ok || part["type"] != "text" {
			return "", false
		}
		for key := range part {
			if key != "type" && key != "content" && key != "text" {
				return "", false
			}
		}
		if _, hasContent := part["content"]; hasContent {
			if _, hasText := part["text"]; hasText {
				return "", false
			}
		}
		body, ok := part["content"].(string)
		if !ok {
			body, ok = part["text"].(string)
		}
		if !ok {
			return "", false
		}
		text = append(text, body)
	}
	joined := strings.Join(text, "\n")
	return joined, strings.TrimSpace(joined) != ""
}

func (r *engine) interactionKey(turn model.Turn) (interactionInputKey, bool) {
	key := interactionInputKey{Target: r.cfg.Target, Agent: nativeString(r.cfg.ResourceAttributes["agent_id"]), Session: turn.SessionID}
	key.Interaction = nativeString(turn.ExtraAttributes["github.copilot.interaction_id"])
	if key.Target != turn.AgentRuntime || key.Agent == "" || len(key.Agent) > 256 || key.Session == "" || len(key.Session) > 512 || turn.ExtraAttributes["copilot.interaction.association"] != "explicit" || key.Interaction == "" {
		return interactionInputKey{}, false
	}
	return key, true
}

// associateInteractionInput runs after normal content filtering. Cached bytes
// and preview have already passed the identical policy and are never redacted
// twice or used to restore a source body removed by the destination policy.
func (r *engine) associateInteractionInput(turn *model.Turn, root native.Record, collector privacy.Collector, source interactionInputSource, received time.Time) *interactionInput {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.syncInteractionPrivacyLocked(collector.Revision())
	if !collector.Policy.Allows(collector.Mode, privacy.UserInput) || !interactionMainRoot(*turn, root) {
		return nil
	}
	key, ok := r.interactionKey(*turn)
	if !ok {
		return nil
	}
	if source.Present {
		entry := &interactionInput{Trace: turn.TraceID, Span: turn.RootSpanID, Fingerprint: source.Fingerprint, Received: received, Expires: received.Add(interactionInputTTL), Blocked: true}
		if text, safe := interactionUserText(turn.InputMessages); safe && source.TextOnly && interactionUserTrigger(root) && turn.ExtraAttributes["copilot.input.state"] == "present" && turn.InputPreview != "" && len(text)+len(turn.InputPreview) <= interactionInputEntryMax {
			entry.Messages, entry.Preview, entry.Length = encoded(turn.InputMessages), turn.InputPreview, utf8.RuneCountInString(text)
			entry.Blocked = false
		}
		entry.Bytes = interactionEntryBytes(key, entry)
		if entry.Bytes > interactionInputEntryMax {
			entry.Messages, entry.Preview, entry.Length, entry.Blocked = nil, "", 0, true
			entry.Bytes = interactionEntryBytes(key, entry)
		}
		return entry
	}
	if turn.ExtraAttributes["copilot.invocation.trigger"] != nil || turn.ExtraAttributes["copilot.input.state"] != "missing" || turn.InputMessages != nil || turn.InputPreview != "" {
		return nil
	}
	entry := r.interactionInputs[key]
	if entry == nil || entry.Blocked || !r.now().Before(entry.Expires) || (entry.Trace == turn.TraceID && entry.Span == turn.RootSpanID) {
		return nil
	}
	var messages any
	decoder := json.NewDecoder(bytes.NewReader(entry.Messages))
	decoder.UseNumber()
	if decoder.Decode(&messages) != nil {
		return nil
	}
	turn.InputMessages, turn.InputPreview, turn.InputLength = messages, entry.Preview, entry.Length
	turn.ExtraAttributes["copilot.input.state"] = "present"
	turn.ExtraAttributes["copilot.input.source"] = "interaction_user_input"
	turn.ExtraAttributes["copilot.input.native_state"] = "missing"
	turn.ExtraAttributes["copilot.input.source_trace_id"] = entry.Trace
	turn.ExtraAttributes["copilot.input.source_span_id"] = entry.Span
	turn.ExtraAttributes["copilot.input.normalization"] = "associated"
	turn.ExtraAttributes["copilot.input.reason"] = "same_interaction_user_input"
	delete(turn.ExtraAttributes, "copilot.input.missing_reason")
	delete(turn.ExtraAttributes, "copilot.input.template")
	return nil
}

func interactionEntryBytes(key interactionInputKey, entry *interactionInput) int64 {
	return int64(interactionInputOverhead + len(key.Target) + len(key.Agent) + len(key.Session) + len(key.Interaction) + len(entry.Messages) + len(entry.Preview) + len(entry.Trace) + len(entry.Span))
}

func (r *engine) syncInteractionPrivacyLocked(revision string) {
	if r.interactionPrivacy == revision {
		return
	}
	for key := range r.interactionInputs {
		r.deleteInteractionInputLocked(key)
	}
	r.interactionPrivacy = revision
}

func (r *engine) deleteInteractionInputLocked(key interactionInputKey) {
	if entry := r.interactionInputs[key]; entry != nil {
		r.used -= entry.Bytes
		r.interactionBytes -= entry.Bytes
		delete(r.interactionInputs, key)
		if len(r.interactionInputs) == 0 {
			r.interactionInputs = nil
		}
	}
}

func (r *engine) expireInteractionInputsLocked(now time.Time) {
	for key, entry := range r.interactionInputs {
		if !now.Before(entry.Expires) {
			r.deleteInteractionInputLocked(key)
		}
	}
}

func (r *engine) interactionVictimsLocked(bytes int64) ([]interactionInputKey, int64) {
	if r.used+bytes <= r.o.MemoryMaxBytes {
		return nil, 0
	}
	keys := r.orderedInteractionInputsLocked()
	var freed int64
	for i, key := range keys {
		freed += r.interactionInputs[key].Bytes
		if r.used+bytes-freed <= r.o.MemoryMaxBytes {
			return keys[:i+1], freed
		}
	}
	return keys, freed
}

func (r *engine) orderedInteractionInputsLocked() []interactionInputKey {
	keys := make([]interactionInputKey, 0, len(r.interactionInputs))
	for key := range r.interactionInputs {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := r.interactionInputs[keys[i]], r.interactionInputs[keys[j]]
		if !a.Received.Equal(b.Received) {
			return a.Received.Before(b.Received)
		}
		return a.Trace+"/"+a.Span < b.Trace+"/"+b.Span
	})
	return keys
}

// Retention is advisory: it cannot evict native records or queued uploads.
func (r *engine) rememberInteractionInputLocked(turn model.Turn, entry *interactionInput, now time.Time) {
	if entry == nil || !now.Before(entry.Expires) {
		return
	}
	key, ok := r.interactionKey(turn)
	if !ok {
		return
	}
	if prior := r.interactionInputs[key]; prior != nil {
		if prior.Blocked || prior.Fingerprint == entry.Fingerprint {
			return
		}
		// Retain an expiring, content-free conflict marker so a third source
		// cannot silently rehabilitate an ambiguous interaction.
		entry.Messages, entry.Preview, entry.Length, entry.Blocked = nil, "", 0, true
		entry.Received, entry.Expires = prior.Received, prior.Expires
		entry.Bytes = interactionEntryBytes(key, entry)
		r.deleteInteractionInputLocked(key)
	}
	limit := min(int64(interactionInputMax), r.o.MemoryMaxBytes/8)
	if entry.Bytes > limit {
		return
	}
	for _, victim := range r.orderedInteractionInputsLocked() {
		if r.interactionBytes+entry.Bytes <= limit && r.used+entry.Bytes <= r.o.MemoryMaxBytes {
			break
		}
		r.deleteInteractionInputLocked(victim)
	}
	if r.used+entry.Bytes > r.o.MemoryMaxBytes {
		return
	}
	if r.interactionInputs == nil {
		r.interactionInputs = map[interactionInputKey]*interactionInput{}
	}
	r.interactionInputs[key] = entry
	r.interactionBytes += entry.Bytes
	r.used += entry.Bytes
}

func recordHasUserInput(record native.Record) bool {
	if operation(record) != "invoke_agent" || record.Name != "invoke_agent" {
		return false
	}
	for _, event := range record.Events {
		if event.Name == "github.copilot.user.message" {
			return true
		}
	}
	return false
}
