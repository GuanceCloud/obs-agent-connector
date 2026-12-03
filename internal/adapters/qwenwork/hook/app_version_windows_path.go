package hook

import (
	"regexp"
	"strings"
)

const qwenWorkWindowsExecutable = "QwenWorkCN.exe"

// Versioned deployments use a numeric build suffix beside the product version.
var qwenWorkWindowsImage = regexp.MustCompile(`(?i)^[a-z]:/(?:[^/]+/)*QwenWorkCN/([0-9]+\.[0-9]+\.[0-9]+)-[0-9]+/` + regexp.QuoteMeta(qwenWorkWindowsExecutable) + "$")

func resolveQwenWorkWindowsVersion(images []string, registryVersion func() string) string {
	var activeVersion string
	for _, image := range images {
		// The process image query returns a Win32 path, possibly with a long-path prefix.
		normalized := strings.TrimPrefix(strings.ReplaceAll(image, `\`, "/"), "//?/")
		match := qwenWorkWindowsImage.FindStringSubmatch(normalized)
		if match == nil {
			continue
		}
		version := match[1]
		if activeVersion != "" && version != activeVersion {
			return registryVersion()
		}
		activeVersion = version
	}
	if activeVersion != "" {
		return activeVersion
	}
	return registryVersion()
}
