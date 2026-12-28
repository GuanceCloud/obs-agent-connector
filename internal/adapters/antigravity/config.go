package antigravity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const agentName = "antigravity"

// The built-in state directory is already private. Configured locations may
// also hold another adapter's state.Manager ledger and recovery files.
const privateStateDir = ".obs-agent-connector-antigravity"

type Config struct {
	Enabled        bool
	Transport      transport.Config
	Resource       map[string]any
	CaptureContent string
	MaxChars       int
	CancelRecovery bool
	StateDir       string
	LogFile        string
	home           string
	root           string
}

type ConfigOptions struct {
	Home string
	// ConfigRoot overrides the managed Agent directory containing gtrace.json.
	ConfigRoot string
}

type configFile struct {
	Enabled         *bool             `json:"enabled"`
	Endpoint        string            `json:"endpoint"`
	BaseURL         string            `json:"base_url"`
	TracePath       string            `json:"tracePath"`
	TracePathAlias  string            `json:"trace_path"`
	MetricPath      string            `json:"metricsPath"`
	MetricPathAlias string            `json:"metrics_path"`
	TraceURL        string            `json:"otel_traces_url"`
	MetricURL       string            `json:"otel_metrics_url"`
	Headers         map[string]string `json:"headers"`
	Resource        map[string]any    `json:"resourceAttributes"`
	Capture         string            `json:"captureContent"`
	CaptureAlias    string            `json:"capture_content"`
	MaxChars        int               `json:"max_chars"`
	MaxCharsAlias   int               `json:"maxChars"`
	Timeout         int               `json:"timeoutMs"`
	TimeoutAlias    int               `json:"timeout_ms"`
	StateDir        string            `json:"state_dir"`
	StateDirAlias   string            `json:"stateDir"`
	CancelRecovery  *bool             `json:"cancelRecovery"`
}

var errConfig = errors.New("Antigravity configuration is invalid or unreadable")

// ResolveConfig reads only connector-managed configuration.
func ResolveConfig(options ConfigOptions) (Config, error) {
	home := options.Home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return Config{}, errConfig
		}
	}
	root := options.ConfigRoot
	if root == "" {
		root = agentfiles.Directory(home, agentName)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return Config{}, errConfig
	}
	cfg := Config{
		home: home, root: root, StateDir: filepath.Join(root, "state"),
		LogFile: filepath.Join(root, agentfiles.HookLogFileName),
	}
	body, err := readRegularFile(filepath.Join(root, agentfiles.ConfigFileName), 256<<10)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, errConfig
	}
	var raw *configFile
	if json.Unmarshal(body, &raw) != nil || raw == nil {
		return cfg, errConfig
	}
	cfg.Transport.Endpoint = strings.TrimRight(firstText(raw.Endpoint, raw.BaseURL), "/")
	cfg.Transport.TracePath = firstText(raw.TracePath, raw.TracePathAlias, "v1/traces")
	cfg.Transport.MetricsPath = firstText(raw.MetricPath, raw.MetricPathAlias)
	if cfg.Transport.MetricsPath == "" {
		cfg.Transport.MetricsPath = "v1/metrics"
		if strings.Trim(cfg.Transport.TracePath, "/") == "v1/write/otel-llm" {
			cfg.Transport.MetricsPath = "v1/write/otel-metrics"
		}
	}
	cfg.Transport.TraceURL = strings.TrimSpace(raw.TraceURL)
	cfg.Transport.MetricsURL = strings.TrimSpace(raw.MetricURL)
	cfg.Transport.Headers = raw.Headers
	cfg.Transport.Timeout = time.Duration(boundedInt(raw.Timeout, raw.TimeoutAlias, 10_000, 60_000)) * time.Millisecond
	cfg.Enabled = cfg.Transport.Endpoint != "" || cfg.Transport.TraceURL != ""
	if raw.Enabled != nil {
		cfg.Enabled = *raw.Enabled
	}
	cfg.CancelRecovery = raw.CancelRecovery == nil || *raw.CancelRecovery
	cfg.CaptureContent = strings.ToLower(firstText(raw.Capture, raw.CaptureAlias, "preview"))
	switch cfg.CaptureContent {
	case "none", "preview", "full":
	default:
		cfg.Enabled = false
		return cfg, errConfig
	}
	cfg.MaxChars = boundedInt(raw.MaxChars, raw.MaxCharsAlias, 20_000, 100_000)
	if dir := firstText(raw.StateDir, raw.StateDirAlias); dir != "" {
		if expanded, ok := expandHome(dir, home); ok {
			dir = expanded
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		cfg.StateDir = filepath.Join(dir, privateStateDir)
	}
	cfg.Resource = runtimeResource(raw.Resource)
	return cfg, nil
}

func (c Config) collector(maxChars int) privacy.Collector {
	policy, _ := privacy.LoadPolicy(c.home, agentName)
	policy.LogDiagnostic(c.LogFile)
	return privacy.Collector{Policy: policy.WithRequiredCredentials(), Mode: c.CaptureContent, MaxChars: maxChars}
}

func runtimeResource(raw map[string]any) map[string]any {
	resource := make(map[string]any, len(raw)+2)
	for key, value := range raw {
		switch key {
		case "session_id", "conversation_id", "gen_ai.conversation.id", "turn_id", "antigravity_surface":
			continue
		}
		switch value := value.(type) {
		case string, bool, float64:
			resource[key] = value
		}
	}
	resource["agent_runtime"] = agentName
	if name, _ := resource["agent_name"].(string); strings.TrimSpace(name) == "" {
		resource["agent_name"] = "Antigravity"
	}
	return resource
}

func expandHome(value, home string) (string, bool) {
	if strings.HasPrefix(value, "~/") || strings.HasPrefix(value, "~\\") {
		return filepath.Join(home, value[2:]), true
	}
	return value, false
}

func firstText(values ...string) string {
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

func boundedInt(first, second, fallback, maximum int) int {
	for _, value := range []int{first, second} {
		if value > 0 {
			return min(value, maximum)
		}
	}
	return fallback
}
