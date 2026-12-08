package privacy

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Category identifies one logical kind of captured content.
type Category string

const (
	UserInput          Category = "userInput"
	AssistantOutput    Category = "assistantOutput"
	ToolArguments      Category = "toolArguments"
	ToolResults        Category = "toolResults"
	SystemInstructions Category = "systemInstructions"
	Attachments        Category = "attachments"
)

const masked = "[REDACTED]"

type rule struct {
	id                string
	enabled           bool
	configured        bool
	path              []string
	pattern           *regexp.Regexp
	matchKey          bool
	action            string
	replacement       string
	expandReplacement bool
	riskType          string
}

var builtinRules = []rule{
	{id: "credential-key", enabled: true, matchKey: true, action: "mask", riskType: "credential"},
	credentialTextRule("credential-private-key-block", privateKeyBlock, "[REDACTED PRIVATE KEY]"),
	credentialTextRule("credential-private-key-remainder", privateKeyRemainder, "[REDACTED PRIVATE KEY]"),
	credentialTextRule("credential-header", authorizationLine, "$1: [REDACTED]"),
	credentialTextRule("credential-assignment", assignedSecret, "$1=[REDACTED]"),
	credentialTextRule("credential-bearer", bearer, "Bearer [REDACTED]"),
	credentialTextRule("credential-token", keyValue, masked),
	{
		id:       "phone-number",
		pattern:  regexp.MustCompile(`(?:\+86[ .-]?)?\b1[3-9][0-9]{9}\b|(?:\+?\b1[ .-])?(?:\([2-9][0-9]{2}\)[ .-]?|\b[2-9][0-9]{2}[ .-])[2-9][0-9]{2}[ .-][0-9]{4}\b`),
		action:   "mask",
		riskType: "phone-number",
	},
}

func credentialTextRule(id string, pattern *regexp.Regexp, replacement string) rule {
	return rule{id: id, enabled: true, pattern: pattern, action: "replace", replacement: replacement, expandReplacement: true, riskType: "credential"}
}

// Policy controls capture and redaction. The zero value uses the built-in rules.
type Policy struct {
	closed     bool
	categories map[Category]*bool
	rules      []rule
}

func validCategory(category Category) bool {
	switch category {
	case UserInput, AssistantOutput, ToolArguments, ToolResults, SystemInstructions, Attachments:
		return true
	}
	return false
}

// Allows reports whether this category can be processed in the given capture mode.
func (p Policy) Allows(mode string, category Category) bool {
	if p.closed || !validCategory(category) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "preview", "full":
		enabled := p.categories[category]
		return enabled == nil || *enabled
	default:
		return false
	}
}

// Apply detects risks on the raw value, then applies configured and legacy
// redaction and size limits. A nil result represents omitted content.
func (p Policy) Apply(mode string, category Category, fieldPath string, value any, maxChars int) (any, []Finding) {
	if maxChars <= 0 {
		maxChars = 20_000
	}
	return p.apply(mode, category, fieldPath, value, maxChars, true)
}

// ApplyObserved detects the same risks and applies explicit rules. It leaves
// unchanged the implicit credential behavior of fields historically exported
// without the legacy sanitizer. A nonpositive limit leaves string clipping to
// the caller.
func (p Policy) ApplyObserved(mode string, category Category, fieldPath string, value any, maxChars int) (any, []Finding) {
	return p.apply(mode, category, fieldPath, value, maxChars, false)
}

func (p Policy) apply(mode string, category Category, fieldPath string, value any, maxChars int, legacy bool) (any, []Finding) {
	if !p.Allows(mode, category) || value == nil {
		return nil, nil
	}
	if !validFieldPath(fieldPath) {
		fieldPath = string(category)
	}
	path := strings.Split(fieldPath, ".")
	rules := p.rules
	if rules == nil {
		rules = builtinRules
	}
	var findings findingSet
	walker := policyWalker{rules: rules, category: category, rootLength: len(path), findings: &findings}
	if text, ok := value.(string); ok && category == ToolArguments {
		if structured := jsonArgument(text); structured != nil {
			walker.detect(structured, "", path)
			// Preserve the legacy text representation until a configured rule
			// addresses the decoded arguments.
			result := walker.render(structured, "", path, 0, false, 0)
			if result.configured {
				if legacy {
					walker.bounded = true
					result = walker.render(structured, "", path, 0, true, 0)
				}
				return formatJSONArgument(text, structured, result.value, maxChars), findings.items
			}
			result = walker.renderText(text, "", path, legacy, false)
			return clip(result.value.(string), maxChars), findings.items
		}
	}
	walker.detect(value, "", path)
	walker.bounded = legacy
	result := walker.render(value, "", path, 0, legacy, maxChars)
	return result.value, findings.items
}

func jsonArgument(text string) any {
	input := strings.TrimSpace(text)
	if input == "" || (input[0] != '{' && input[0] != '[') || !json.Valid([]byte(input)) {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(input))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil
	}
	return value
}

func formatJSONArgument(original string, decoded, value any, maxChars int) any {
	switch value := value.(type) {
	case nil:
		return nil
	case string:
		return clip(value, maxChars)
	default:
		if reflect.DeepEqual(decoded, value) {
			return clip(original, maxChars)
		}
		data, err := json.Marshal(value)
		if err != nil {
			return nil
		}
		return clip(string(data), maxChars)
	}
}

