package privacy

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
)

var errInvalidPolicy = errors.New("invalid or unavailable privacy policy; content disabled, metadata collection continues")

type policyFile struct {
	Defaults json.RawMessage            `json:"defaults"`
	Agents   map[string]json.RawMessage `json:"agents"`
}

type policySection struct {
	Categories map[Category]json.RawMessage `json:"categories"`
	Rules      []json.RawMessage            `json:"rules"`
}

type ruleOverride struct {
	Category    *Category `json:"category"`
	ID          string    `json:"id"`
	Enabled     *bool     `json:"enabled"`
	FieldPath   *string   `json:"fieldPath"`
	Pattern     *string   `json:"pattern"`
	Action      *string   `json:"action"`
	Replacement *string   `json:"replacement"`
	RiskType    *string   `json:"riskType"`
}

var warnInvalid sync.Once

// LoadPolicy always returns a closed policy on failure. Some background
// collectors cannot return an error to their host.
func LoadPolicy(home, agent string) (Policy, error) {
	policy, err := readPolicy(home, agent, false)
	if err != nil {
		err = fmt.Errorf("%w: %v", errInvalidPolicy, err)
		warnInvalid.Do(func() { fmt.Fprintln(os.Stderr, err) })
		return Policy{closed: true, diagnostic: err.Error()}, err
	}
	return policy, nil
}

// Diagnostic returns only safe, loader-generated text for Hook logs.
func (p Policy) Diagnostic() string { return p.diagnostic }

// LogDiagnostic also reaches users of workers whose stderr is discarded.
func (p Policy) LogDiagnostic(path string) {
	if p.diagnostic != "" {
		_ = hooklog.Append(path, p.diagnostic, map[string]any{"code": "PRIVACY_POLICY_INVALID"})
	}
}

// CheckPolicy checks every layer without running a collector or writing files.
func CheckPolicy() error {
	_, err := readPolicy("", "", true)
	return err
}

func readPolicy(home, agent string, check bool) (Policy, error) {
	path := strings.TrimSpace(os.Getenv("OBS_AGENT_CONNECTOR_CONFIG"))
	if path == "" {
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return Policy{}, errors.New("cannot locate home directory; set OBS_AGENT_CONNECTOR_CONFIG")
			}
		}
		path = filepath.Join(home, agentfiles.RootDirectoryName, "config.json")
	}
	data, err := os.ReadFile(path)
	if !check && errors.Is(err, os.ErrNotExist) {
		return Policy{}, nil
	}
	if err != nil {
		return Policy{}, errors.New("cannot read connector config; check OBS_AGENT_CONNECTOR_CONFIG and file permissions")
	}
	data = connectorJSON(data)
	var connector map[string]json.RawMessage
	err = json.Unmarshal(data, &connector)
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		offset := max(0, int(syntax.Offset)-1)
		if syntax.Error() == "unexpected end of JSON input" {
			offset = len(data)
		}
		prefix := data[:offset]
		return Policy{}, fmt.Errorf("invalid JSON at line %d, byte column %d; check quotes, commas, escapes and closing delimiters", bytes.Count(prefix, []byte{'\n'})+1, len(prefix)-bytes.LastIndexByte(prefix, '\n'))
	}
	if err != nil || connector == nil {
		return Policy{}, errors.New("connector config must be a JSON object")
	}
	raw, present := connector["privacy"]
	if !present {
		if check {
			return Policy{}, errors.New("no privacy section to check; add a top-level privacy object (runtime uses built-in defaults when absent)")
		}
		return Policy{}, nil
	}
	policy, err := parsePolicy(raw, agent)
	if err != nil {
		return Policy{}, err
	}
	policy.fingerprint = policy.computeFingerprint()
	return policy, nil
}

func parsePolicy(raw json.RawMessage, agent string) (Policy, error) {
	var file policyFile
	if err := decodePolicyObject(raw, &file, "privacy"); err != nil {
		return Policy{}, err
	}
	defaults := Policy{rules: builtinRules}
	if file.Defaults != nil {
		var err error
		defaults, err = parseSection(file.Defaults, "privacy.defaults", defaults)
		if err != nil {
			return Policy{}, err
		}
	}
	policy := defaults
	for index, name := range sortedKeys(file.Agents) {
		// Never include an untrusted agent key in diagnostics.
		section, err := parseSection(file.Agents[name], fmt.Sprintf("privacy.agents[%d]", index), defaults)
		if err != nil {
			return Policy{}, err
		}
		if name == agent {
			policy = section
		}
	}
	return policy, nil
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

const categoryHint = "use userInput, assistantOutput, toolArguments, toolResults, systemInstructions or attachments"

func parseSection(raw json.RawMessage, path string, inherited Policy) (Policy, error) {
	var section policySection
	if err := decodePolicyObject(raw, &section, path); err != nil {
		return Policy{}, err
	}
	categories := make(map[Category]*bool)
	for key, value := range inherited.categories {
		categories[key] = value
	}
	for key, raw := range section.Categories {
		if !validCategory(key) {
			return Policy{}, fmt.Errorf("%s.categories: unknown category; %s", path, categoryHint)
		}
		var value *bool
		if json.Unmarshal(raw, &value) != nil || value == nil {
			return Policy{}, fmt.Errorf("%s.categories.%s: expected true or false", path, key)
		}
		categories[key] = value
	}
	rules, err := mergeRules(inherited.rules, section.Rules, path)
	return Policy{categories: categories, rules: rules}, err
}

// Decode only declared fields. All displayed names come from struct tags,
// never from a decoder error, which can contain arbitrary config text.
func decodePolicyObject(data json.RawMessage, target any, path string) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return fmt.Errorf("%s: expected a JSON object", path)
	}
	v := reflect.ValueOf(target).Elem()
	for i := 0; i < v.NumField(); i++ {
		name := v.Type().Field(i).Tag.Get("json")
		raw, ok := fields[name]
		if !ok {
			continue
		}
		delete(fields, name)
		field := v.Field(i)
		if string(raw) == "null" || json.Unmarshal(raw, field.Addr().Interface()) != nil {
			want := "a string"
			switch name {
			case "enabled":
				want = "true or false"
			case "rules":
				want = "an array of rule objects"
			case "categories":
				want = "an object with boolean category switches"
			case "defaults", "agents":
				want = "an object"
			}
			return fmt.Errorf("%s.%s: expected %s", path, name, want)
		}
	}
	if len(fields) > 0 {
		return fmt.Errorf("%s: unknown field; check spelling and case against docs/telemetry-privacy.md", path)
	}
	return nil
}

