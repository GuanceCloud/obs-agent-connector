package hook

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/collector"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
)

func RunCLI(args []string) int {
	return runCLI(args, receiver.EnsureRunning)
}

func runCLI(args []string, ensureReceiver func(configFile, executable string) error) int {
	var configFile string
	filtered := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		if args[index] == "--" {
			filtered = append(filtered, args[index:]...)
			break
		}
		if args[index] == "--config" {
			if index+1 >= len(args) {
				return 1
			}
			index++
			configFile = args[index]
			continue
		}
		filtered = append(filtered, args[index])
	}
	args = filtered
	if configFile == "" {
		home, _ := os.UserHomeDir()
		configFile = agentfiles.ConfigPath(home, "copilot")
	}
	cfg := config.Resolve(config.ResolveOptions{ConfigFile: configFile})
	if len(args) == 2 && args[0] == "env" {
		if err := WriteEnvironment(os.Stdout, args[1], cfg); err != nil {
			return 1
		}
		return 0
	}
	if len(args) != 0 && args[0] == "launch" {
		arguments := args[1:]
		if len(arguments) != 0 && arguments[0] == "--" {
			arguments = arguments[1:]
		}
		return launchCopilot(arguments, configFile, cfg, ensureReceiver)
	}
	if !cfg.Enabled {
		return 0
	}
	if cfg.Receiver.Enabled {
		// Start before the prompt's native spans are emitted. Other events do
		// not create wake files or start the legacy JSONL polling worker.
		if len(args) == 1 && args[0] == "userPromptSubmitted" {
			executable, err := os.Executable()
			if err == nil && ensureReceiver != nil {
				err = ensureReceiver(configFile, executable)
			}
			if err != nil {
				_ = hooklog.Append(cfg.LogFile, "Copilot receiver could not start", map[string]any{"error": err.Error()})
			}
		}
		return 0
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "stopped")); err == nil {
		return 0
	}
	if len(args) == 1 && args[0] == "worker" {
		err := collector.RunBestEffort(context.Background(), collector.Options{Config: cfg, RefreshConfig: func() config.Config { return config.Resolve(config.ResolveOptions{ConfigFile: configFile}) }})
		if err != nil && !errors.Is(err, collector.ErrBusy) {
			_ = hooklog.Append(cfg.LogFile, "Copilot worker failed", map[string]any{"error": err.Error()})
			return 1
		}
		return 0
	}
	if len(args) != 1 || !knownEvent(args[0]) {
		return 0
	}
	var payload map[string]any
	if json.NewDecoder(io.LimitReader(os.Stdin, 4<<20)).Decode(&payload) != nil {
		return 0
	}
	wake := WakeFromPayload(args[0], payload)
	if err := collector.RecordWake(cfg.StateDir, wake); err != nil {
		_ = hooklog.Append(cfg.LogFile, "Copilot wake failed", nil)
		return 0
	}
	executable, err := os.Executable()
	if err == nil {
		err = startWorker(executable, configFile)
	}
	if err != nil {
		_ = hooklog.Append(cfg.LogFile, "Copilot worker could not start; wake retained", nil)
	}
	return 0 // Hook failures never prevent the Copilot request.
}

func knownEvent(event string) bool {
	return event == "userPromptSubmitted" || event == "agentStop" || event == "errorOccurred" || event == "sessionEnd"
}

// Only agentStop supplies a reliable invocation context. A prompt Hook may
// point at the VS Code session anchor instead of the current invocation.
func WakeFromPayload(event string, payload map[string]any) collector.Wake {
	wake := collector.Wake{Event: event}
	if event != "agentStop" {
		return wake
	}
	traceparent, _ := payload["traceparent"].(string)
	parts := strings.Split(traceparent, "-")
	if len(parts) == 4 && parts[0] == "00" && validID(parts[1], 16) && validID(parts[2], 8) && len(parts[3]) == 2 && validFlags(parts[3]) {
		wake.TraceID, wake.SpanID = strings.ToLower(parts[1]), strings.ToLower(parts[2])
	}
	reason, _ := payload["stopReason"].(string)
	switch reason {
	case "end_turn", "cancelled", "canceled", "user_cancel", "user_cancelled", "user_canceled", "aborted", "abort":
		wake.StopReason = reason
	}
	return wake
}

func validFlags(value string) bool { _, err := hex.DecodeString(value); return err == nil }

