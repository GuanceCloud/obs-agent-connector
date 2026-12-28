package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

const copilotScopedActivationVersion = 1
const copilotHarnessRuntimeKey = "chat.agentHost.copilot.runtimePath"
const copilotHarnessTitleKey = "chat.agentHost.experimental.titleGeneration"

func copilotActivationPath(home, target string) string {
	return filepath.Join(agentfiles.Directory(home, target), "activation.json")
}
func copilotRuntimeShimPath(home, goos, target string) string {
	name := activation.RuntimeShimName
	if goos == "windows" {
		name += ".exe"
	}
	return filepath.Join(agentfiles.Directory(home, target), name)
}

func prepareCopilotTargets(o CopilotOptions, previous copilotRegistration, settings []string) (*activation.Target, *activation.Target, error) {
	var old activation.Config
	if previous.ActivationFile != "" {
		old, _ = activation.Load(previous.ActivationFile)
	}
	if previous.ActivationVersion == copilotScopedActivationVersion {
		if old.CLI == nil && previous.CLICommand != "" {
			old.CLI = &activation.Target{Path: previous.CLICommand}
		}
		if old.Harness == nil && previous.HarnessCommand != "" {
			old.Harness = &activation.Target{Path: previous.HarnessCommand}
		}
	}

	cli := ""
	explicitCLI := false
	if o.Target == copilottarget.CLI {
		cli = strings.TrimSpace(o.CLICommand)
		explicitCLI = cli != "" || old.CLI != nil || strings.TrimSpace(os.Getenv("COPILOT_BINARY")) != ""
		if (o.NoConfig || cli == "") && old.CLI != nil {
			cli = old.CLI.Path
		}
		if cli == "" {
			if value := strings.TrimSpace(os.Getenv("COPILOT_BINARY")); value != "" {
				if path, err := exec.LookPath(value); err == nil {
					cli = path
				}
			} else if path, err := exec.LookPath("copilot"); err == nil {
				cli = path
			}
		}
	}
	harness := ""
	if o.Target == copilottarget.VSCode {
		harness = strings.TrimSpace(o.HarnessCommand)
		if o.NoConfig && old.Harness != nil {
			harness = old.Harness.Path
		}
		if harness == "" && len(settings) > 0 {
			harness = discoverCopilotHarnessRuntime(o.Home, o.GOOS, settings, previous, o.VSCodeCommand)
		}
	}
	capture := func(path string) (*activation.Target, error) {
		if path == "" {
			return nil, nil
		}
		target, err := activation.CaptureTarget(path)
		if err != nil {
			return nil, err
		}
		return &target, nil
	}
	c, err := capture(cli)
	if err != nil {
		return nil, nil, fmt.Errorf("record Copilot CLI executable: %w", err)
	}
	windowsBatch := func(target *activation.Target) bool {
		if o.GOOS != "windows" || target == nil {
			return false
		}
		batch := func(path string) bool {
			extension := strings.ToLower(filepath.Ext(path))
			return extension == ".cmd" || extension == ".bat"
		}
		if batch(target.Path) {
			return true
		}
		resolved, err := filepath.EvalSymlinks(target.Path)
		return err == nil && batch(resolved)
	}
	if windowsBatch(c) {
		if explicitCLI {
			return nil, nil, errors.New("Copilot CLI on Windows requires a native executable (.exe); .cmd and .bat launchers are not supported")
		}
		// PATH can contain an npm batch wrapper. Do not register a launcher
		// that CreateProcess cannot execute.
		c = nil
	}
	h, err := capture(harness)
	if err != nil {
		return nil, nil, fmt.Errorf("record Copilot Harness runtime: %w", err)
	}
	if windowsBatch(h) {
		return nil, nil, errors.New("Copilot Harness on Windows requires its native runtime executable (.exe); .cmd and .bat launchers are not supported")
	}
	if c == nil && h == nil {
		label := "Copilot CLI"
		if o.Target == copilottarget.VSCode {
			label = "Copilot Harness runtime"
		}
		if o.GOOS == "windows" {
			return nil, nil, fmt.Errorf("no native %s executable was found; specify a Windows .exe rather than a .cmd or .bat launcher", label)
		}
		return nil, nil, fmt.Errorf("no %s executable was found; specify its executable path", label)
	}
	return c, h, nil
}

