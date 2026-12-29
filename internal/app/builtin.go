package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/desktop"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	agent "github.com/GuanceCloud/obs-agent-connector/internal/agent"
	sharedreceiver "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

var installCodexAdapter = telemetryinstall.InstallCodex
var installCopilotAdapter = telemetryinstall.InstallCopilot
var startCopilotReceiver = func(configFile, executable string) error {
	return (sharedreceiver.Service{ConfigPath: configFile, Executable: executable}).Reconcile()
}

func installBuiltinAdapter(p agent.Definition, input installInput, noConfig bool) error {
	executable, err := currentExecutable()
	if err != nil {
		return fmt.Errorf("resolve connector executable: %w", err)
	}
	printSingleDetail("Runtime", executable)
	switch p.Name {
	case "antigravity":
		err = telemetryinstall.InstallAntigravity(telemetryinstall.CodexOptions{
			SourceExecutable: executable, Endpoint: input.Endpoint, TracePath: input.TracePath,
			MetricsPath: input.MetricsPath, InstallType: fixedType, XToken: input.XToken,
			Headers: input.Headers, ResourceAttributes: builtinResourceAttributes(input),
			CaptureContent: input.CaptureContent, MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Start a new Antigravity session or restart the client to load the hooks.")
		}
	case copilottarget.CLI, copilottarget.VSCode:
		result, installErr := installCopilotAdapter(telemetryinstall.CopilotOptions{
			Target:              p.Name,
			VSCodeCommand:       p.AgentCommand,
			StartSharedReceiver: startCopilotReceiver,
			CodexOptions: telemetryinstall.CodexOptions{
				SourceExecutable: executable, DestinationExecutable: executable,
				Endpoint: input.Endpoint, TracePath: input.TracePath, MetricsPath: input.MetricsPath,
				InstallType: fixedType, XToken: input.XToken, Headers: input.Headers,
				ResourceAttributes: builtinResourceAttributes(input), CaptureContent: input.CaptureContent,
				MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
			},
		})
		err = installErr
		if hint, ok := receiverInstallPortHint(err, p.Name, currentGOOS, noConfig); ok {
			return hint
		}
		if err == nil {
			printSingleDetail("Activation", "A managed launcher injects telemetry settings only into the selected Copilot process. The parent shell environment is preserved.")
			printSingleDetail("Boundary", "Tools, MCP servers, and child Agents may inherit the Copilot process environment.")
			printSingleDetail("Scope", copilottarget.DisplayName(p.Name))
			if result.ReceiverStarted {
				printSingleDetail("Receiver", "Using the shared user service; pending telemetry stays in bounded memory only.")
			}

			if len(result.CLIProfileFiles) > 0 {
				printSingleDetail("CLI", "After installation or update, open a new terminal window or tab, then run copilot.")
				printSingleDetail("CLI note", "Close existing terminals after removal; their loaded launch function remains until the shell exits.")
			} else if p.Name == copilottarget.CLI {
				printSingleDetail("CLI", "No supported CLI launch function was configured for this installation.")
			}
			if result.HarnessCommand != "" && len(result.VSCodeSettingsFiles) > 0 {
				printSingleDetail("Note", "Fully quit VS Code, then restart it to load the Copilot-only native runtime launcher. No editor-wide OTel environment is configured.")
				if !noConfig {
					printSingleDetail("VS Code titles", "Install defaults an unset chat.agentHost.experimental.titleGeneration to activeAgent; existing choices are preserved. Set utility to restore utility naming; separate title Sessions and Token usage may reappear. This application-level preference affects new Harness Sessions, including other providers, not Copilot CLI.")
				}
			}
			if p.Name == copilottarget.VSCode && len(result.VSCodeSettingsFiles) == 0 {
				printSingleDetail("VS Code", "No matching native runtime and user settings were configured; rerun installation after initializing a supported VS Code installation.")
			}
		}
	case "devin":
		err = telemetryinstall.InstallDevin(telemetryinstall.CodexOptions{
			SourceExecutable: executable, Endpoint: input.Endpoint, TracePath: input.TracePath,
			MetricsPath: input.MetricsPath, InstallType: fixedType, XToken: input.XToken,
			Headers: input.Headers, ResourceAttributes: builtinResourceAttributes(input),
			CaptureContent: input.CaptureContent, MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Start a new Devin CLI session or restart Devin Desktop to load the hooks.")
		}
	case "qwenwork-cn":
		_, err = telemetryinstall.InstallQwenWork(telemetryinstall.QwenWorkOptions{
			CodeBuddyOptions: telemetryinstall.CodeBuddyOptions{
				SourceExecutable: executable, DestinationExecutable: executable,
				Endpoint: input.Endpoint, TracePath: input.TracePath, MetricsPath: input.MetricsPath,
				InstallType: fixedType, XToken: input.XToken, Headers: input.Headers,
				ResourceAttributes: builtinResourceAttributes(input), CaptureContent: input.CaptureContent,
				MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
			},
		})
		if err == nil {
			if !noConfig && (input.Enabled == nil || *input.Enabled) {
				printSingleDetail("Token usage", "Enabled QODERCN_EXPOSE_TOKEN_USAGE=1 in the QwenWork CN profile .env. Process or project overrides may take precedence.")
			}
			printSingleDetail("Note", "Start a new QwenWork CN conversation to load local Hooks. Personal free was verified on 1.2.5; enterprise policies may override local settings.")
		}
	case "pi":
		piVersion, versionErr := agent.PiVersion(p.AgentCommand)
		if versionErr != nil {
			return versionErr
		}
		attributes := append(builtinResourceAttributes(input), "agent_version="+piVersion)
		_, err = telemetryinstall.InstallPi(telemetryinstall.CodexOptions{
			SourceExecutable: executable, Endpoint: input.Endpoint, TracePath: input.TracePath,
			MetricsPath: input.MetricsPath, InstallType: fixedType, XToken: input.XToken,
			Headers: input.Headers, ResourceAttributes: attributes, CaptureContent: input.CaptureContent,
			MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Start a new Pi session or run /reload to load the telemetry extension.")
		}
	case "omp":
		ompVersion, versionErr := agent.OMPVersion(p.AgentCommand)
		if versionErr != nil {
			return versionErr
		}
		attributes := append(builtinResourceAttributes(input), "agent_version="+ompVersion)
		_, err = telemetryinstall.InstallOMP(telemetryinstall.CodexOptions{
			SourceExecutable: executable, Endpoint: input.Endpoint, TracePath: input.TracePath,
			MetricsPath: input.MetricsPath, InstallType: fixedType, XToken: input.XToken,
			Headers: input.Headers, ResourceAttributes: attributes, CaptureContent: input.CaptureContent,
			MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Fully exit and restart OMP to load the telemetry extension. /reload-plugins does not reload JavaScript extensions.")
		}
	case "workbuddy":
		_, err = telemetryinstall.InstallWorkBuddy(telemetryinstall.WorkBuddyOptions{
			ProfileDir: agent.ExpandHome(strings.TrimSuffix(p.BuiltinHookFile, "/settings.json")),
			CodeBuddyOptions: telemetryinstall.CodeBuddyOptions{
				SourceExecutable: executable, DestinationExecutable: executable,
				Endpoint: input.Endpoint, TracePath: input.TracePath, MetricsPath: input.MetricsPath,
				InstallType: fixedType, XToken: input.XToken, Headers: append([]string{}, input.Headers...),
				ResourceAttributes: builtinResourceAttributes(input), CaptureContent: input.CaptureContent,
				MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
			},
		})
		if err == nil {
			printSingleDetail("Note", "Restart WorkBuddy before the next conversation to load the built-in Hooks and unload the previous plugin. If settings are overwritten on exit, rerun installation after quitting WorkBuddy.")
		}
	case "claude":
		_, err = telemetryinstall.InstallClaude(telemetryinstall.ClaudeOptions{
			SourceExecutable:      executable,
			DestinationExecutable: executable,
			Endpoint:              input.Endpoint,
			TracePath:             input.TracePath,
			MetricsPath:           input.MetricsPath,
			InstallType:           fixedType,
			XToken:                input.XToken,
			Headers:               append([]string{}, input.Headers...),
			ResourceAttributes:    builtinResourceAttributes(input),
			CaptureContent:        input.CaptureContent,
			MaxChars:              input.MaxChars,
			Enabled:               input.Enabled,
			NoConfig:              noConfig,
		})
	case "codebuddy":
		_, err = telemetryinstall.InstallCodeBuddy(telemetryinstall.CodeBuddyOptions{
			SourceExecutable: executable, DestinationExecutable: executable,
			Endpoint: input.Endpoint, TracePath: input.TracePath, MetricsPath: input.MetricsPath,
			InstallType: fixedType, XToken: input.XToken, Headers: append([]string{}, input.Headers...),
			ResourceAttributes: builtinResourceAttributes(input), CaptureContent: input.CaptureContent,
			MaxChars: input.MaxChars, Enabled: input.Enabled, NoConfig: noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Restart CodeBuddy if the reconciled Hook is not picked up automatically.")
		}
	case "codex":
		// A direct update can reach reconciliation with the default command.
		if noConfig && p.AgentCommand == "codex" && p.ResolveInstall != nil {
			p, err = p.ResolveInstall(p)
			if err != nil {
				return err
			}
		}
		hooksFile := agent.ExpandHome(p.BuiltinHookFile)
		result, installErr := installCodexAdapter(telemetryinstall.CodexOptions{
			SourceExecutable:      executable,
			DestinationExecutable: executable,
			CodexHome:             filepath.Dir(hooksFile),
			HooksFile:             hooksFile,
			CodexCommand:          p.AgentCommand,
			Endpoint:              input.Endpoint,
			TracePath:             input.TracePath,
			MetricsPath:           input.MetricsPath,
			InstallType:           fixedType,
			XToken:                input.XToken,
			Headers:               append([]string{}, input.Headers...),
			ResourceAttributes:    builtinResourceAttributes(input),
			CaptureContent:        input.CaptureContent,
			MaxChars:              input.MaxChars,
			Enabled:               input.Enabled,
			NoConfig:              noConfig,
		})
		err = installErr
		if err == nil {
			if result.TrustSkipped {
				printSingleDetail("Trust", "skipped")
			} else {
				printSingleDetail("Trust", "granted")
			}
		}
	case "cursor":
		_, err = telemetryinstall.InstallCursor(telemetryinstall.CursorOptions{
			SourceExecutable:      executable,
			DestinationExecutable: executable,
			Endpoint:              input.Endpoint,
			TracePath:             input.TracePath,
			MetricsPath:           input.MetricsPath,
			InstallType:           fixedType,
			XToken:                input.XToken,
			Headers:               append([]string{}, input.Headers...),
			ResourceAttributes:    builtinResourceAttributes(input),
			CaptureContent:        input.CaptureContent,
			MaxChars:              input.MaxChars,
			Enabled:               input.Enabled,
			NoConfig:              noConfig,
		})
	case "dcode":
		_, err = telemetryinstall.InstallDcode(telemetryinstall.DcodeOptions{
			SourceExecutable:      executable,
			DestinationExecutable: executable,
			Endpoint:              input.Endpoint,
			TracePath:             input.TracePath,
			MetricsPath:           input.MetricsPath,
			InstallType:           fixedType,
			XToken:                input.XToken,
			Headers:               append([]string{}, input.Headers...),
			ResourceAttributes:    builtinResourceAttributes(input),
			CaptureContent:        input.CaptureContent,
			MaxChars:              input.MaxChars,
			Enabled:               input.Enabled,
			NoConfig:              noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Start a new dcode session or run /reload to load the reconciled Hooks.")
			printSingleDetail("Fallback", "Failed sessions are exported when Dcode emits SessionEnd with reason=other; provider error details remain unavailable.")
		}
	case "grok":
		knownVersion, versionErr := agent.ValidateGrokVersion(p.AgentCommand)
		if versionErr != nil {
			err = versionErr
			break
		}
		if !knownVersion {
			printSingleDetail("Warning", "Could not determine the Grok Build version; continuing installation, but Grok Build "+agent.MinimumGrokVersion+" or later is required.")
		}
		resourceAttributes := builtinResourceAttributes(input)
		if grokVersion, detected := agent.DetectGrokVersion(p.AgentCommand); detected {
			resourceAttributes = append(resourceAttributes, "agent_version="+grokVersion)
		}
		_, err = telemetryinstall.InstallGrok(telemetryinstall.GrokOptions{
			SourceExecutable:      executable,
			DestinationExecutable: executable,
			Endpoint:              input.Endpoint,
			TracePath:             input.TracePath,
			MetricsPath:           input.MetricsPath,
			InstallType:           fixedType,
			XToken:                input.XToken,
			Headers:               append([]string{}, input.Headers...),
			ResourceAttributes:    resourceAttributes,
			CaptureContent:        input.CaptureContent,
			MaxChars:              input.MaxChars,
			Enabled:               input.Enabled,
			NoConfig:              noConfig,
		})
		if err == nil {
			printSingleDetail("Note", "Start a new Grok session or press l in the Hooks tab to load the reconciled global Hooks.")
		}
	case "kiro":
		_, err = telemetryinstall.InstallKiro(telemetryinstall.KiroOptions{
			SourceExecutable:      executable,
			DestinationExecutable: executable,
			Endpoint:              input.Endpoint,
			TracePath:             input.TracePath,
			MetricsPath:           input.MetricsPath,
			InstallType:           fixedType,
			XToken:                input.XToken,
			Headers:               append([]string{}, input.Headers...),
			ResourceAttributes:    builtinResourceAttributes(input),
			CaptureContent:        input.CaptureContent,
			MaxChars:              input.MaxChars,
			Enabled:               input.Enabled,
			NoConfig:              noConfig,
		})
		if err == nil {
			printSingleDetail("Scope", "Kiro telemetry requires an interactive V3 TTY session started with kiro-cli chat --v3; default V2 and --no-interactive sessions do not load global Hooks.")
		}
	default:
		return fmt.Errorf("%s does not have a built-in telemetry adapter", p.Name)
	}
	if err != nil {
		return fmt.Errorf("install built-in %s adapter: %w", p.Name, err)
	}
	return nil
}

func syncBuiltinRuntime(p agent.Definition) error {
	if copilottarget.Valid(p.Name) {
		if err := telemetryinstall.ReconcileCopilotSettings("", p.Name, startCopilotReceiver); err != nil {
			return fmt.Errorf("Copilot config was saved, but its managed activation settings could not be synchronized: %w", err)
		}
	}
	return nil
}

func removeBuiltinAdapter(p agent.Definition, home string, options telemetryinstall.RemoveOptions) error {
	if copilottarget.Valid(p.Name) {
		options.SharedReceiverReconcile = startCopilotReceiver
	}
	if options.KeepClaudeLedger {
		printSingleDetail("Shared Claude upload state", "Kept for Claude Desktop, including any configured state_dir.")
	}
	result, err := telemetryinstall.RemoveAdapter(p.Name, home, options)
	if err != nil {
		return err
	}
	if p.Name != desktop.Name {
		printSingleDetail("Hook", removedOrKept(result.HookRemoved))
	}
	printSingleDetail("Config", removedOrKept(result.ConfigRemoved))
	if options.PurgeManaged {
		printSingleDetail("Managed Files", removedOrKept(result.ManagedFilesRemoved))
	}
	if options.PurgeState {
		printSingleDetail("State", removedOrKept(result.StatePurged))
	}
	if p.Name == "claude" || p.Name == "codex" || p.Name == "cursor" {
		removeBuiltinLegacyResidue(p)
	}
	return nil
}

func removeBuiltinLegacyResidue(p agent.Definition) {
	for _, command := range p.RemoveCmds {
		if len(command) == 0 {
			continue
		}
		if _, err := exec.LookPath(command[0]); err != nil {
			printSingleDetail("Skip", fmt.Sprintf("%s was not found: %s", command[0], strings.Join(command, " ")))
			continue
		}
		printSingleDetail("Command", strings.Join(command, " "))
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Stdin = os.Stdin
		if err := cmd.Run(); err != nil {
			printSingleDetail("Warning", fmt.Sprintf("legacy %s removal command failed; continuing: %v", p.Name, err))
		}
	}

	if p.RemoveCleanup != nil {
		for _, item := range p.RemoveCleanupDetails {
			printSingleDetail("Cleanup", item)
		}
		if err := p.RemoveCleanup(p); err != nil {
			printSingleDetail("Warning", fmt.Sprintf("legacy %s cleanup failed; continuing: %v", p.Name, err))
		}
	}

	for _, path := range p.RemovePaths {
		expanded := agent.ExpandHome(path)
		if !agent.PathExists(expanded) {
			continue
		}
		printSingleDetail("Cleanup", agent.DisplayPath(expanded))
		if err := os.RemoveAll(expanded); err != nil {
			printSingleDetail("Warning", fmt.Sprintf("failed to remove %s; continuing: %v", agent.DisplayPath(expanded), err))
		}
	}
}

func removedOrKept(removed bool) string {
	if removed {
		return "removed"
	}
	return "kept"
}

func builtinResourceAttributes(input installInput) []string {
	values := append([]string{}, input.GlobalTags...)
	if strings.TrimSpace(input.AgentID) != "" {
		values = append(values, "agent_id="+input.AgentID)
	}
	if strings.TrimSpace(input.AgentName) != "" {
		values = append(values, "agent_name="+input.AgentName)
	}
	return values
}

func installedPluginVersion(p agent.Definition) string {
	if p.IsBuiltin() {
		return version
	}
	return agent.InstalledVersion(p)
}
