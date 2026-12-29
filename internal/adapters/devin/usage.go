package devin

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

// Token histograms use doubles. Keep every count exactly representable.
// Three such counts fit in int64 even when their sum is outside this range.
const maxTokenCount = 1<<53 - 1

func tokenCount(raw json.RawMessage) (int64, bool) {
	// Check the source digits before float rounding can turn a fraction
	// into an integer. Native counters are decimal integers.
	whole, fraction, _ := bytes.Cut(raw, []byte("."))
	n, err := strconv.ParseUint(string(whole), 10, 53)
	if err != nil || len(bytes.Trim(fraction, "0")) != 0 {
		return 0, false
	}
	return int64(n), true
}

// Devin can omit either cache component or encode it as JSON null.
// Both contribute zero to the equation without reporting a cache count.
func cacheCount(raw json.RawMessage) (int64, bool) {
	if raw == nil || bytes.Equal(raw, []byte("null")) {
		return 0, true
	}
	return tokenCount(raw)
}

// Precedence for repeated rows. Cache evidence blocks a legacy input until
// one row proves the full count. Two conflicting proofs cannot be repaired
// by replaying one of the rows again.
type inputState uint8

const (
	_ inputState = iota // No valid input evidence.
	uncachedInput
	unresolvedInput
	verifiedInput
	conflictingInput
)

type inputSnapshot struct {
	state               inputState
	full, read, created int64
}

type usageSnapshot struct {
	input     inputSnapshot
	output    int64
	hasOutput bool
}

// Validate at the native record boundary. A missing cache component can
// contribute zero only if the remaining fields explain the entire context.
func (u *usageSnapshot) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*u = usageSnapshot{}
	u.output, u.hasOutput = tokenCount(fields["output_tokens"])
	input, inputOK := tokenCount(fields["input_tokens"])
	context, contextOK := tokenCount(fields["context_input_tokens"])
	read, readOK := cacheCount(fields["cache_read_tokens"])
	created, createdOK := cacheCount(fields["cache_creation_tokens"])
	u.input = inputSnapshot{read: read, created: created}
	switch {
	case !readOK || !createdOK:
		u.input.state = unresolvedInput
	case inputOK && contextOK && input+read+created == context:
		u.input.state, u.input.full = verifiedInput, context
	case fields["context_input_tokens"] != nil || read > 0 || created > 0:
		u.input.state = unresolvedInput
	case inputOK:
		u.input.state, u.input.full = uncachedInput, input
	}
	return nil
}

// Output can be finalized later. Never re-evaluate the input equation
// across snapshots. Conflicting full records stay ambiguous on replay.
func (u *usageSnapshot) merge(next usageSnapshot) {
	if next.hasOutput {
		u.output, u.hasOutput = next.output, true
	}
	a, b := u.input, next.input
	switch {
	case a.state == verifiedInput && b.state == verifiedInput && a != b:
		u.input = inputSnapshot{state: conflictingInput}
	case a.state == unresolvedInput && b.state == unresolvedInput:
		// Keep independently observed cache counts for the trace only.
		if b.read > 0 {
			u.input.read = b.read
		}
		if b.created > 0 {
			u.input.created = b.created
		}
	case b.state >= a.state:
		u.input = b
	}
}

func (u usageSnapshot) usage() model.Usage {
	return model.Usage{
		InputTokens: u.input.full, OutputTokens: u.output,
		CacheReadTokens: u.input.read, CacheCreateTokens: u.input.created,
	}
}

func (u usageSnapshot) complete() bool {
	return (u.input.state == verifiedInput || u.input.state == uncachedInput) &&
		u.hasOutput && u.input.full+u.output <= maxTokenCount
}
