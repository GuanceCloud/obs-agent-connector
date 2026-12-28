package privacy

import "strings"

func (r rule) wholeReplacement() string {
	if r.action == "mask" {
		return masked
	}
	return r.replacement
}

type textEdit struct {
	start, end  int
	replacement string
}

func (w policyWalker) renderText(text, key string, path []string, legacy, configuredRules bool, maxChars int) rendered {
	if w.requiredCredentials {
		text = redactRequiredCredentials(text)
	}
	var edits []textEdit
	configured := false
	if configuredRules {
		for _, rule := range w.rules {
			if !rule.configured || rule.pattern == nil || !w.matches(rule, key, path) {
				continue
			}
			matches := rule.pattern.FindAllStringSubmatchIndex(text, -1)
			if len(matches) == 0 {
				continue
			}
			configured = true
			if rule.action == "drop" {
				return rendered{dropped: true}
			}
			edits = addEdits(text, edits, matches, rule)
		}
	}

	if legacy && w.bridge {
		for _, rule := range bridgeCredentialRules {
			if !w.implicitBridgeRuleEnabled(rule.id) {
				continue
			}
			if configured {
				edits = addEdits(text, edits, rule.pattern.FindAllStringSubmatchIndex(text, -1), rule)
			} else {
				text = rule.pattern.ReplaceAllString(text, rule.replacement)
			}
		}
		if !configured {
			text = clip(text, min(maxChars, 100_000))
		}
	}
	if legacy {
		for _, rule := range w.rules {
			if rule.configured || !w.matches(rule, key, path) {
				continue
			}
			if !configured {
				if rule.matchKey {
					return rendered{value: masked}
				}
				text = rule.pattern.ReplaceAllString(text, rule.replacement)
				continue
			}
			if rule.matchKey {
				edits = addEdits(text, edits, [][]int{{0, len(text)}}, rule)
			} else {
				edits = addEdits(text, edits, rule.pattern.FindAllStringSubmatchIndex(text, -1), rule)
			}
		}
	}
	if len(edits) == 0 {
		return rendered{value: text}
	}
	return rendered{value: applyEdits(text, edits)}
}

func applyEdits(text string, edits []textEdit) string {
	var out strings.Builder
	end := 0
	for _, edit := range edits {
		out.WriteString(text[end:edit.start])
		out.WriteString(edit.replacement)
		end = edit.end
	}
	out.WriteString(text[end:])
	return out.String()
}

// A higher-priority edit claims its original text range. Legacy detectors
// also mask any remaining portions of their match when an explicit edit
// overlaps it.
func addEdits(text string, existing []textEdit, matches [][]int, rule rule) []textEdit {
	var additions []textEdit
	index := 0
	for _, match := range matches {
		start, end := match[0], match[1]
		for index < len(existing) && existing[index].end <= start &&
			(existing[index].start < start || start != end) {
			index++
		}
		if index < len(existing) && (existing[index].start < end ||
			(start == end && existing[index].start == start)) {
			if !rule.configured {
				cursor := start
				for _, covered := range existing[index:] {
					if covered.start >= end {
						break
					}
					if cursor < covered.start {
						additions = append(additions, textEdit{cursor, covered.start, masked})
					}
					cursor = max(cursor, covered.end)
				}
				if cursor < end {
					additions = append(additions, textEdit{cursor, end, masked})
				}
			}
			continue
		}
		replacement := rule.wholeReplacement()
		if rule.action == "keep" {
			replacement = text[start:end]
		} else if rule.expandReplacement {
			replacement = string(rule.pattern.ExpandString(nil, rule.replacement, text, match))
		}
		additions = append(additions, textEdit{start, end, replacement})
	}
	if len(additions) == 0 {
		return existing
	}
	edits := make([]textEdit, 0, len(existing)+len(additions))
	for len(existing) > 0 && len(additions) > 0 {
		if editBefore(additions[0], existing[0]) {
			edits = append(edits, additions[0])
			additions = additions[1:]
		} else {
			edits = append(edits, existing[0])
			existing = existing[1:]
		}
	}
	return append(append(edits, existing...), additions...)
}

func editBefore(a, b textEdit) bool {
	return a.start < b.start || (a.start == b.start && a.end < b.end)
}

func validLabel(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for index := range len(value) {
		char := value[index]
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '-' || char == '_') {
			return false
		}
	}
	return true
}

const maxFieldPathLength = 256

func validFieldPath(path string) bool {
	if len(path) > maxFieldPathLength {
		return false
	}
	for _, segment := range strings.Split(path, ".") {
		if segment != "*" && !validLabel(segment) {
			return false
		}
	}
	return true
}
