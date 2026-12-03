package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveCodexRemoveUsesExplicitBinary(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(dir, "codex")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	previous := os.Getenv("CODEX_BINARY")
	if err := os.Setenv("CODEX_BINARY", command); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Setenv("CODEX_BINARY", previous)
	})

	definition := resolveCodexRemove(Get("codex"))
	if len(definition.RemoveCmds) != 2 {
		t.Fatalf("expected 2 remove commands, got %#v", definition.RemoveCmds)
	}
	if got := definition.RemoveCmds[0][0]; got != command {
		t.Fatalf("expected resolved command %q, got %q", command, got)
	}
}

func TestResolveCodexInstallUsesExplicitBinary(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(dir, "codex")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_BINARY", command)
	definition, err := resolveCodexInstall(Get("codex"))
	if err != nil {
		t.Fatal(err)
	}
	if definition.AgentCommand != command {
		t.Fatalf("expected resolved command %q, got %q", command, definition.AgentCommand)
	}
}

func TestResolveCodexPathsUsesCODEXHOME(t *testing.T) {
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("CODEX_HOME", codexHome)

	definition := Resolve(Get("codex"))
	if want := filepath.Join(codexHome, "hooks.json"); definition.BuiltinHookFile != want {
		t.Fatalf("BuiltinHookFile = %q, want %q", definition.BuiltinHookFile, want)
	}
	for _, path := range append(append([]string{}, definition.Markers...), definition.RemovePaths...) {
		if !strings.HasPrefix(path, codexHome+string(filepath.Separator)) {
			t.Fatalf("Codex path did not use CODEX_HOME: %q", path)
		}
	}
	if got, want := definition.ConfigFiles[1], filepath.Join(codexHome, "gtrace.json"); got != want {
		t.Fatalf("legacy config = %q, want %q", got, want)
	}
	if !strings.Contains(definition.RemoveCleanupDetails[0], filepath.Join(codexHome, "config.toml")) {
		t.Fatalf("cleanup detail did not use CODEX_HOME: %#v", definition.RemoveCleanupDetails)
	}
}

func TestResolveCodexCommandPathForMacOSUsesAppBundleWithoutPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file modes cannot represent macOS execute permissions")
	}
	for _, fixture := range []struct {
		name          string
		bundlePath    string
		userInstall   bool
		invalidBundle string
	}{
		{"ChatGPT", "ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex", false, ""},
		{"user Applications", "ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex", true, ""},
		{"legacy ChatGPT", "ChatGPT.app/Contents/Resources/codex", false, ""},
		{"legacy Codex", "Codex.app/Contents/Resources/codex", false, ""},
		{"unusable bundle", "ChatGPT.app/Contents/Resources/codex", false, "ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("PATH", t.TempDir())
			t.Setenv("CODEX_BINARY", "")
			t.Setenv("CODEX_CLI_PATH", "")

			systemApplications := t.TempDir()
			applications := systemApplications
			if fixture.userInstall {
				applications = filepath.Join(home, "Applications")
			}
			if fixture.invalidBundle != "" {
				invalid := filepath.Join(applications, filepath.FromSlash(fixture.invalidBundle))
				if err := os.MkdirAll(filepath.Dir(invalid), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(invalid, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			command := filepath.Join(applications, filepath.FromSlash(fixture.bundlePath))
			if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}

			got, ok := resolveCodexCommandPathForOS("darwin", systemApplications, nil)
			if !ok || got != command {
				t.Fatalf("resolved command = %q (%v), want %q", got, ok, command)
			}
		})
	}
}

func TestResolveCodexCommandPathForLinuxUsesDesktopBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file modes cannot represent Linux execute permissions")
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_BINARY", "")
	t.Setenv("CODEX_CLI_PATH", "")
	desktopDir := t.TempDir()
	bundled := filepath.Join(desktopDir, "chatgpt", "resources", "codex")
	writeCodexCommandFixture(t, bundled, 0o755)

	got, ok := resolveCodexCommandPathForOS("linux", desktopDir, nil)
	if !ok || got != bundled {
		t.Fatalf("resolved command = %q (%v), want desktop binary %q", got, ok, bundled)
	}

	override := filepath.Join(t.TempDir(), "custom codex")
	writeCodexCommandFixture(t, override, 0o755)
	t.Setenv("CODEX_BINARY", override)
	got, ok = resolveCodexCommandPathForOS("linux", desktopDir, nil)
	if !ok || got != override {
		t.Fatalf("resolved command = %q (%v), want override %q", got, ok, override)
	}
}

