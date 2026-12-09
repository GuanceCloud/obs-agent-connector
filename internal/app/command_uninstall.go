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
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

var currentExecutable = os.Executable
var currentEvalSymlinks = filepath.EvalSymlinks

func uninstallConnector(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	yes := fs.Bool("yes", false, "Skip confirmation")
	dryRun := fs.Bool("dry-run", false, "Print what would be removed")
	keepConfig := fs.Bool("keep-config", false, "Keep connector config files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unrecognized uninstall arguments: %s", strings.Join(fs.Args(), " "))
	}

	executablePath, err := uninstallExecutablePath()
	if err != nil {
		return err
	}

	configPath, err := connectorConfigPath()
	if err != nil {
		return err
	}

	installDir := filepath.Dir(executablePath)
	pathLine := fmt.Sprintf("export PATH=\"%s:$PATH\"", installDir)
	unixPathFiles := pathCleanupCandidates(pathLine)

	fmt.Println("Uninstall plan:")
	rows := make([][2]string, 0, 7+len(unixPathFiles))
	rows = append(rows, [2]string{"Binary", executablePath})
	managedFilesMode := "Remove managed config, logs, and state."
	if *keepConfig {
		managedFilesMode = "Keep managed config and remove Hooks, logs, and state."
	}
	rows = append(rows, [2]string{"Built-in Agents", "Clean up current-user integrations for claude, claude-desktop, codebuddy, codex, cursor, dcode, grok, kiro, omp, pi, qwenwork-cn, and workbuddy. " + managedFilesMode})
	if claudeDesktopKeepsUploadLedger() {
		desktopConfigMode := "remove this account's config and Hook log"
		if *keepConfig {
			desktopConfigMode = "disable collection in this account's existing config and remove its Hook log"
		}
		rows = append(rows, [2]string{"Claude Desktop user files", desktopConfigMode})
		rows = append(rows, [2]string{"Claude Desktop managed Hooks", "For machine-wide removal, run obs-agent-connector remove claude-desktop before uninstalling. Administrator authorization is required."})
		rows = append(rows, [2]string{"Shared Claude upload state", "keep the ledger and state_dir declarations"})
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
	}
	for _, adapter := range []string{desktop.Name, "claude", "codebuddy", "codex", "cursor", "dcode", "grok", "kiro", "omp", "pi", "qwenwork-cn", "workbuddy"} {
		selected := agent.ResolveForRemove([]agent.Definition{agent.Get(adapter)})
		if len(selected) == 0 {
			continue
		}
		if err := removeBuiltinAdapter(selected[0], telemetryinstall.RemoveOptions{
			PurgeState:   true,
			PurgeManaged: !*keepConfig,
		}); err != nil {
			if adapter == "claude" || adapter == desktop.Name {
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

func uninstallExecutablePath() (string, error) {
	path, err := currentExecutable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	resolvedPath := path
	if resolved, err := currentEvalSymlinks(path); err == nil {
		resolvedPath = resolved
	}
	if isManagedDesktopExecutable(path, resolvedPath) {
		return "", errors.New("uninstall must run from the regular obs-agent-connector CLI. Use it to run remove claude-desktop, then uninstall")
	}
	return resolvedPath, nil
}

func isManagedDesktopExecutable(path, resolvedPath string) bool {
	paths, err := managedDesktopPaths()
	if err != nil || paths.RuntimePath == "" {
		return false
	}
	runtimePath := filepath.Clean(paths.RuntimePath)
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