func discoverCopilotHarnessRuntime(home, goos string, settings []string, previous copilotRegistration, selectedCommand ...string) string {
	// Respect a user-selected runtime. A connector-owned shim points back to its
	// separately recorded native target, never to the connector recursively.
	for _, path := range settings {
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		_, values, _, _, err := copilotJSONC(body)
		if err != nil {
			continue
		}
		var configured string
		_ = json.Unmarshal(values[copilotHarnessRuntimeKey], &configured)
		if configured != "" && filepath.Clean(configured) != filepath.Clean(previous.RuntimeShimFile) {
			return configured
		}
	}
	if previous.ActivationFile != "" {
		if cfg, err := activation.Load(previous.ActivationFile); err == nil && cfg.Harness != nil {
			return cfg.Harness.Path
		}
	}
	if previous.ActivationVersion == copilotScopedActivationVersion && previous.HarnessCommand != "" {
		return previous.HarnessCommand
	}

	if goos == "" {
		goos = runtime.GOOS
	}
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	apps := []string{}
	explicitApp := strings.TrimSpace(os.Getenv("COPILOT_VSCODE_APP"))
	if goos == "windows" && explicitApp == "" && len(selectedCommand) > 0 {
		command := strings.TrimSpace(selectedCommand[0])
		if base, selected := windowsCopilotCommandAppBase(command); selected {
			if base == "" {
				return ""
			}
			if len(settings) == 1 {
				settingPath := strings.ToLower(filepath.ToSlash(settings[0]))
				isInsiders := strings.Contains(settingPath, "/code - insiders/")
				isDefaultVariant := isInsiders || strings.Contains(settingPath, "/code/user/")
				if isDefaultVariant && isInsiders != strings.EqualFold(filepath.Base(command), "code-insiders.cmd") {
					return ""
				}
			}
			return copilotHarnessRuntimeAtApp(base, goos, arch)
		}
	}
	if explicitApp != "" {
		apps = []string{explicitApp}
	} else {
		switch goos {
		case "darwin":
			apps = []string{"/Applications/Visual Studio Code.app", "/Applications/Visual Studio Code - Insiders.app", filepath.Join(home, "Applications", "Visual Studio Code.app")}
		case "windows":
			local := os.Getenv("LOCALAPPDATA")
			if local == "" {
				local = filepath.Join(home, "AppData", "Local")
			}
			apps = []string{filepath.Join(local, "Programs", "Microsoft VS Code"), filepath.Join(local, "Programs", "Microsoft VS Code Insiders")}
			for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432")} {
				if base != "" {
					apps = append(apps, filepath.Join(base, "Microsoft VS Code"), filepath.Join(base, "Microsoft VS Code Insiders"))
				}
			}
		case "linux":
			apps = []string{"/usr/share/code", "/usr/share/code-insiders", "/usr/lib/code", "/usr/lib/code-insiders", "/opt/visual-studio-code", "/snap/code/current/usr/share/code"}
		}
	}
	for _, app := range apps {
		if len(settings) == 1 {
			settingPath := strings.ToLower(filepath.ToSlash(settings[0]))
			isInsiders := strings.Contains(settingPath, "/code - insiders/")
			isDefaultVariant := isInsiders || strings.Contains(settingPath, "/code/user/")
			if isDefaultVariant && isInsiders != strings.Contains(strings.ToLower(filepath.Base(app)), "insiders") {
				continue
			}
		}
		base := filepath.Join(app, "resources", "app")
		if goos == "darwin" {
			base = filepath.Join(app, "Contents", "Resources", "app")
		}
		if candidate := copilotHarnessRuntimeAtApp(base, goos, arch); candidate != "" {
			return candidate
		}
	}
	return ""
}

