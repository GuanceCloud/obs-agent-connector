package privacy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

var defaultFingerprint = (Policy{}).computeFingerprint()
var closedFingerprint = (Policy{closed: true}).computeFingerprint()

// Fingerprint identifies the effective policy for local snapshot replay.
// It includes ordered rules and resolved category switches.
func (p Policy) Fingerprint() string {
	if p.requiredCredentials {
		p.requiredCredentials = false
		sum := sha256.Sum256([]byte("required-credentials-v1:" + p.Fingerprint()))
		return hex.EncodeToString(sum[:])
	}
	switch {
	case p.closed:
		return closedFingerprint
	case p.fingerprint != "":
		return p.fingerprint
	case p.rules == nil && p.categories == nil:
		return defaultFingerprint
	default:
		return p.computeFingerprint()
	}
}

func (p Policy) computeFingerprint() string {
	sum := sha256.New()
	fmt.Fprintf(sum, "privacy-policy-v1\t%t\n", p.closed)
	for _, category := range []Category{UserInput, AssistantOutput, ToolArguments, ToolResults, SystemInstructions, Attachments} {
		fmt.Fprintf(sum, "%s\t%t\n", category, p.Allows("full", category))
	}
	rules := p.rules
	if rules == nil {
		rules = builtinRules
	}
	for _, rule := range rules {
		if rule.category != "" {
			fmt.Fprintf(sum, "category=%q\n", rule.category)
		}
		pattern := ""
		if rule.pattern != nil {
			pattern = rule.pattern.String()
		}
		fmt.Fprintf(sum, "%q\t%t\t%t\t%q\t%q\t%t\t%q\t%q\t%t\t%q\n",
			rule.id, rule.enabled, rule.configured, rule.path, pattern, rule.matchKey,
			rule.action, rule.replacement, rule.expandReplacement, rule.riskType)
	}
	for _, rule := range bridgeCredentialRules {
		fmt.Fprintf(sum, "%q\t%q\t%q\n", rule.id, rule.pattern.String(), rule.replacement)
	}
	return hex.EncodeToString(sum.Sum(nil))
}