func TestResolveCodexCommandPathForLinuxSkipsNonExecutableDesktopBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file modes cannot represent Linux execute permissions")
	}
	cliDir := t.TempDir()
	writeCodexCommandFixture(t, filepath.Join(cliDir, "codex"), 0o755)
	t.Setenv("PATH", cliDir)
	t.Setenv("CODEX_BINARY", "")
	t.Setenv("CODEX_CLI_PATH", "")
	desktopDir := t.TempDir()
	want, ok := resolveCodexCommandPathForOS("linux", desktopDir, nil)
	if !ok {
		t.Fatal("expected to resolve a CLI fallback without a desktop binary")
	}

	writeCodexCommandFixture(t, filepath.Join(desktopDir, "chatgpt", "resources", "codex"), 0o644)
	got, ok := resolveCodexCommandPathForOS("linux", desktopDir, nil)
	if !ok || got != want {
		t.Fatalf("resolved command = %q (%v), want CLI fallback %q", got, ok, want)
	}
}

func TestResolveCodexCommandPathForWindowsUsesPackagedBinaryAsFallback(t *testing.T) {
	dir := t.TempDir()
	localAppData := filepath.Join(dir, "Local AppData")
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("APPDATA", filepath.Join(dir, "AppData"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "Codex home"))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_BINARY", "")
	t.Setenv("CODEX_CLI_PATH", "")

	missing := filepath.Join(dir, "Launcher only")
	writeCodexCommandFixture(t, filepath.Join(missing, "app", "Codex.exe"), 0o644)
	notAFile := filepath.Join(dir, "Unusable package")
	if err := os.MkdirAll(filepath.Join(notAFile, "app", "resources", "codex.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	packageRoot := filepath.Join(dir, "Windows Apps", "OpenAI.Codex")
	bundled := filepath.Join(packageRoot, "app", "resources", "codex.exe")
	writeCodexCommandFixture(t, bundled, 0o644)

	got, ok := resolveCodexCommandPathForOS("windows", "", func() []string {
		return []string{"", "relative path", missing, notAFile}
	})
	if ok || got != "" {
		t.Fatalf("resolved %q from unusable package roots", got)
	}

	got, ok = resolveCodexCommandPathForOS("windows", "", func() []string {
		return []string{missing, notAFile, packageRoot + "\r"}
	})
	if !ok || got != bundled {
		t.Fatalf("resolved command = %q (%v), want bundled binary %q", got, ok, bundled)
	}

	local := filepath.Join(localAppData, "OpenAI", "Codex", "bin", "codex.exe")
	writeCodexCommandFixture(t, local, 0o644)
	got, ok = resolveCodexCommandPathForOS("windows", "", func() []string {
		t.Fatal("queried registered packages after finding a local executable")
		return nil
	})
	if !ok || got != local {
		t.Fatalf("resolved command = %q (%v), want local executable %q", got, ok, local)
	}
}

func TestResolveCodexCommandPathForWindowsUsesStandaloneBinary(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	command := filepath.Join(home, ".codex", "packages", "standalone", "current", "bin", "codex.exe")
	if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(command, []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	previousHome := os.Getenv("HOME")
	previousUserProfile := os.Getenv("USERPROFILE")
	previousLocalAppData := os.Getenv("LOCALAPPDATA")
	previousAppData := os.Getenv("APPDATA")
	previousBinary := os.Getenv("CODEX_BINARY")
	previousCLIPath := os.Getenv("CODEX_CLI_PATH")
	if err := os.Setenv("HOME", home); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("USERPROFILE", home); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("LOCALAPPDATA", filepath.Join(dir, "LocalAppData")); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("APPDATA", filepath.Join(dir, "AppData")); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("CODEX_BINARY", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("CODEX_CLI_PATH", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Setenv("HOME", previousHome)
		_ = os.Setenv("USERPROFILE", previousUserProfile)
		_ = os.Setenv("LOCALAPPDATA", previousLocalAppData)
		_ = os.Setenv("APPDATA", previousAppData)
		_ = os.Setenv("CODEX_BINARY", previousBinary)
		_ = os.Setenv("CODEX_CLI_PATH", previousCLIPath)
	})

	got, ok := resolveCodexCommandPathForOS("windows", "", nil)
	if !ok {
		t.Fatal("expected windows codex command")
	}
	if got != command {
		t.Fatalf("expected standalone command %q, got %q", command, got)
	}
}

func TestResolveCodexCommandPathForWindowsUsesNPMVendorBinary(t *testing.T) {
	dir := t.TempDir()
	localAppData := filepath.Join(dir, "LocalAppData")
	command := filepath.Join(
		localAppData,
		"npm",
		"node_modules",
		"@openai",
		"codex-win32-x64",
		"vendor",
		"x86_64-pc-windows-msvc",
		"bin",
		"codex.exe",
	)
	if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(command, []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	previousLocalAppData := os.Getenv("LOCALAPPDATA")
	previousAppData := os.Getenv("APPDATA")
	previousBinary := os.Getenv("CODEX_BINARY")
	previousCLIPath := os.Getenv("CODEX_CLI_PATH")
	if err := os.Setenv("LOCALAPPDATA", localAppData); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("APPDATA", filepath.Join(dir, "AppData")); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("CODEX_BINARY", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("CODEX_CLI_PATH", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Setenv("LOCALAPPDATA", previousLocalAppData)
		_ = os.Setenv("APPDATA", previousAppData)
		_ = os.Setenv("CODEX_BINARY", previousBinary)
		_ = os.Setenv("CODEX_CLI_PATH", previousCLIPath)
	})

	got, ok := resolveCodexCommandPathForOS("windows", "", nil)
	if !ok {
		t.Fatal("expected windows codex command")
	}
	if got != command {
		t.Fatalf("expected npm vendor command %q, got %q", command, got)
	}
}

func writeCodexCommandFixture(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, mode); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveCodexConfigSectionsRemovesMarketplacePluginAndHookState(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.toml")
	hooksFile := filepath.Join(dir, "hooks.json")
	initial := `
[marketplaces.codex-otel-plugin]
source_type = "local"
source = "/old/path"

[plugins."tracing@codex-otel-plugin"]
enabled = true

[plugins."tracing@codex-observability-plugin"]
enabled = true

[hooks.state."/tmp/other-hooks.json:stop:0:0"]
trusted_hash = "keep"

[hooks.state."` + hooksFile + `:stop:0:0"]
trusted_hash = "remove-me"
`
	if err := os.WriteFile(configFile, []byte(strings.TrimSpace(initial)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := removeCodexConfigSections(configFile, hooksFile); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, fragment := range []string{
		"[marketplaces.codex-otel-plugin]",
		`[plugins."tracing@codex-otel-plugin"]`,
		`[plugins."tracing@codex-observability-plugin"]`,
		"remove-me",
	} {
		if strings.Contains(text, fragment) {
			t.Fatalf("expected %q removed, got:\n%s", fragment, text)
		}
	}
	if !strings.Contains(text, `trusted_hash = "keep"`) {
		t.Fatalf("expected unrelated hook state kept, got:\n%s", text)
	}
}

func TestRemoveCodexHooksRemovesOnlyManagedStopHooks(t *testing.T) {
	dir := t.TempDir()
	hooksFile := filepath.Join(dir, "hooks.json")
	initial := `{
  "hooks": {
    "Stop": [
      {
        "hooks": [
          { "type": "command", "command": "node /tmp/codex-otel-plugin/src/codex-hook-wrapper.js" }
        ]
      },
      {
        "hooks": [
          { "type": "command", "command": "/tmp/.codex/plugins/cache/codex-otel-plugin/tracing/0.1.18/bin/darwin-arm64/codex-hook" }
        ]
      },
      {
        "hooks": [
          { "type": "command", "command": "echo keep-me" }
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(hooksFile, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := removeCodexHooks(hooksFile); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(hooksFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "codex-otel-plugin") || strings.Contains(text, "codex-hook-wrapper.js") {
		t.Fatalf("expected managed hooks removed, got:\n%s", text)
	}
	if !strings.Contains(text, "keep-me") {
		t.Fatalf("expected unrelated hook kept, got:\n%s", text)
	}
}

func TestCodexDefinitionHasRemoveCleanup(t *testing.T) {
	definition := Get("codex")
	if definition.RemoveCleanup == nil {
		t.Fatal("expected codex remove cleanup hook")
	}
	if len(definition.RemoveCleanupDetails) != 2 {
		t.Fatalf("expected codex remove cleanup details, got %#v", definition.RemoveCleanupDetails)
	}
	if definition.ResolveRemove == nil {
		t.Fatal("expected codex remove resolver")
	}
}
