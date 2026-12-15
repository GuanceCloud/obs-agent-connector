package privacy

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

// Prepared is a policy-filtered source value and its safe findings. A journal
// stores the revision separately and only exposes its values on a match.
type Prepared struct {
	// ExactArguments is local to preparation. A restored value alone cannot
	// prove that no rule matched or that the original was complete.
	ExactArguments bool   `json:"-"`
	Path           string `json:"path,omitempty"`
	revision       string
	Observed       bool      `json:"observed,omitempty"`
	Value          any       `json:"value,omitempty"`
	Findings       []Finding `json:"findings,omitempty"`
}

func (c Collector) Prepare(category Category, path string, value any) Prepared {
	options := contentOptions{legacy: true, positions: preserveArrayPositions, filterAttachments: true}
	var edited bool
	if category == ToolArguments {
		options.editMatched = &edited
	}
	safe, findings := c.Policy.applyContent(c.Mode, category, path, value, queueLimit(c.MaxChars), options)
	exact := category == ToolArguments && safe != nil && !edited && reflect.DeepEqual(value, safe)
	return Prepared{Path: path, Observed: SourceObserved(value), Value: safe, Findings: findings, ExactArguments: exact}
}

// Field identifies where an event field will appear in the collector.
type Field struct {
	Category Category
	Path     string
}

type JournalContent struct {
	PromptDigest string              `json:"prompt_digest,omitempty"`
	Revision     string              `json:"revision,omitempty"`
	Fields       map[string]Prepared `json:"fields,omitempty"`
}

// ProtectJournal keeps content separate from metadata. The caller owns the
// metadata allowlist and can copy identity or timing without inspecting text.
func (c Collector) ProtectJournal(payload map[string]any, schema map[string]Field) JournalContent {
	content := JournalContent{Revision: c.Revision()}
	for key, field := range schema {
		if value, ok := payload[key]; ok {
			if content.Fields == nil {
				content.Fields = make(map[string]Prepared)
			}
			content.Fields[key] = c.Prepare(field.Category, field.Path, value)
		}
	}
	return content
}

// OpenJournal restores only current policy content. Legacy fields can still
// be checked, but their older array positions may already have been lost.
func (c Collector) OpenJournal(content JournalContent, payload map[string]any, schema map[string]Field) JournalContent {
	if content.Revision == c.Revision() {
		return content
	}
	current := JournalContent{Revision: c.Revision(), PromptDigest: content.PromptDigest, Fields: make(map[string]Prepared)}
	if content.Revision == "" {
		for key, field := range schema {
			if value, ok := payload[key]; ok {
				safe, found := c.Policy.applyContent(c.Mode, field.Category, field.Path, value, queueLimit(c.MaxChars),
					contentOptions{legacy: true, positions: unknownArrayPositions, filterAttachments: true})
				current.Fields[key] = Prepared{Path: field.Path, Observed: SourceObserved(value), Value: safe, Findings: found}
			}
		}
	} else {
		for key, field := range content.Fields {
			current.Fields[key] = Prepared{Observed: field.Observed}
		}
	}
	return current
}

// CarryJournal prepares a journal entry for another disk-backed handoff.
// Remove legacy inline content even when it was readable under this policy.
func (c Collector) CarryJournal(content JournalContent, payload map[string]any, schema map[string]Field) (JournalContent, map[string]any) {
	return c.OpenJournal(content, payload, schema), journalMetadata(payload, schema)
}

// Payload restores the safe values a parser needs for its existing fallback
// logic. Source returns the same field with its findings for final export.
func (j JournalContent) Payload(metadata map[string]any, schema map[string]Field) map[string]any {
	payload := journalMetadata(metadata, schema)
	for key, field := range j.Fields {
		if field.Value != nil {
			payload[key] = field.Value
		}
	}
	return payload
}