// A layer patches its inherited rules by ID and takes precedence over them.
func mergeRules(inherited []rule, overrides []json.RawMessage, path string) ([]rule, error) {
	if len(overrides) == 0 {
		return inherited, nil
	}
	byID := make(map[string]rule, len(inherited))
	for _, item := range inherited {
		byID[item.id] = item
	}
	merged := make([]rule, 0, len(inherited)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for index, raw := range overrides {
		location := fmt.Sprintf("%s.rules[%d]", path, index)
		var override ruleOverride
		if err := decodePolicyObject(raw, &override, location); err != nil {
			return nil, err
		}
		if !validLabel(override.ID) {
			return nil, fmt.Errorf("%s.id: use 1-64 ASCII letters, digits, underscores or hyphens", location)
		}
		if seen[override.ID] {
			return nil, fmt.Errorf("%s.id: duplicate rule; use a unique ID within this list", location)
		}
		item, err := override.apply(byID[override.ID])
		if err != nil {
			return nil, fmt.Errorf("%s.%w", location, err)
		}
		seen[item.id] = true
		merged = append(merged, item)
	}
	for _, item := range inherited {
		if !seen[item.id] {
			merged = append(merged, item)
		}
	}
	return merged, nil
}

func (o ruleOverride) apply(item rule) (rule, error) {
	if item.id == "" {
		item = rule{id: o.ID, enabled: true}
	}
	item.configured = true
	if o.Category != nil {
		if !validCategory(*o.Category) {
			return rule{}, errors.New("category: " + categoryHint)
		}
		item.category = *o.Category
	}
	if o.Enabled != nil {
		item.enabled = *o.Enabled
	}
	if o.FieldPath != nil {
		item.path = nil
		if *o.FieldPath != "" {
			if !validFieldPath(*o.FieldPath) {
				return rule{}, errors.New("fieldPath: use up to 256 bytes of dot-separated labels (1-64 ASCII letters, digits, underscores or hyphens) or single * segments")
			}
			item.path = strings.Split(*o.FieldPath, ".")
			item.matchKey = false
		}
	}
	if o.Pattern != nil {
		item.pattern = nil
		item.matchKey = false
		if *o.Pattern != "" {
			var err error
			item.pattern, err = regexp.Compile(*o.Pattern)
			if err != nil {
				return rule{}, errors.New("pattern: invalid Go regular expression; check escaping and balanced groups or brackets")
			}
		}
	}
	if o.Action != nil {
		if item.expandReplacement && *o.Action != item.action {
			item.replacement = ""
		}
		item.action = *o.Action
		if item.action != "replace" {
			item.expandReplacement = false
		}
	}
	if o.Replacement != nil {
		item.replacement = *o.Replacement
		item.expandReplacement = false
	}
	if o.RiskType != nil {
		item.riskType = *o.RiskType
	}
	switch item.action {
	case "keep", "mask", "replace", "drop":
	case "":
		return rule{}, errors.New("action: required unless inherited; use keep, mask, replace or drop")
	default:
		return rule{}, errors.New("action: use keep, mask, replace or drop")
	}
	if item.category == "" && len(item.path) == 0 && item.pattern == nil && !item.matchKey {
		return rule{}, errors.New("selectors: supply category, fieldPath or pattern")
	}
	if item.riskType != "" && !validLabel(item.riskType) {
		return rule{}, errors.New("riskType: use 1-64 ASCII letters, digits, underscores or hyphens")
	}
	return item, nil
}

func connectorJSON(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		return data
	}
	data = data[2:]
	if len(data)%2 != 0 {
		return nil
	}
	words := make([]uint16, len(data)/2)
	for index := range words {
		words[index] = order.Uint16(data[2*index:])
	}
	return []byte(string(utf16.Decode(words)))
}
