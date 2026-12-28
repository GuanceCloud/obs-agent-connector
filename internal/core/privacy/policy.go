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
	category          Category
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
	{
		id:       "email-address",
		pattern:  regexp.MustCompile(`(?i)\b[A-Z0-9_%+.-]+@[A-Z0-9-]+(?:\.[A-Z0-9-]+)*\.[A-Z]{2,}\b`),
		action:   "mask",
		riskType: "email-address",
	},
	{
		id:       "ipv4-address",
		pattern:  regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\b`),
		action:   "mask",
		riskType: "ipv4-address",
	},
	{
		id:       "credential-jwt",
		pattern:  regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{8,}`),
		action:   "mask",
		riskType: "credential",
	},
}

func credentialTextRule(id string, pattern *regexp.Regexp, replacement string) rule {
	return rule{id: id, enabled: true, pattern: pattern, action: "replace", replacement: replacement, expandReplacement: true, riskType: "credential"}
}

// Policy controls capture and redaction. The zero value uses the built-in rules.
type Policy struct {
	diagnostic          string
	attachmentBlock     func(map[string]any) bool
	closed              bool
	categories          map[Category]*bool
	rules               []rule
	fingerprint         string
	requiredCredentials bool
}

// WithToolAttachments uses the adapter's typed block format when rules
// distinguish attachments from tool data. Keep legacy string handling for
// configurations without scoped rules.
func (p Policy) WithToolAttachments(category Category, isBlock func(map[string]any) bool) Policy {
	for _, r := range p.rules {
		if r.enabled && (r.category == Attachments || r.category == category) {
			p.attachmentBlock = isBlock
			break
		}
	}
	return p
}

// WithRequiredCredentials enforces credential masking before content clipping,
// including when configured rules retain the matching content.
func (p Policy) WithRequiredCredentials() Policy {
	p.requiredCredentials = true
	return p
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
	return p.apply(mode, category, fieldPath, value, maxChars, true, false, compactArray)
}

// ApplyBridge processes content originating in the OMP or Pi event bridge.
// Its implicit redaction follows the JavaScript bridge stage and the Go stage.
func (p Policy) ApplyBridge(mode string, category Category, fieldPath string, value any, maxChars int) (any, []Finding) {
	if maxChars <= 0 {
		maxChars = 20_000
	}
	return p.apply(mode, category, fieldPath, value, maxChars, true, true, preserveArrayPositions)
}

// ApplyObserved detects the same risks and applies explicit rules. It leaves
// unchanged the implicit credential behavior of fields historically exported
// without the legacy sanitizer. A nonpositive limit leaves string clipping to
// the caller.
func (p Policy) ApplyObserved(mode string, category Category, fieldPath string, value any, maxChars int) (any, []Finding) {
	return p.apply(mode, category, fieldPath, value, maxChars, false, false, compactArray)
}

type arrayPositionMode uint8

const (
	compactArray arrayPositionMode = iota
	preserveArrayPositions
	unknownArrayPositions
)

// ApplyQueued keeps array slots stable so later policies can use the same paths.
func (p Policy) ApplyQueued(mode string, category Category, fieldPath string, value any, maxChars int) (any, []Finding) {
	return p.apply(mode, category, fieldPath, value, queueLimit(maxChars), true, false, preserveArrayPositions)
}

// ApplyLegacyQueued omits arrays whose original indices cannot be recovered.
func (p Policy) ApplyLegacyQueued(mode string, category Category, fieldPath string, value any, maxChars int) (any, []Finding) {
	return p.apply(mode, category, fieldPath, value, queueLimit(maxChars), true, false, unknownArrayPositions)
}

func queueLimit(maxChars int) int {
	if maxChars <= 0 {
		return 20_000
	}
	return maxChars
}

func (p Policy) apply(mode string, category Category, fieldPath string, value any, maxChars int, legacy, bridge bool, positions arrayPositionMode) (any, []Finding) {
	return p.applyContent(mode, category, fieldPath, value, maxChars, contentOptions{legacy: legacy, bridge: bridge, positions: positions})
}

type contentOptions struct {
	editMatched                       *bool
	legacy, bridge, filterAttachments bool
	positions                         arrayPositionMode
	alias                             string
	aliasOnly                         bool
}