func journalMetadata(payload map[string]any, schema map[string]Field) map[string]any {
	metadata := copyFields(payload)
	for key := range schema {
		delete(metadata, key)
	}
	return metadata
}

func (j JournalContent) Source(payload map[string]any, keys ...string) any {
	for _, key := range keys {
		if source, ok := j.Fields[key]; ok && (source.Observed || len(source.Findings) != 0) {
			source.revision = j.Revision
			return source
		}
		if value := payload[key]; value != nil {
			return value
		}
	}
	return nil
}

func (j JournalContent) TextSource(payload map[string]any, keys ...string) (string, any) {
	source := j.Source(payload, keys...)
	if prepared, ok := source.(Prepared); ok {
		text, _ := prepared.Value.(string)
		return text, prepared
	}
	text, _ := source.(string)
	return text, source
}

// SourceValue is for metadata inference that reads an already filtered field.
func SourceValue(value any) any {
	if source, ok := value.(Prepared); ok {
		return source.Value
	}
	return value
}

// ReuseTurn consumes a cached sanitized turn. When the effective policy has
// changed, the old snapshot no longer has the original source values or
// selectors. Keep its metadata available for signal-level retry.
func (c Collector) ReuseTurn(turn *model.Turn, revision string, findings TurnFindings) TurnFindings {
	if revision == c.Revision() {
		return findings
	}
	for index := range turn.LLMCalls {
		delete(turn.LLMCalls[index].ExtraAttributes, "dcode.input.messages")
		delete(turn.LLMCalls[index].ExtraAttributes, "dcode.output.messages")
	}
	c.Mode = "none"
	return c.FilterTurn(turn)
}

type QueuedTurn struct {
	PrivacyRevision     string       `json:"privacy_revision,omitempty"`
	PrivacyFindings     TurnFindings `json:"privacy_findings,omitempty"`
	PreviewRulesApplied bool         `json:"preview_rules_applied,omitempty"`
}

func (q *QueuedTurn) Protect(c Collector, turn *model.Turn) {
	q.PrivacyRevision = c.Revision()
	q.PrivacyFindings = c.FilterTurn(turn)
	q.PreviewRulesApplied = true
}

func (q *QueuedTurn) Current(c Collector, turn *model.Turn) TurnFindings {
	if !q.PreviewRulesApplied && q.PrivacyRevision == c.Revision() {
		c.clearLegacyPreviews(turn)
	}
	q.PrivacyFindings = c.ReuseTurn(turn, q.PrivacyRevision, q.PrivacyFindings)
	q.PrivacyRevision = c.Revision()
	q.PreviewRulesApplied = true
	return q.PrivacyFindings
}

// Older queues skipped preview rules only when the fallback text category
// was disabled. Cached previews may already be flattened, so a pattern
// cannot be reliably reapplied. Omit only the affected derived copies.
func (c Collector) clearLegacyPreviews(turn *model.Turn) {
	affected := func(category Category, field string) bool {
		if c.Policy.Allows(c.Mode, category) {
			return false
		}
		for _, rule := range c.Policy.rules {
			if rule.configured && len(rule.path) > 0 && rule.action != "keep" && rule.matches("", []string{field}) {
				return true
			}
		}
		return false
	}
	if affected(UserInput, "input_preview") {
		turn.InputPreview = ""
		for i := range turn.LLMCalls {
			turn.LLMCalls[i].InputPreview = ""
		}
	}
	if affected(AssistantOutput, "output_preview") {
		turn.OutputPreview = ""
		for i := range turn.LLMCalls {
			turn.LLMCalls[i].OutputPreview = ""
		}
		for i := range turn.AssistantOutputs {
			turn.AssistantOutputs[i].OutputPreview = ""
		}
	}
}

// PromptDigest correlates journal boundaries with agent-owned transcripts
// without retaining a copy of the prompt.
func PromptDigest(prompt string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(prompt)))
	return hex.EncodeToString(sum[:])
}
