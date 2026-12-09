package privacy

import (
	"regexp"
	"strings"
)

// JavaScript's \s includes ECMAScript whitespace and line terminators.
const bridgeSpace = `\x09-\x0D\x20\x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}`

var bridgeCredentialRules = []rule{
	credentialTextRule("credential-private-key-block",
		regexp.MustCompile(`(?s)-----BEGIN[ \t]+(?:[A-Z0-9]+[ \t]+)*PRIVATE[ \t]+KEY-----.*?-----END[ \t]+(?:[A-Z0-9]+[ \t]+)*PRIVATE[ \t]+KEY-----`), "[REDACTED PRIVATE KEY]"),
	credentialTextRule("credential-private-key-remainder",
		regexp.MustCompile(`(?s)-----BEGIN[ \t]+(?:[A-Z0-9]+[ \t]+)*PRIVATE[ \t]+KEY-----.*`), "[REDACTED PRIVATE KEY]"),
	credentialTextRule("credential-header",
		regexp.MustCompile(`\b(`+bridgeWords("authorization", "cookie")+`)[`+bridgeSpace+`]*:[`+bridgeSpace+`]*[^\r\n]+`), "$1: [REDACTED]"),
	credentialTextRule("credential-bearer",
		regexp.MustCompile(`\b`+bridgeWords("bearer")+`[`+bridgeSpace+`]+[A-Za-z0-9._~+/=-]+`), "Bearer [REDACTED]"),
	credentialTextRule("credential-assignment",
		regexp.MustCompile(`\b(`+bridgeWords("password", "passwd", "secret", "token", "api[-_ ]?key", "access[-_ ]?key")+`)[`+bridgeSpace+`]*[:=][`+bridgeSpace+`]*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^`+bridgeSpace+`,;]+)`), "$1=[REDACTED]"),
	credentialTextRule("credential-token",
		regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9_]{12,})\b`), masked),
}

// Compile ASCII case pairs as used by the JavaScript patterns with /i and
// without /u. The Go equivalent with (?i) includes additional Unicode folds.
func bridgeWords(alternatives ...string) string {
	var result strings.Builder
	for index, word := range alternatives {
		if index > 0 {
			result.WriteByte('|')
		}
		for _, char := range word {
			if char >= 'a' && char <= 'z' {
				result.WriteByte('[')
				result.WriteRune(char)
				result.WriteRune(char - ('a' - 'A'))
				result.WriteByte(']')
			} else {
				result.WriteRune(char)
			}
		}
	}
	return result.String()
}

func (w policyWalker) implicitBridgeRuleEnabled(id string) bool {
	for _, rule := range w.rules {
		if rule.id == id {
			return rule.enabled && !rule.configured
		}
	}
	return false
}

func (w policyWalker) matchPattern(rule rule, text string) bool {
	if rule.pattern.MatchString(text) {
		return true
	}
	if w.bridge && !rule.configured {
		for _, candidate := range bridgeCredentialRules {
			if candidate.id == rule.id {
				return candidate.pattern.MatchString(text)
			}
		}
	}
	return false
}

// A string encoded as JSON can contain text spanning several JSON tokens.
// The bridge's implicit detectors also inspect that original representation.
func (w policyWalker) detectBridgeText(text string, path []string) {
	for _, rule := range w.rules {
		if rule.enabled && !rule.configured && rule.riskType != "" && rule.pattern != nil && w.matchPattern(rule, text) {
			w.findings.add(Finding{
				RuleID:    rule.id,
				RiskType:  rule.riskType,
				Category:  w.category,
				FieldPath: w.findingPath(path),
			})
		}
	}
}
