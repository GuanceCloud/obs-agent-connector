package privacy

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

const findingsAttribute = "gtrace.risk.findings"
const maxFindings = 32

// Finding identifies a rule match without including the value or match offset.
type Finding struct {
	RuleID    string   `json:"rule_id"`
	RiskType  string   `json:"risk_type"`
	Category  Category `json:"category"`
	FieldPath string   `json:"field_path"`
}

type spanFinding struct {
	Finding
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
}

// RetainFindings keeps queued evidence while its category and rule still apply.
// A finding can have wildcards where a key or index came from captured content.
func (p Policy) RetainFindings(mode string, findings []Finding) []Finding {
	rules := p.rules
	if rules == nil {
		rules = builtinRules
	}
	var retained findingSet
	for _, finding := range findings {
		if !p.Allows(mode, finding.Category) {
			continue
		}
		for _, rule := range rules {
			if rule.appliesTo(finding.Category) && rule.id == finding.RuleID && rule.enabled && rule.riskType == finding.RiskType && rule.riskType != "" &&
				findingPathMatches(rule.path, finding.FieldPath) {
				retained.add(finding)
				break
			}
		}
	}
	return retained.items
}

func findingPathMatches(selector []string, fieldPath string) bool {
	if len(selector) == 0 {
		return true
	}
	path := strings.Split(fieldPath, ".")
	if len(selector) != len(path) {
		return false
	}
	for i, segment := range selector {
		if segment != "*" && path[i] != "*" && segment != path[i] {
			return false
		}
	}
	return true
}

// AttachFindings adds a bounded, deduplicated JSON array to the originating
// span. It also supports callers that attach findings in several stages.
func AttachFindings(span *model.Span, findings []Finding) {
	if span == nil || len(findings) == 0 {
		return
	}
	var set findingSet
	if previous, ok := span.Attributes[findingsAttribute].(string); ok {
		var entries []spanFinding
		if len(previous) <= maxFindings*1024 && json.Unmarshal([]byte(previous), &entries) == nil {
			for _, entry := range entries {
				set.add(entry.Finding)
			}
		}
	}
	for _, item := range findings {
		set.add(item)
	}
	if len(set.items) == 0 {
		return
	}
	entries := make([]spanFinding, 0, len(set.items))
	for _, item := range set.items {
		entries = append(entries, spanFinding{Finding: item, TraceID: span.TraceID, SpanID: span.SpanID})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return
	}
	if span.Attributes == nil {
		span.Attributes = make(map[string]any)
	}
	span.Attributes[findingsAttribute] = string(data)
}

type findingSet struct {
	items []Finding
}

func (s *findingSet) add(item Finding) {
	if !validLabel(item.RuleID) || !validLabel(item.RiskType) || !validCategory(item.Category) || !validFieldPath(item.FieldPath) {
		return
	}
	index, found := slices.BinarySearchFunc(s.items, item, compareFindings)
	if found || index == maxFindings {
		return
	}
	if len(s.items) < maxFindings {
		s.items = append(s.items, Finding{})
	}
	copy(s.items[index+1:], s.items[index:])
	s.items[index] = item
}

func compareFindings(a, b Finding) int {
	return cmp.Or(
		cmp.Compare(a.Category, b.Category),
		cmp.Compare(a.FieldPath, b.FieldPath),
		cmp.Compare(a.RuleID, b.RuleID),
		cmp.Compare(a.RiskType, b.RiskType),
	)
}