func (p Policy) applyContent(mode string, category Category, fieldPath string, value any, maxChars int, options contentOptions) (any, []Finding) {
	legacy, bridge := options.legacy, options.bridge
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
	walker := policyWalker{rules: rules, category: category, rootLength: len(path), findings: &findings, bridge: bridge, positions: options.positions, aliasOnly: options.aliasOnly}
	if options.alias != "" && validFieldPath(options.alias) {
		walker.alias = strings.Split(options.alias, ".")
	}
	walker.requiredCredentials = p.requiredCredentials && legacy
	walker.editMatched = options.editMatched
	walker.filterAttachments = options.filterAttachments && category == ToolResults
	if p.attachmentBlock != nil && (category == ToolResults || category == ToolArguments) {
		walker.filterAttachments = true
		walker.attachmentBlock = p.attachmentBlock
	}
	walker.attachmentsAllowed = p.Allows(mode, Attachments)
	if text, ok := value.(string); ok && (category == ToolArguments || walker.filterAttachments) {
		if structured := jsonArgument(text); structured != nil {
			// Preserve the legacy text representation until a configured rule
			// addresses the decoded arguments.
			if walker.detect(structured, "", path) {
				walker.bounded = legacy
				result := walker.render(structured, "", path, 0, legacy, 0)
				return formatJSONArgument(text, structured, result.value, maxChars), findings.items
			}
			if bridge {
				walker.detectBridgeText(text, path)
			}
			result := walker.renderText(text, "", path, legacy, false, maxChars)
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
	attachmentBlock     func(map[string]any) bool
	editMatched         *bool
	rules               []rule
	category            Category
	rootLength          int
	findings            *findingSet
	bounded             bool
	bridge              bool
	positions           arrayPositionMode
	alias               []string
	aliasOnly           bool
	filterAttachments   bool
	attachmentsAllowed  bool
	requiredCredentials bool
}

// Some tool responses embed a JSON-encoded array or object under another
// key. Retain the outer string representation and the original field path.
func (w policyWalker) encodedBlock(value any) (string, any) {
	if !w.filterAttachments || w.attachmentBlock == nil {
		return "", nil
	}
	text, _ := value.(string)
	return text, jsonArgument(text)
}

// detect reports whether any explicitly configured rule matches the raw value.
func (w policyWalker) detect(value any, key string, path []string) bool {
	value = jsonValue(value)
	if _, decoded := w.encodedBlock(value); decoded != nil {
		return w.detect(decoded, key, path)
	}
	w, allowed := w.contentCategory(value)
	if !allowed {
		return true
	}
	if _, array := value.([]any); array && w.hasUnknownPositions(path) {
		return true
	}
	text, scalar := scalarText(value)
	// A mask or replacement can produce the same bytes as the original.
	// Such a field is still unsuitable for argument correlation.
	if w.editMatched != nil && (secretKey.MatchString(key) && w.requiredCredentials ||
		strings.Contains(text, "[REDACTED") || strings.Contains(text, "[TRUNCATED_")) {
		*w.editMatched = true
	}
	configured := false
	for _, rule := range w.rules {
		if (rule.riskType == "" && !rule.configured) || !w.matches(rule, key, path) {
			continue
		}
		if rule.pattern != nil && (!scalar || !w.matchPattern(rule, text)) {
			continue
		}
		if w.editMatched != nil && rule.action != "keep" {
			*w.editMatched = true
		}
		configured = configured || rule.configured
		if rule.riskType != "" {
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
			configured = w.detect(child, childKey, append(path, childKey)) || configured
		}
	case []any:
		for index, item := range current {
			configured = w.detect(item, "", append(path, strconv.Itoa(index))) || configured
		}
	}
	return configured
}

func (w policyWalker) findingPath(path []string) string {
	base := path[:w.rootLength]
	if w.aliasOnly {
		base = w.alias
	}
	safe := strings.Join(base, ".")
	for index := w.rootLength; index < len(path); index++ {
		if len(safe)+2 > maxFieldPathLength {
			break
		}
		safe += ".*"
	}
	return safe
}

func (w policyWalker) matches(r rule, key string, path []string) bool {
	if !r.appliesTo(w.category) {
		return false
	}
	if r.matches(key, path) {
		return !w.aliasOnly
	}
	if len(w.alias) == 0 || len(r.path) != len(w.alias)+len(path)-w.rootLength {
		return false
	}
	alias := append(append([]string(nil), w.alias...), path[w.rootLength:]...)
	return r.matches(key, alias)
}

func (w policyWalker) contentCategory(value any) (policyWalker, bool) {
	object, ok := value.(map[string]any)
	if !w.filterAttachments || !ok {
		return w, true
	}
	if w.attachmentBlock != nil {
		if !w.attachmentBlock(object) {
			return w, true
		}
	} else {
		switch object["type"] {
		case "image", "image_url", "input_image", "file", "attachment", "audio":
		default:
			return w, true
		}
	}
	w.category = Attachments
	w.filterAttachments = false
	return w, w.attachmentsAllowed
}

func (r rule) appliesTo(category Category) bool { return r.category == "" || r.category == category }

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
	value   any
	dropped bool
}

func (w policyWalker) render(value any, key string, path []string, depth int, legacy bool, maxChars int) rendered {
	value = jsonValue(value)
	if text, decoded := w.encodedBlock(value); decoded != nil {
		result := w.render(decoded, key, path, depth, legacy, 0)
		result.value = formatJSONArgument(text, decoded, result.value, maxChars)
		return result
	}
	w, allowed := w.contentCategory(value)
	if !allowed {
		return rendered{dropped: true}
	}
	keep := false
	legacyKey := false
	for _, rule := range w.rules {
		if rule.pattern != nil || !w.matches(rule, key, path) {
			continue
		}
		if !rule.configured {
			legacyKey = legacy
			continue
		}
		if rule.action != "keep" {
			if rule.action == "drop" {
				return rendered{dropped: true}
			}
			return rendered{value: clip(rule.wholeReplacement(), maxChars)}
		}
		keep, legacy, legacyKey = true, false, false
		break
	}

	if w.requiredCredentials && secretKey.MatchString(key) {
		return rendered{value: clip(masked, maxChars)}
	}
	if w.bounded && depth >= maxDepth {
		if legacyKey {
			return rendered{value: masked}
		}
		return rendered{value: "[TRUNCATED_DEPTH]"}
	}
	if text, scalar := scalarText(value); scalar {
		if keep {
			if w.requiredCredentials {
				text = redactRequiredCredentials(text)
				if current, ok := value.(string); ok && current != text {
					return rendered{value: clip(text, maxChars)}
				}
			}
			return rendered{value: clipStringValue(value, maxChars)}
		}
		result := w.renderText(text, key, path, legacy, true, maxChars)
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
		return w.renderMap(current, path, depth, legacy, maxChars)
	case []any:
		return w.renderArray(current, path, depth, legacy, maxChars)
	default:
		return rendered{value: value}
	}
}

func (w policyWalker) renderMap(current map[string]any, path []string, depth int, legacy bool, maxChars int) rendered {
	if current == nil && !w.bounded {
		return rendered{value: current}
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
		if !child.dropped {
			if w.requiredCredentials {
				key = redactRequiredCredentials(key)
			}
			out[key] = child.value
		}
	}
	if !w.bridge && len(keys) > limit {
		out["_truncated_items"] = len(keys) - limit
	}
	return rendered{value: out}
}

func (w policyWalker) renderArray(current []any, path []string, depth int, legacy bool, maxChars int) rendered {
	if w.hasUnknownPositions(path) {
		return rendered{dropped: true}
	}
	if current == nil && !w.bounded {
		return rendered{value: current}
	}
	limit := len(current)
	if w.bounded {
		limit = min(limit, maxItems)
	}
	out := make([]any, 0, limit)
	for index, item := range current[:limit] {
		child := w.render(item, "", append(path, strconv.Itoa(index)), depth+1, legacy, maxChars)
		if !child.dropped {
			out = append(out, child.value)
		} else if w.positions != compactArray {
			out = append(out, nil)
		}
	}
	if !w.bridge && len(current) > limit {
		out = append(out, fmt.Sprintf("[TRUNCATED_%d_ITEMS]", len(current)-limit))
	}
	return rendered{value: out}
}

func (w policyWalker) hasUnknownPositions(path []string) bool {
	if w.positions != unknownArrayPositions {
		return false
	}
	for _, rule := range w.rules {
		if !rule.enabled || (!w.filterAttachments && !rule.appliesTo(w.category)) || len(rule.path) <= len(path) {
			continue
		}
		index, err := strconv.Atoi(rule.path[len(path)])
		if err != nil || index < 0 {
			continue
		}
		matches := true
		for i, segment := range path {
			if rule.path[i] != "*" && rule.path[i] != segment {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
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
