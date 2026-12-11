package config

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const (
	DefaultMaxChars  = 20_000
	DefaultTimeoutMs = 10_000
)

type Config struct {
	Target             string
	Enabled            bool
	Transport          transport.Config
	ResourceAttributes map[string]any
	CaptureContent     string
	MaxChars           int
}

type ResolveOptions struct {
	Target     string
	Env        map[string]string
	Home       string
	Cwd        string
	ConfigFile string
	// ConfigJSON supplies an already bounded snapshot instead of reading ConfigFile.
	// A nil slice preserves the existing file-loading behavior.
	ConfigJSON []byte
}

func Resolve(options ResolveOptions) Config {
	if !target.Valid(options.Target) {
		return Config{Target: options.Target, CaptureContent: "none", MaxChars: DefaultMaxChars}
	}
	env := options.Env
	if env == nil {
		env = environment()
	}
	home := options.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	merged := map[string]any{
		"tracePath": "v1/traces", "metricsPath": "v1/metrics",
		"captureContent": "preview", "maxChars": DefaultMaxChars,
		"timeoutMs": DefaultTimeoutMs, "headers": map[string]any{},
		"resourceAttributes": map[string]any{
			"service.name": "gtrace-" + options.Target, "telemetry.sdk.name": "gtrace",
			"telemetry.sdk.language": "go", "agent_runtime": options.Target,
		},
	}
	configFile := options.ConfigFile
	if configFile == "" {
		configFile = agentfiles.ConfigPath(home, options.Target)
	}
	fileConfig := map[string]any{}
	if options.ConfigJSON == nil {
		fileConfig = readJSON(configFile)
	} else {
		_ = json.Unmarshal(options.ConfigJSON, &fileConfig)
	}
	for _, source := range []map[string]any{
		fileConfig,
		environmentConfig(env, options.Target),
	} {
		merge(merged, source)
	}

	endpoint := firstString(merged, "endpoint", "base_url")
	tracePath := normalizedPath(firstString(merged, "tracePath", "trace_path"), "v1/traces")
	metricsPath := normalizedPath(firstString(merged, "metricsPath", "metrics_path"), "v1/metrics")
	if metricsPath == "v1/metrics" && tracePath == "v1/write/otel-llm" {
		metricsPath = "v1/write/otel-metrics"
	}
	traceURL := firstString(merged, "otel_traces_url", "tracesEndpoint", "traceEndpoint")
	metricsURL := firstString(merged, "otel_metrics_url", "metricsEndpoint", "metricEndpoint")
	enabled, hasEnabled := boolean(merged["enabled"])
	if !hasEnabled {
		enabled = endpoint != "" || traceURL != "" || metricsURL != ""
	}
	capture := strings.ToLower(firstString(merged, "captureContent", "capture_content"))
	if capture != "none" && capture != "full" {
		capture = "preview"
	}
	resource := primitiveMap(merged["resourceAttributes"])
	resource["agent_runtime"] = options.Target
	resource["copilot.entrypoint"] = target.Entrypoint(options.Target)
	return Config{
		Target:  options.Target,
		Enabled: enabled,
		Transport: transport.Config{
			Endpoint: strings.TrimRight(endpoint, "/"), TracePath: tracePath, MetricsPath: metricsPath,
			TraceURL: strings.TrimRight(traceURL, "/"), MetricsURL: strings.TrimRight(metricsURL, "/"),
			Headers: stringMap(merged["headers"]), PublicKey: firstString(merged, "public_key", "publicKey"),
			SecretKey: firstString(merged, "secret_key", "secretKey"),
			Timeout:   time.Duration(integer(merged["timeoutMs"], integer(merged["timeout_ms"], DefaultTimeoutMs))) * time.Millisecond,
		},
		ResourceAttributes: resource,
		CaptureContent:     capture,
		MaxChars:           bounded(integer(merged["maxChars"], integer(merged["max_chars"], DefaultMaxChars)), 1, 100_000, DefaultMaxChars),
	}
}

