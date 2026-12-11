package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	MinimumCopilotCLIVersion    = "1.0.117"
	MinimumCopilotVSCodeVersion = "1.148.0"
)

func copilotPlugin() Definition {
	return Definition{
		Name: "copilot", Backend: BackendBuiltin, PluginName: "obs-agent-connector",
		AgentCommand: "copilot", BuiltinHookFile: "~/.obs-agent-connector/copilot/registration.json",
		DiscoveryCommandOptional: true,
		ConfigFiles:              []string{"~/.obs-agent-connector/copilot/gtrace.json"}, EnabledJSONPath: []string{"enabled"},
		Resolve: resolveCopilot, ResolveInstall: resolveCopilotInstall, ResolveRemove: resolveCopilot,
		ResolveDiscovery: resolveCopilotDiscovery, ResolveInstalled: installedCopilot,
		RemoveCleanupDetails: []string{"GitHub Copilot native OTLP settings and shared receiver demand"},
	}
}

func resolveCopilot(p Definition) Definition {
	home, _ := os.UserHomeDir()
	p.BuiltinHookFile = filepath.Join(home, ".obs-agent-connector", "copilot", "registration.json")
	p.Markers = []string{p.BuiltinHookFile}
	if command, ok := copilotCLICommand(); ok {
		p.AgentCommand = command
	}
	return p
}

func resolveCopilotInstall(p Definition) (Definition, error) {
	p = resolveCopilot(p)
	if command, ok := copilotCLICommand(); ok && copilotCommandVersionAtLeast(command, MinimumCopilotCLIVersion) {
		p.AgentCommand = command
		return p, nil
	}
	if command, ok := copilotVSCodeCommand(); ok {
		p.AgentCommand = command
		return p, nil
	}
	return Definition{}, fmt.Errorf("GitHub Copilot CLI %s or later, or VS Code %s or later with the new Copilot Harness is required; legacy Local is unsupported", MinimumCopilotCLIVersion, MinimumCopilotVSCodeVersion)
}

func resolveCopilotDiscovery(p Definition) (Definition, bool) {
	resolved, err := resolveCopilotInstall(p)
	return resolved, err == nil
}

func copilotCLICommand() (string, bool) {
	if value := strings.TrimSpace(os.Getenv("COPILOT_BINARY")); value != "" {
		if command, err := exec.LookPath(value); err == nil {
			return command, true
		}
		return "", false
	}
	command, err := exec.LookPath("copilot")
	return command, err == nil
}

func copilotVSCodeCommand() (string, bool) {
	if app := strings.TrimSpace(os.Getenv("COPILOT_VSCODE_APP")); app != "" {
		return copilotVSCodeAppCommand(app)
	}
	for _, name := range []string{"code", "code-insiders"} {
		if command, err := exec.LookPath(name); err == nil && copilotCommandVersionAtLeast(command, MinimumCopilotVSCodeVersion) {
			return command, true
		}
	}
	if runtime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		for _, app := range []string{"/Applications/Visual Studio Code.app", "/Applications/Visual Studio Code - Insiders.app", filepath.Join(home, "Applications", "Visual Studio Code.app")} {
			if command, ok := copilotVSCodeAppCommand(app); ok {
				return command, true
			}
		}
	}
	return "", false
}

func copilotVSCodeAppCommand(app string) (string, bool) {
	path := filepath.Join(app, "Contents", "Resources", "app", "package.json")
	version, err := versionFromJSONFile(path)
	if err != nil || !copilotVersionAtLeast(version, MinimumCopilotVSCodeVersion) {
		return "", false
	}
	command := filepath.Join(app, "Contents", "Resources", "app", "bin", "code")
	info, err := os.Stat(command)
	return command, err == nil && !info.IsDir()
}

func copilotCommandVersionAtLeast(command, minimum string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := copilotVersionOutput(ctx, command)
	if err != nil {
		return false
	}
	match := regexp.MustCompile(`(?:^|\s)v?([0-9]+\.[0-9]+\.[0-9]+)\b`).FindStringSubmatch(string(output))
	return len(match) == 2 && copilotVersionAtLeast(match[1], minimum)
}

func copilotVersionAtLeast(version, minimum string) bool {
	version = strings.SplitN(strings.SplitN(version, "-", 2)[0], "+", 2)[0]
	left, right := strings.Split(version, "."), strings.Split(minimum, ".")
	if len(left) != 3 || len(right) != 3 {
		return false
	}
	for index := range left {
		a, errA := strconv.Atoi(left[index])
		b, errB := strconv.Atoi(right[index])
		if errA != nil || errB != nil {
			return false
		}
		if a != b {
			return a > b
		}
	}
	return true
}

func installedCopilot(p Definition) (string, bool) {
	home, _ := os.UserHomeDir()
	var registration struct {
		Version              int    `json:"version"`
		Executable           string `json:"executable"`
		ConfigFile           string `json:"configFile"`
		SharedReceiverConfig string `json:"sharedReceiverConfig"`
		ActivationVersion    int    `json:"activationVersion"`
		ActivationFile       string `json:"activationFile"`
	}
	path := filepath.Join(home, ".obs-agent-connector", "copilot", "registration.json")
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &registration) != nil || registration.Version != 2 || registration.ActivationVersion != 1 || registration.ActivationFile == "" {
		return "", false
	}
	if !PathExists(registration.Executable) || !PathExists(registration.ConfigFile) || !PathExists(registration.SharedReceiverConfig) {
		return "", false
	}
	// A service-manager failure can leave removal partially completed. The
	// ownership receipt must keep that same installation removable on retry.
	return path, true
}