// FormatPreview formats an already processed value without applying redaction.
func FormatPreview(value any, maxChars int) string {
	if value == nil || maxChars < 0 {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		body, err := json.Marshal(value)
		if err != nil {
			return ""
		}
		text = string(body)
	}
	return strings.Join(strings.Fields(clip(text, maxChars)), " ")
}

type policyWalker struct {
	rules      []rule
	category   Category
	rootLength int
	findings   *findingSet
	bounded    bool
}

func (w policyWalker) detect(value any, key string, path []string) {
	value = jsonValue(value)
	text, scalar := scalarText(value)
	for _, rule := range w.rules {
		if rule.riskType == "" || !rule.matches(key, path) {
			continue
		}
		if rule.pattern == nil || (scalar && rule.pattern.MatchString(text)) {
			w.findings.add(Finding{
				RuleID:    rule.id,
				RiskType:  rule.riskType,
				Category:  w.category,
				FieldPath: w.findingPath(path),
			})
		}
	}
	switch current := value.(type) {
	case map[string]any:
		for childKey, child := range current {
			w.detect(child, childKey, append(path, childKey))
		}
	case []any:
		for index, item := range current {
			w.detect(item, "", append(path, strconv.Itoa(index)))
		}
	}
}

func (w policyWalker) findingPath(path []string) string {
	safe := strings.Join(path[:w.rootLength], ".")
	for index := w.rootLength; index < len(path); index++ {
		if len(safe)+2 > maxFieldPathLength {
			break
		}
		safe += ".*"
	}
	return safe
}

func (r rule) matches(key string, path []string) bool {
	if !r.enabled || (r.matchKey && !secretKey.MatchString(key)) {
		return false
	}
	if len(r.path) == 0 {
		return true
	}
	if len(r.path) != len(path) {
		return false
	}
	for index, segment := range r.path {
		if segment != "*" && segment != path[index] {
			return false
		}
	}
	return true
}

type rendered struct {
	value      any
	dropped    bool
	configured bool
}

func (w policyWalker) render(value any, key string, path []string, depth int, legacy bool, maxChars int) rendered {
	value = jsonValue(value)
	keep := false
	legacyKey := false
	for _, rule := range w.rules {
		if rule.pattern != nil || !rule.matches(key, path) {
			continue
		}
		if !rule.configured {
			legacyKey = legacy
			continue
		}
		if rule.action != "keep" {
			if rule.action == "drop" {
				return rendered{dropped: true, configured: true}
			}
			return rendered{value: clip(rule.wholeReplacement(), maxChars), configured: true}
		}
		keep, legacy, legacyKey = true, false, false
		break
	}

	if w.bounded && depth >= maxDepth {
		if legacyKey {
			return rendered{value: masked}
		}
		return rendered{value: "[TRUNCATED_DEPTH]"}
	}
	if text, scalar := scalarText(value); scalar {
		if keep {
			return rendered{value: clipStringValue(value, maxChars), configured: true}
		}
		result := w.renderText(text, key, path, legacy, true)
		if result.dropped {
			return result
		}
		if result.value == text {
			result.value = clipStringValue(value, maxChars)
		} else {
			result.value = clip(result.value.(string), maxChars)
		}
		return result
	}
	if legacyKey {
		return rendered{value: masked}
	}

	switch current := value.(type) {
	case map[string]any:
		return w.renderMap(current, path, depth, legacy, maxChars, keep)
	case []any:
		return w.renderArray(current, path, depth, legacy, maxChars, keep)
	default:
		return rendered{value: value, configured: keep}
	}
}

func (w policyWalker) renderMap(current map[string]any, path []string, depth int, legacy bool, maxChars int, configured bool) rendered {
	if current == nil && !w.bounded {
		return rendered{value: current, configured: configured}
	}
	keys := make([]string, 0, len(current))
	for key := range current {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	limit := len(keys)
	if w.bounded {
		limit = min(limit, maxItems)
	}
	out := make(map[string]any, limit)
	for _, key := range keys[:limit] {
		child := w.render(current[key], key, append(path, key), depth+1, legacy, maxChars)
		configured = configured || child.configured
		if !child.dropped {
			out[key] = child.value
		}
	}
	if len(keys) > limit {
		out["_truncated_items"] = len(keys) - limit
	}
	return rendered{value: out, configured: configured}
}

func (w policyWalker) renderArray(current []any, path []string, depth int, legacy bool, maxChars int, configured bool) rendered {
	if current == nil && !w.bounded {
		return rendered{value: current, configured: configured}
	}
	limit := len(current)
	if w.bounded {
		limit = min(limit, maxItems)
	}
	out := make([]any, 0, limit)
	for index, item := range current[:limit] {
		child := w.render(item, "", append(path, strconv.Itoa(index)), depth+1, legacy, maxChars)
		configured = configured || child.configured
		if !child.dropped {
			out = append(out, child.value)
		}
	}
	if len(current) > limit {
		out = append(out, fmt.Sprintf("[TRUNCATED_%d_ITEMS]", len(current)-limit))
	}
	return rendered{value: out, configured: configured}
}

func clipStringValue(value any, maxChars int) any {
	if text, ok := value.(string); ok {
		return clip(text, maxChars)
	}
	return value
}

func scalarText(value any) (string, bool) {
	switch current := value.(type) {
	case string:
		return current, true
	case json.Number, bool, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(current), true
	default:
		return "", false
	}
}

func jsonValue(value any) any {
	switch value.(type) {
	case map[string]any, []any, nil:
		return value
	}
	if _, ok := scalarText(value); ok {
		return value
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil {
		return nil
	}
	return decoded
}
