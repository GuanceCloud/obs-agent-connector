package hook

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
)

func launchCopilot(args []string, configFile string, cfg config.Config, ensure func(string, string) error) int {
	command := strings.TrimSpace(os.Getenv("COPILOT_BINARY"))
	if command == "" {
		command = "copilot"
	}
	binary, err := exec.LookPath(command)
	if err != nil {
		fmt.Fprintln(os.Stderr, "GitHub Copilot CLI was not found; install Copilot CLI or set COPILOT_BINARY.")
		return 1
	}
	executable, _ := os.Executable()
	resolvedBinary, _ := filepath.EvalSymlinks(binary)
	resolvedExecutable, _ := filepath.EvalSymlinks(executable)
	if resolvedBinary != "" && resolvedBinary == resolvedExecutable {
		fmt.Fprintln(os.Stderr, "COPILOT_BINARY must point to the GitHub Copilot CLI, not obs-agent-connector.")
		return 1
	}
	if cfg.Enabled && cfg.Receiver.Enabled && ensure != nil {
		if err := ensure(configFile, executable); err != nil {
			fmt.Fprintln(os.Stderr, "Copilot telemetry receiver could not start; continuing without guaranteed telemetry.")
		}
	}
	env, err := copilotChildEnvironment(os.Environ(), cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Copilot telemetry configuration is invalid; continuing with the original environment.")
		env = os.Environ()
	}
	child := exec.Command(binary, args...)
	child.Env, child.Stdin, child.Stdout, child.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	if err := child.Run(); err != nil {
		if status, ok := err.(*exec.ExitError); ok {
			return status.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "Could not launch GitHub Copilot CLI:", err)
		return 1
	}
	return 0
}

func copilotChildEnvironment(inherited []string, cfg config.Config) ([]string, error) {
	// Share activation validation, but never evaluate its shell text.
	if err := WriteEnvironment(io.Discard, "sh", cfg); err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, pair := range inherited {
		if key, value, ok := strings.Cut(pair, "="); ok {
			values[key] = value
		}
	}
	for _, key := range []string{"COPILOT_OTEL_FILE_EXPORTER_PATH", "COPILOT_OTEL_EXPORTER_TYPE"} {
		delete(values, key)
	}
	if cfg.Receiver.Enabled {
		for _, signal := range []string{"", "TRACES_", "METRICS_"} {
			for _, suffix := range []string{"ENDPOINT", "PROTOCOL", "CERTIFICATE", "HEADERS"} {
				delete(values, "OTEL_EXPORTER_OTLP_"+signal+suffix)
			}
		}
	}
	values["COPILOT_OTEL_ENABLED"] = "false"
	values["OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT"] = "NO_CONTENT"
	if cfg.Enabled {
		values["COPILOT_OTEL_ENABLED"] = "true"
		if cfg.CaptureContent != "none" {
			values["OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT"] = "SPAN_ONLY"
		}
		if cfg.Receiver.Enabled {
			base := strings.TrimRight(cfg.Receiver.Endpoint, "/")
			values["COPILOT_OTEL_EXPORTER_TYPE"] = "otlp-http"
			values["OTEL_EXPORTER_OTLP_ENDPOINT"] = base
			for _, signal := range []string{"", "TRACES_", "METRICS_"} {
				prefix := "OTEL_EXPORTER_OTLP_" + signal
				values[prefix+"PROTOCOL"] = "http/json"
				if strings.HasPrefix(base, "https://") {
					values[prefix+"CERTIFICATE"] = cfg.Receiver.CAFile
				}
				values[prefix+"HEADERS"] = "X-Obs-Copilot-Token=" + cfg.Receiver.Token + ",X-Obs-Copilot-Entrypoint=cli"
			}
			values["OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"] = base + "/v1/traces"
			values["OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"] = base + "/v1/metrics"
		} else {
			values["COPILOT_OTEL_EXPORTER_TYPE"] = "file"
			values["COPILOT_OTEL_FILE_EXPORTER_PATH"] = cfg.NativeFiles[0]
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env, nil
}
