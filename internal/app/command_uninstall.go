package app

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/desktop"
	agent "github.com/GuanceCloud/obs-agent-connector/internal/agent"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

var currentExecutable = os.Executable
var currentEvalSymlinks = filepath.EvalSymlinks

func uninstallConnector(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	yes := fs.Bool("yes", false, "Skip connector confirmation")
	dryRun := fs.Bool("dry-run", false, "Print what would be removed")
	keepConfig := fs.Bool("keep-config", false, "Keep connector config files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unrecognized uninstall arguments: %s", strings.Join(fs.Args(), " "))
	}

	desktopPaths, desktopPathsErr := managedDesktopPaths()
	executablePath, err := uninstallExecutablePath(desktopPaths.RuntimePath)
	if err != nil {
		return err
	}

	configPath, err := connectorConfigPath()
	if err != nil {
		return err
	}

	removeDesktopMachine, err := uninstallDesktopMachineFilesPresent(desktopPathsErr)
	if err != nil {
		return err
	}

	installDir := filepath.Dir(executablePath)
	pathLine := fmt.Sprintf("export PATH=\"%s:$PATH\"", installDir)
	unixPathFiles := pathCleanupCandidates(pathLine)

	fmt.Println("Uninstall plan:")
	rows := make([][2]string, 0, 7+len(unixPathFiles))
	rows = append(rows, [2]string{"Binary", executablePath})
	rows = append(rows, [2]string{"OTLP receiver", "stop and remove the shared user service"})
	managedFilesMode := "Remove managed config, logs, and state."
	if *keepConfig {
		managedFilesMode = "Keep managed config and remove Hooks, logs, and state."
	}
	rows = append(rows, [2]string{"Built-in Agents", "Clean up current-user integrations for antigravity, claude, claude-desktop, codebuddy, codex, copilot-cli, copilot-vscode, cursor, dcode, devin, grok, kiro, omp, pi, qwenwork-cn, and workbuddy. " + managedFilesMode})
	if removeDesktopMachine {
		rows = append(rows, managedDesktopPlan(desktopPaths)...)
	}
	if *keepConfig {
		rows = append(rows, [2]string{"Config", "keep " + configPath})
	} else {
		rows = append(rows, [2]string{"Config", "remove " + configPath})
	}
	if currentGOOS == "windows" {
		rows = append(rows, [2]string{"User PATH", "remove " + installDir + " if present"})
	} else {
		if len(unixPathFiles) == 0 {
			rows = append(rows, [2]string{"Shell PATH", "no managed entry found"})
		} else {
			for _, path := range unixPathFiles {
				rows = append(rows, [2]string{"Shell PATH", "remove managed entry from " + path})
			}
		}
	}
	printDetails(rows)

	if *dryRun {
		return nil
	}

	if !*yes {
		ok, err := confirm("Continue uninstall?", false)
		if err != nil {
			return err
		}
		if !ok {
			printSingleDetail("Result", "canceled")
			return nil
		}
		present, err := uninstallDesktopMachineFilesPresent(desktopPathsErr)
		if err != nil {
			return err
		}
		if present && !removeDesktopMachine {
			printDetails(managedDesktopPlan(desktopPaths))
		}
		removeDesktopMachine = present
	}

	// Stop the shared user service before removing any managed executable.
	if err := removeReceiver(receiver.Service{}, *keepConfig); err != nil {
		return fmt.Errorf("stop shared receiver before uninstall: %w", err)
	}

	desktopHome, err := uninstallDesktopHome(removeDesktopMachine)
	if err != nil {
		return err
	}
	if removeDesktopMachine {
		if err := uninstallDesktopMachineFiles(); err != nil {
			return err
		}
	}

	for _, adapter := range []string{desktop.Name, "antigravity", "claude", "codebuddy", "codex", "copilot-cli", "copilot-vscode", "cursor", "dcode", "devin", "grok", "kiro", "omp", "pi", "qwenwork-cn", "workbuddy"} {
		selected := agent.ResolveForRemove([]agent.Definition{agent.Get(adapter)})
		if len(selected) == 0 {
			continue
		}
		home := ""
		if adapter == desktop.Name {
			home = desktopHome
		}
		if err := removeBuiltinAdapter(selected[0], home, telemetryinstall.RemoveOptions{
			PurgeState:   true,
			PurgeManaged: !*keepConfig,
		}); err != nil {
			if adapter == "claude" || adapter == desktop.Name || (adapter == "copilot-cli" || adapter == "copilot-vscode") {
				return fmt.Errorf("remove built-in %s: %w", adapter, err)
			}
			printSingleDetail("Warning", fmt.Sprintf("failed to remove built-in %s; continuing uninstall: %v", adapter, err))
		}
	}

	if !*keepConfig {
		if err := removeFileIfExists(configPath); err != nil {
			return err
		}
		if err := removeDirIfEmpty(filepath.Dir(configPath)); err != nil {
			return err
		}
	}

	if currentGOOS == "windows" {
		if err := removeInstallDirFromWindowsUserPath(installDir); err != nil {
			return err
		}
	} else {
		for _, path := range unixPathFiles {
			if err := removePathLineFromFile(path, pathLine); err != nil {
				return err
			}
		}
	}

	if currentGOOS == "windows" {
		if err := scheduleWindowsSelfDelete(executablePath); err != nil {
			return err
		}
		printSingleDetail("Result", "uninstall scheduled")
		printSingleDetail("Note", "Close this shell after the command exits if the executable remains locked.")
		return nil
	}

	if err := removeFileIfExists(executablePath); err != nil {
		return err
	}
	printSingleDetail("Result", "uninstalled")
	return nil
}