func validID(value string, size int) bool {
	if len(value) != size*2 || strings.Trim(value, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func startWorker(executable, configFile string) error {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer null.Close()
	command := exec.Command(executable, "hook", "copilot", "worker")
	if configFile != "" {
		command.Args = append(command.Args, "--config", configFile)
	}
	command.Stdin, command.Stdout, command.Stderr = null, null, null
	detach(command)
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

// Activation contains local exporter controls only. Upstream GTrace upload
// credentials remain in the managed config and are never printed into the shell.
func WriteEnvironment(w io.Writer, shell string, cfg config.Config) error {
	if shell != "sh" && shell != "powershell" {
		return errors.New("Copilot activation requires sh or powershell")
	}
	var output strings.Builder
	values := [][2]string{{"COPILOT_OTEL_ENABLED", "false"}, {"OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT", "NO_CONTENT"}}
	unset := func(name string) {
		if shell == "sh" {
			fmt.Fprintf(&output, "unset %s\n", name)
		} else {
			fmt.Fprintf(&output, "Remove-Item Env:%s -ErrorAction SilentlyContinue\n", name)
		}
	}
	if cfg.Enabled {
		values[0][1] = "true"
		if cfg.CaptureContent != "none" {
			values[1][1] = "SPAN_ONLY"
		}
		if cfg.Receiver.Enabled {
			endpoint, err := url.Parse(cfg.Receiver.Endpoint)
			if err != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Port() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
				return errors.New("Copilot receiver requires a loopback HTTP or HTTPS base endpoint")
			}
			host := endpoint.Hostname()
			if host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback()) {
				return errors.New("Copilot receiver endpoint must use loopback")
			}
			if (endpoint.Scheme == "https" && cfg.Receiver.CAFile == "") || cfg.Receiver.Token == "" || strings.ContainsAny(cfg.Receiver.Token, ",\r\n\t ") {
				return errors.New("Copilot receiver local token and HTTPS CA are required")
			}
			unset("COPILOT_OTEL_FILE_EXPORTER_PATH")
			values = append(values, [2]string{"COPILOT_OTEL_EXPORTER_TYPE", "otlp-http"}, [2]string{"OTEL_EXPORTER_OTLP_ENDPOINT", strings.TrimRight(cfg.Receiver.Endpoint, "/")})
			for _, signal := range []string{"", "TRACES_", "METRICS_"} {
				prefix := "OTEL_EXPORTER_OTLP_" + signal
				values = append(values, [2]string{prefix + "PROTOCOL", "http/json"}, [2]string{prefix + "HEADERS", "X-Obs-Copilot-Token=" + cfg.Receiver.Token + ",X-Obs-Copilot-Entrypoint=cli"})
				if endpoint.Scheme == "https" {
					values = append(values, [2]string{prefix + "CERTIFICATE", cfg.Receiver.CAFile})
				} else {
					unset(prefix + "CERTIFICATE")
				}
			}
			values = append(values, [2]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", strings.TrimRight(cfg.Receiver.Endpoint, "/") + "/v1/traces"}, [2]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", strings.TrimRight(cfg.Receiver.Endpoint, "/") + "/v1/metrics"})
		} else {
			if len(cfg.NativeFiles) == 0 {
				return errors.New("Copilot CLI native file is not configured")
			}
			values = append(values, [2]string{"COPILOT_OTEL_EXPORTER_TYPE", "file"}, [2]string{"COPILOT_OTEL_FILE_EXPORTER_PATH", cfg.NativeFiles[0]})
		}
	} else {
		for _, name := range []string{"COPILOT_OTEL_FILE_EXPORTER_PATH", "COPILOT_OTEL_EXPORTER_TYPE"} {
			unset(name)
		}
		if cfg.Receiver.Enabled {
			for _, signal := range []string{"", "TRACES_", "METRICS_"} {
				for _, name := range []string{"ENDPOINT", "PROTOCOL", "CERTIFICATE", "HEADERS"} {
					unset("OTEL_EXPORTER_OTLP_" + signal + name)
				}
			}
		}
	}
	for _, pair := range values {
		if shell == "sh" {
			fmt.Fprintf(&output, "export %s='%s'\n", pair[0], strings.ReplaceAll(pair[1], "'", "'\"'\"'"))
		} else {
			fmt.Fprintf(&output, "$env:%s = '%s'\n", pair[0], strings.ReplaceAll(pair[1], "'", "''"))
		}
	}
	_, err := io.WriteString(w, output.String())
	return err
}