func environmentConfig(env map[string]string, targetName string) map[string]any {
	prefix := "OBS_" + strings.ToUpper(strings.ReplaceAll(targetName, "-", "_")) + "_"
	return clean(map[string]any{
		"enabled":            firstEnv(env, prefix+"ENABLED"),
		"endpoint":           firstEnv(env, prefix+"ENDPOINT", "GTRACE_ENDPOINT"),
		"otel_traces_url":    firstEnv(env, prefix+"TRACES_ENDPOINT"),
		"otel_metrics_url":   firstEnv(env, prefix+"METRICS_ENDPOINT"),
		"tracePath":          firstEnv(env, prefix+"TRACE_PATH", "GTRACE_TRACE_PATH"),
		"metricsPath":        firstEnv(env, prefix+"METRICS_PATH", "GTRACE_METRICS_PATH"),
		"headers":            parseObject(firstEnv(env, prefix+"HEADERS")),
		"resourceAttributes": parseObject(firstEnv(env, prefix+"RESOURCE_ATTRIBUTES")),
		"captureContent":     firstEnv(env, prefix+"CAPTURE_CONTENT", "GTRACE_CAPTURE_CONTENT"),
		"maxChars":           firstEnv(env, prefix+"MAX_CHARS", "GTRACE_MAX_CHARS"),
		"timeoutMs":          firstEnv(env, prefix+"TIMEOUT_MS", "GTRACE_TIMEOUT_MS"),
	})
}

func readJSON(path string) map[string]any {
	body, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var value map[string]any
	if json.Unmarshal(body, &value) != nil {
		return map[string]any{}
	}
	return value
}

func merge(target, source map[string]any) {
	for key, value := range source {
		if value == nil || value == "" {
			continue
		}
		if key == "headers" || key == "resourceAttributes" {
			current := objectMap(target[key])
			for childKey, childValue := range objectMap(value) {
				current[childKey] = childValue
			}
			target[key] = current
			continue
		}
		target[key] = value
	}
}

func environment() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			out[key] = value
		}
	}
	return out
}

func firstEnv(env map[string]string, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(env[name]); value != "" {
			return value
		}
	}
	return ""
}

func firstString(values map[string]any, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(toString(values[name])); value != "" {
			return value
		}
	}
	return ""
}

func toString(value any) string {
	switch current := value.(type) {
	case string:
		return current
	case bool:
		return strconv.FormatBool(current)
	case float64:
		return strconv.FormatFloat(current, 'f', -1, 64)
	case json.Number:
		return current.String()
	}
	return ""
}

func objectMap(value any) map[string]any {
	out := map[string]any{}
	if current, ok := value.(map[string]any); ok {
		for key, item := range current {
			out[key] = item
		}
	}
	return out
}

func stringMap(value any) map[string]string {
	out := map[string]string{}
	for key, item := range objectMap(value) {
		if text := strings.TrimSpace(toString(item)); text != "" {
			out[key] = text
		}
	}
	return out
}

func primitiveMap(value any) map[string]any {
	out := map[string]any{}
	for key, item := range objectMap(value) {
		switch item.(type) {
		case string, bool, float64, int, int64:
			out[key] = item
		}
	}
	return out
}

func parseObject(value string) map[string]any {
	out := map[string]any{}
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") {
		_ = json.Unmarshal([]byte(value), &out)
		return out
	}
	for _, entry := range strings.Split(value, ",") {
		if key, item, ok := strings.Cut(entry, "="); ok && strings.TrimSpace(key) != "" && strings.TrimSpace(item) != "" {
			out[strings.TrimSpace(key)] = strings.TrimSpace(item)
		}
	}
	return out
}

func clean(value map[string]any) map[string]any {
	for key, item := range value {
		if item == nil || item == "" {
			delete(value, key)
		}
	}
	return value
}

func integer(value any, fallback int) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(toString(value)))
	if err == nil {
		return parsed
	}
	return fallback
}

func boolean(value any) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(toString(value))) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}

func normalizedPath(value, fallback string) string {
	if value = strings.Trim(strings.TrimSpace(value), "/"); value != "" {
		return value
	}
	return fallback
}

func bounded(value, minimum, maximum, fallback int) int {
	if value < minimum || value > maximum {
		return fallback
	}
	return value
}