func uninstallExecutablePath(machineRuntime string) (string, error) {
	path, err := currentExecutable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	resolvedPath := path
	if resolved, err := currentEvalSymlinks(path); err == nil {
		resolvedPath = resolved
	}
	if isManagedDesktopExecutable(path, resolvedPath, machineRuntime) {
		return "", errors.New("run obs-agent-connector uninstall from the regular connector CLI to remove the Claude Desktop machine registration and connector")
	}
	return resolvedPath, nil
}

func isManagedDesktopExecutable(path, resolvedPath, machineRuntime string) bool {
	if machineRuntime == "" {
		return false
	}
	runtimePath := filepath.Clean(machineRuntime)
	if runtimePath == filepath.Clean(path) || runtimePath == filepath.Clean(resolvedPath) {
		return true
	}
	runtimeInfo, err := os.Stat(runtimePath)
	if err != nil {
		return false
	}
	executableInfo, err := os.Stat(resolvedPath)
	return err == nil && os.SameFile(runtimeInfo, executableInfo)
}

func uninstallDesktopHome(machineFilesPresent bool) (string, error) {
	if !desktop.SupportsManagedOS(currentGOOS) {
		return "", nil
	}
	home, err := managedDesktopHome()
	if err == nil {
		return home, nil
	}
	if machineFilesPresent && !errors.Is(err, desktop.ErrNotSessionAccount) {
		return "", fmt.Errorf("resolve Claude Desktop account home: %w", err)
	}
	return "", nil
}

func uninstallDesktopMachineFilesPresent(pathsErr error) (bool, error) {
	if !desktop.SupportsManagedOS(currentGOOS) {
		return false, nil
	}
	state, err := managedDesktopState()
	if err != nil {
		return false, fmt.Errorf("inspect Claude Desktop machine files for uninstall: %w", err)
	}
	if !state.Policy && !state.Runtime {
		return false, nil
	}
	if pathsErr != nil {
		return false, fmt.Errorf("resolve Claude Desktop machine paths for uninstall: %w", pathsErr)
	}
	return true, nil
}

func uninstallDesktopMachineFiles() error {
	if err := removeManagedDesktop(""); err != nil {
		return fmt.Errorf("remove Claude Desktop machine files: %w", err)
	}
	state, err := managedDesktopState()
	if err != nil {
		return fmt.Errorf("verify Claude Desktop machine file removal: %w", err)
	}
	if state.Policy || state.Runtime {
		return errors.New("Claude Desktop machine files remain after removal. Retry uninstall from the regular connector CLI")
	}
	printSingleDetail("Claude Desktop registration", "Machine Hook policy and runtime removed.")
	return nil
}

func pathCleanupCandidates(pathLine string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	candidates := []string{
		filepath.Join(home, ".zshrc"),
		filepath.Join(home, ".bashrc"),
		filepath.Join(home, ".profile"),
	}
	out := make([]string, 0, len(candidates))
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if strings.Contains(string(data), pathLine) {
			out = append(out, path)
		}
	}
	return out
}

func removePathLineFromFile(path string, pathLine string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	updated, changed := removePathLineFromContent(string(data), pathLine)
	if !changed {
		return nil
	}
	return os.WriteFile(path, []byte(updated), 0o644)
}

func removePathLineFromContent(content string, pathLine string) (string, bool) {
	lines := strings.Split(content, "\n")
	filtered := make([]string, 0, len(lines))
	changed := false
	for _, line := range lines {
		if strings.TrimSpace(line) == pathLine {
			changed = true
			continue
		}
		filtered = append(filtered, line)
	}
	if !changed {
		return content, false
	}
	return strings.Join(filtered, "\n"), true
}

func removePathEntry(pathValue string, installDir string, separator string) (string, bool) {
	parts := strings.Split(pathValue, separator)
	filtered := make([]string, 0, len(parts))
	changed := false
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part), installDir) {
			changed = true
			continue
		}
		filtered = append(filtered, part)
	}
	return strings.Join(filtered, separator), changed
}

func removeFileIfExists(path string) error {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.Remove(path)
}

func removeDirIfEmpty(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(entries) > 0 {
		return nil
	}
	return os.Remove(path)
}