func copilotHarnessRuntimeAtApp(base, goos, arch string) string {
	nativeOS := goos
	if nativeOS == "windows" {
		nativeOS = "win32"
	}
	for _, modules := range []string{"node_modules.asar.unpacked", "node_modules"} {
		candidate := filepath.Join(base, modules, "@microsoft", "copilot-sdk-"+nativeOS+"-"+arch, "prebuilds", nativeOS+"-"+arch, "copilot-runtime")
		if goos == "windows" {
			candidate += ".exe"
		}
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func prepareCopilotScopedProfiles(home, goos, connector, activationFile, cliCommand string, paths []string, previous []copilotManagedProfile) ([]copilotManagedProfile, error) {
	return prepareCopilotProfileBlocks(home, goos, paths, previous, func(path string, baseline []byte) (string, error) {
		if copilotProfileDefinition.Match(baseline) {
			return "", fmt.Errorf("an existing copilot function or alias in %s was preserved; configure the scoped launcher explicitly", path)
		}
		quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }
		command := quote(connector) + " internal copilot-launch --activation " + quote(activationFile) + " --surface cli --fallback " + quote(cliCommand) + " -- \"$@\""
		if goos == "windows" || strings.EqualFold(filepath.Ext(path), ".ps1") {
			quote = func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
			return "# Only the launched Copilot process receives the managed environment.\nif (Get-Command copilot -CommandType Function,Alias -ErrorAction SilentlyContinue) {\n  # Preserve a definition already loaded from another profile.\n} else {\n  function global:copilot { & " + quote(connector) + " internal copilot-launch --activation " + quote(activationFile) + " --surface cli --fallback " + quote(cliCommand) + " -- @args }\n}\n", nil
		}
		return "# Only the launched Copilot process receives the managed environment.\nif typeset -f copilot >/dev/null 2>&1 || alias copilot >/dev/null 2>&1; then\n  : # Preserve a definition already loaded from another profile.\nelse\n  function copilot { " + command + "; }\nfi\n", nil
	})
}

func prepareCopilotScopedSettings(path string, body []byte, exists bool, previous copilotRegistration, shim string) (copilotManagedSettings, []byte, error) {
	_, current, _, _, err := copilotJSONC(body)
	if err != nil {
		return copilotManagedSettings{}, nil, err
	}
	baseline := body
	titleHandled, keepTitle := false, false
	for _, old := range previous.Settings {
		if old.Path == path {
			titleHandled = old.TitleStrategyHandled
			if owned, ok := old.Keys[copilotHarnessTitleKey]; ok {
				titleHandled = true
				keepTitle = copilotOwnsSetting(current[copilotHarnessTitleKey], owned)
			}
			var remove bool
			var err error
			baseline, remove, err = restoreCopilotSettings(body, old)
			if err != nil {
				return copilotManagedSettings{}, nil, err
			}
			exists = !remove
			// A later edit to our provider-specific setting belongs to the customer.
			if previous.ActivationVersion == copilotScopedActivationVersion {
				if owned, ok := old.Keys[copilotHarnessRuntimeKey]; ok && !copilotOwnsSetting(current[copilotHarnessRuntimeKey], owned) {
					shim = ""
				}
			}
			break
		}
	}
	values := map[string]json.RawMessage{}
	if shim != "" {
		values[copilotHarnessRuntimeKey], _ = json.Marshal(shim)
		_, explicitTitle := current[copilotHarnessTitleKey]
		if keepTitle || (!titleHandled && !explicitTitle) {
			values[copilotHarnessTitleKey] = json.RawMessage(`"activeAgent"`)
		}
		// Remember the choice even after a user edit or deletion, so another
		// install does not force the default back into their settings.
		titleHandled = true
	}
	entry, next, err := prepareCopilotSettings(path, baseline, exists, copilotRegistration{}, values)
	entry.TitleStrategyHandled = titleHandled
	return entry, next, err
}

func writeCopilotScopedActivation(path string, cfg activation.Config) error {
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeCopilotBytes(path, append(body, '\n'), 0600)
}

func removeCopilotScopedFiles(home string, reg copilotRegistration) error {
	var failures []error
	for _, path := range []string{reg.ActivationFile, reg.RuntimeShimFile} {
		if path == "" {
			continue
		}
		if filepath.Clean(path) != copilotActivationPath(home, reg.Target) && filepath.Clean(path) != copilotRuntimeShimPath(home, "windows", reg.Target) && filepath.Clean(path) != copilotRuntimeShimPath(home, "linux", reg.Target) {
			failures = append(failures, errors.New("Copilot activation receipt contains a path outside its managed directory"))
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			if path == reg.RuntimeShimFile {
				failures = append(failures, fmt.Errorf("remove Copilot runtime shim; close VS Code and retry remove %s: %w", reg.Target, err))
			} else {
				failures = append(failures, fmt.Errorf("remove Copilot private activation: %w", err))
			}
		}
	}
	return errors.Join(failures...)
}

func copilotScopedSettingsFiles(o CopilotOptions, home, goos string, previous copilotRegistration) []string {
	if o.Target != copilottarget.VSCode {
		return nil
	}
	if o.VSCodeSettingsFiles != nil {
		return o.VSCodeSettingsFiles
	}
	if previous.ActivationVersion == copilotScopedActivationVersion {
		paths := []string{}
		for _, entry := range previous.Settings {
			paths = append(paths, entry.Path)
		}
		return paths
	}
	// One recorded native runtime belongs to one selected editor variant. Do not
	// silently make Insiders run a different installation's bundled runtime.
	paths := CopilotVSCodeSettingsFiles(home, goos)
	for _, path := range paths {
		if discoverCopilotHarnessRuntime(home, goos, []string{path}, copilotRegistration{}, o.VSCodeCommand) != "" {
			return []string{path}
		}
	}
	return nil
}

func scopedCopilotEnvironment(values map[string]string, capture bool) map[string]string {
	out := map[string]string{}
	for key, value := range values {
		if key != "NODE_EXTRA_CA_CERTS" {
			out[key] = value
		}
	}
	out["OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT"] = "NO_CONTENT"
	if capture {
		out["OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT"] = "SPAN_ONLY"
	}
	return out
}

func refreshCopilotScopedActivation(o CopilotOptions, home, goos string, reg copilotRegistration, environment map[string]string) error {
	current, err := activation.Load(reg.ActivationFile)
	if err != nil {
		return fmt.Errorf("Copilot scoped activation is unavailable; run install %s explicitly", o.Target)
	}
	settings := []string{}
	for _, entry := range reg.Settings {
		settings = append(settings, entry.Path)
	}
	cli, harness, err := prepareCopilotTargets(o, reg, settings)
	if err != nil {
		return err
	}
	current.Version, current.Target, current.CLI, current.Harness, current.Environment = activation.SchemaVersion, o.Target, cli, harness, environment
	reg.CLICommand, reg.HarnessCommand = "", ""
	if cli != nil {
		reg.CLICommand = cli.Path
	}
	if harness != nil {
		reg.HarnessCommand = harness.Path
	}

	if harness != nil {
		if reg.RuntimeShimFile != copilotRuntimeShimPath(home, goos, reg.Target) {
			return fmt.Errorf("Copilot runtime shim receipt is invalid; run install %s explicitly", o.Target)
		}
		if err := copyExecutable(reg.Executable, reg.RuntimeShimFile); err != nil {
			return err
		}
	}
	if err := writeCopilotScopedActivation(reg.ActivationFile, current); err != nil {
		return err
	}
	return writeJSONAtomic(copilotRegistrationPath(home, reg.Target), reg)
}

func validateCopilotActivationReceipt(home, target string, reg copilotRegistration) error {
	if reg.Version != 0 && reg.Target != target {
		return errors.New("Copilot receipt belongs to a different target")
	}
	if reg.ActivationVersion != 0 && reg.ActivationVersion != copilotScopedActivationVersion {
		return errors.New("unsupported Copilot scoped activation receipt")
	}
	if reg.ActivationFile != "" && filepath.Clean(reg.ActivationFile) != copilotActivationPath(home, reg.Target) {
		return errors.New("Copilot activation receipt points outside its managed directory")
	}
	if reg.RuntimeShimFile != "" && filepath.Clean(reg.RuntimeShimFile) != copilotRuntimeShimPath(home, "windows", reg.Target) && filepath.Clean(reg.RuntimeShimFile) != copilotRuntimeShimPath(home, "linux", reg.Target) {
		return errors.New("Copilot runtime shim receipt points outside its managed directory")
	}
	return nil
}
