package agent

import (
	"regexp"
	"strings"
)

type copilotVersionResource struct {
	ProductName    string
	ProductVersion string
}

var copilotProductVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

func validCopilotProductVersion(value string) bool {
	if !copilotProductVersionPattern.MatchString(value) || !copilotVersionAtLeast(value, "0.0.0") {
		return false
	}
	base := strings.SplitN(value, "+", 2)[0]
	if _, prerelease, exists := strings.Cut(base, "-"); exists {
		for _, identifier := range strings.Split(prerelease, ".") {
			if len(identifier) > 1 && identifier[0] == '0' && strings.Trim(identifier, "0123456789") == "" {
				return false
			}
		}
	}
	return true
}

func copilotVersionFromResources(entries []copilotVersionResource) (string, bool) {
	version := ""
	for _, entry := range entries {
		// A bundled runtime's FileVersion (for example Bun) is not the CLI
		// version. Only the explicitly identified CLI ProductVersion qualifies.
		if entry.ProductName != "GitHub Copilot CLI" {
			continue
		}
		value := strings.TrimSpace(entry.ProductVersion)
		if !validCopilotProductVersion(value) {
			return "", false
		}
		if version != "" && version != value {
			return "", false
		}
		version = value
	}
	return version, version != ""
}
