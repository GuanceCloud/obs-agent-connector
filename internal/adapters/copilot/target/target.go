// Package target defines the two independently managed Copilot integrations.
package target

const (
	CLI    = "copilot-cli"
	VSCode = "copilot-vscode"
)

func Valid(name string) bool { return name == CLI || name == VSCode }

func Entrypoint(name string) string {
	switch name {
	case CLI:
		return "cli"
	case VSCode:
		return "vscode"
	default:
		return "unknown"
	}
}

func DisplayName(name string) string {
	switch name {
	case CLI:
		return "GitHub Copilot CLI"
	case VSCode:
		return "GitHub Copilot for VS Code"
	default:
		return "GitHub Copilot"
	}
}
