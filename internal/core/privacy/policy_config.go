package privacy

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

var errInvalidPolicy = errors.New("content collection is disabled because the privacy policy is unavailable or invalid")

type policyFile struct {
	Defaults json.RawMessage            `json:"defaults"`
	Agents   map[string]json.RawMessage `json:"agents"`
}

type policySection struct {
	Categories map[Category]*bool `json:"categories"`
	Rules      []json.RawMessage  `json:"rules"`
}

type ruleOverride struct {
	ID          string  `json:"id"`
	Enabled     *bool   `json:"enabled"`
	FieldPath   *string `json:"fieldPath"`
	Pattern     *string `json:"pattern"`
	Action      *string `json:"action"`
	Replacement *string `json:"replacement"`
	RiskType    *string `json:"riskType"`
}

// LoadPolicy loads privacy settings from the connector config. On error, the
// returned policy suppresses content, and the error contains no config data.
func LoadPolicy(home, agent string) (Policy, error) {
	path := strings.TrimSpace(os.Getenv("OBS_AGENT_CONNECTOR_CONFIG"))
	if path == "" {
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return Policy{closed: true}, errInvalidPolicy
			}
		}
		path = filepath.Join(home, agentfiles.RootDirectoryName, "config.json")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Policy{}, nil
	}
	if err != nil {
		return Policy{closed: true}, errInvalidPolicy
	}

	data = connectorJSON(data)
	var connector map[string]json.RawMessage
	if json.Unmarshal(data, &connector) != nil || connector == nil {
		return Policy{closed: true}, errInvalidPolicy
	}
	raw, present := connector["privacy"]
	if !present {
		return Policy{}, nil
	}
	policy, err := parsePolicy(raw, agent)
	if err != nil {
		return Policy{closed: true}, errInvalidPolicy
	}
	policy.fingerprint = policy.computeFingerprint()
	return policy, nil
}

func parsePolicy(raw json.RawMessage, agent string) (Policy, error) {
	var file policyFile
	if !decodePolicyObject(raw, &file) {
		return Policy{}, errInvalidPolicy
	}
	rules := append([]rule(nil), builtinRules...)
	var defaults policySection
	if file.Defaults != nil {
		if !decodePolicyObject(file.Defaults, &defaults) {
			return Policy{}, errInvalidPolicy
		}
		var ok bool
		rules, ok = mergeRules(rules, defaults.Rules)
		if !ok || !validCategories(defaults.Categories) {
			return Policy{}, errInvalidPolicy
		}
	}
	policy := Policy{categories: defaults.Categories, rules: rules}
	for name, raw := range file.Agents {
		var section policySection
		if !decodePolicyObject(raw, &section) || !validCategories(section.Categories) {
			return Policy{}, errInvalidPolicy
		}
		agentRules, ok := mergeRules(rules, section.Rules)
		if !ok {
			return Policy{}, errInvalidPolicy
		}
		if name != agent {
			continue
		}
		policy.categories = make(map[Category]*bool)
		for category, enabled := range defaults.Categories {
			policy.categories[category] = enabled
		}
		for category, enabled := range section.Categories {
			policy.categories[category] = enabled
		}
		policy.rules = agentRules
	}
	return policy, nil
}

func decodePolicyObject(data json.RawMessage, target any) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return false
	}
	for _, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return false
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil
}

func validCategories(values map[Category]*bool) bool {
	for category, enabled := range values {
		if !validCategory(category) || enabled == nil {
			return false
		}
	}
	return true
}

// A layer patches its inherited rules by ID and takes precedence over them.
func mergeRules(inherited []rule, overrides []json.RawMessage) ([]rule, bool) {
	if len(overrides) == 0 {
		return inherited, true
	}
	byID := make(map[string]rule, len(inherited))
	for _, item := range inherited {
		byID[item.id] = item
	}
	merged := make([]rule, 0, len(inherited)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, raw := range overrides {
		var override ruleOverride
		if !decodePolicyObject(raw, &override) || !validLabel(override.ID) || seen[override.ID] {
			return nil, false
		}
		item, ok := override.apply(byID[override.ID])
		if !ok {
			return nil, false
		}
		seen[item.id] = true
		merged = append(merged, item)
	}
	for _, item := range inherited {
		if !seen[item.id] {
			merged = append(merged, item)
		}
	}
	return merged, true
}

func (o ruleOverride) apply(item rule) (rule, bool) {
	if item.id == "" {
		item = rule{id: o.ID, enabled: true}
	}
	item.configured = true
	if o.Enabled != nil {
		item.enabled = *o.Enabled
	}
	if o.FieldPath != nil {
		item.path = nil
		if *o.FieldPath != "" {
			if !validFieldPath(*o.FieldPath) {
				return rule{}, false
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
				return rule{}, false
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
	default:
		return rule{}, false
	}
	return item, (len(item.path) != 0 || item.pattern != nil || item.matchKey) &&
		(item.riskType == "" || validLabel(item.riskType))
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
