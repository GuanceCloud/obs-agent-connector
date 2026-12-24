package devin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const agentName = "devin"

type Config struct {
	Enabled        bool
	Transport      transport.Config
	Resource       map[string]any
	CaptureContent string
	MaxChars       int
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
	PublicKey       string            `json:"publicKey"`
	SecretKey       string            `json:"secretKey"`
	PublicKeyAlias  string            `json:"public_key"`
	SecretKeyAlias  string            `json:"secret_key"`
	Headers         map[string]string `json:"headers"`
	Resource        map[string]any    `json:"resourceAttributes"`
	Capture         string            `json:"captureContent"`
	CaptureAlias    string            `json:"capture_content"`
	MaxChars        int               `json:"max_chars"`
	MaxCharsAlias   int               `json:"maxChars"`
	Timeout         int               `json:"timeoutMs"`
	TimeoutAlias    int               `json:"timeout_ms"`
}

var errConfig = errors.New("Devin configuration is invalid or unreadable")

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
	cfg.Transport.PublicKey = firstText(raw.PublicKey, raw.PublicKeyAlias)
	cfg.Transport.SecretKey = firstText(raw.SecretKey, raw.SecretKeyAlias)
	cfg.Transport.Timeout = time.Duration(boundedInt(raw.Timeout, raw.TimeoutAlias, 10_000, 60_000)) * time.Millisecond
	cfg.Enabled = cfg.Transport.Endpoint != "" || cfg.Transport.TraceURL != ""
	if raw.Enabled != nil {
		cfg.Enabled = *raw.Enabled
	}
	cfg.CaptureContent = strings.ToLower(firstText(raw.Capture, raw.CaptureAlias, "preview"))
	switch cfg.CaptureContent {
	case "none", "preview", "full":
	default:
		cfg.Enabled = false
		return cfg, errConfig
	}
	cfg.MaxChars = boundedInt(raw.MaxChars, raw.MaxCharsAlias, 20_000, 100_000)
	cfg.Resource = runtimeResource(raw.Resource)
	return cfg, nil
}

func (c Config) collector() privacy.Collector {
	policy, _ := privacy.LoadPolicy(c.home, agentName)
	return privacy.Collector{Policy: policy.WithRequiredCredentials(), Mode: c.CaptureContent, MaxChars: c.MaxChars}
}

func runtimeResource(raw map[string]any) map[string]any {
	resource := make(map[string]any, len(raw)+2)
	for key, value := range raw {
		switch key {
		case "user_id", "user_name":
			// Only explicit installation labels qualify. Never attribute a turn
			// to a truncated or redacted identity.
			tag := strings.TrimSpace(text(value))
			if tag == "" || strings.IndexFunc(tag, unicode.IsControl) >= 0 || strings.ContainsAny(tag, "/\\") {
				continue
			}
			safe, _ := (privacy.Policy{}).WithRequiredCredentials().Apply("full", privacy.UserInput, "resourceAttributes."+key, tag, 0)
			if safe == tag {
				resource[key] = tag
			}
			continue
		case "service.name", "agent_id", "agent_name", "agent_version", "env", "host", "service.version", "service.namespace":
		default:
			continue
		}
		switch value := value.(type) {
		case string, bool, float64:
			resource[key] = value
		}
	}
	resource["agent_runtime"] = agentName
	if name, _ := resource["agent_name"].(string); strings.TrimSpace(name) == "" {
		resource["agent_name"] = "Devin"
	}
	return resource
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
