package main

import (
	"fmt"
	"os"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
	claudehook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/hook"
	codebuddyhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/codebuddy/hook"
	codexhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/codex/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	cursorhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/cursor/hook"
	dcodehook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/dcode/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/devin"
	grokhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/grok/hook"
	kirohook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/kiro/hook"
	omphook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/omp/hook"
	pihook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/hook"
	qwenworkhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/qwenwork/hook"
	workbuddyhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/workbuddy/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/app"
)

func main() {
	if activation.IsRuntimeShim(os.Args[0]) {
		os.Exit(activation.RuntimeShim(os.Args[1:]))
	}
	if len(os.Args) >= 3 && os.Args[1] == "internal" && os.Args[2] == "copilot-launch" {
		os.Exit(activation.RunCLI(os.Args[3:]))
	}
	if len(os.Args) >= 3 && os.Args[1] == "hook" {
		switch os.Args[2] {
		case "pi":
			os.Exit(pihook.RunCLI(os.Args[3:]))
		case "omp":
			os.Exit(omphook.RunCLI(os.Args[3:]))
		case "workbuddy":
			os.Exit(workbuddyhook.RunCLI(os.Args[3:]))
		case "qwenwork-cn":
			os.Exit(qwenworkhook.RunCLI(os.Args[3:]))
		case "claude":
			os.Exit(claudehook.RunCLI())
		case "claude-desktop":
			os.Exit(claudehook.RunDesktopCLI(os.Args[3:]))
		case "codebuddy":
			os.Exit(codebuddyhook.RunCLI(os.Args[3:]))
		case "codex":
			os.Exit(codexhook.RunCLI())
		case "cursor":
			os.Exit(cursorhook.RunCLI(os.Args[3:]))
		case "dcode":
			os.Exit(dcodehook.RunCLI(os.Args[3:]))
		case "antigravity":
			os.Exit(antigravity.RunCLI(os.Args[3:]))
		case "devin":
			os.Exit(devin.RunCLI(os.Args[3:]))
		case "grok":
			os.Exit(grokhook.RunCLI(os.Args[3:]))
		case "kiro":
			os.Exit(kirohook.RunCLI(os.Args[3:]))
		}
	}
	if err := app.Run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
