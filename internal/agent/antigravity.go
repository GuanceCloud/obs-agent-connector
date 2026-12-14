package agent

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
)

const antigravityHookFile = "~/.gemini/config/hooks.json"

func antigravityPlugin() Definition {
	return Definition{
		Name: "antigravity", Backend: BackendBuiltin, PluginName: "obs-agent-connector",
		AgentCommand: "agy", BuiltinHookFile: antigravityHookFile,
		SupportedPlatforms:       []string{"darwin", "linux", "windows"},
		DiscoveryCommandOptional: true, ResolveDiscovery: discoverAntigravity,
		ResolveInstalled: installedAntigravity, StatusDetails: antigravityStatus,
		Markers:         []string{antigravityHookFile},
		ConfigFiles:     []string{"~/.obs-agent-connector/antigravity/gtrace.json"},
		EnabledJSONPath: []string{"enabled"}, KeepConfigOnRemove: true,
	}
}

func discoverAntigravity(p Definition) (Definition, bool) {
	if _, ok := lookupAgentCommand(p.AgentCommand); ok {
		return p, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p, false
	}
	for _, dir := range []string{"antigravity", "antigravity-ide", "antigravity-cli"} {
		if info, err := os.Stat(filepath.Join(home, ".gemini", dir)); err == nil && info.IsDir() {
			return p, true
		}
	}
	info, err := os.Stat(antigravity.HooksPath(home))
	return p, err == nil && info.Mode().IsRegular()
}

func installedAntigravity(p Definition) (string, bool) {
	path := ExpandHome(p.BuiltinHookFile)
	hooks, err := antigravity.ReadHookSettings(path)
	if err == nil && hooks[antigravity.ManagedHookName] != nil {
		return path, true
	}
	return "", false
}

func antigravityStatus(_ Definition) [][2]string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ANTIGRAVITY_OTEL_ENABLED"))) {
	case "true", "1", "yes", "on":
		return [][2]string{{"Warning", "ANTIGRAVITY_OTEL_ENABLED is set. Native Antigravity OpenTelemetry export may produce duplicate traces alongside the connector."}}
	}
	return nil
}
