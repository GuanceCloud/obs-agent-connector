package activation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

const SchemaVersion = 1
const RuntimeShimName = "copilot-runtime"
const MaxConfigBytes = 1 << 20
const MaxTargetBytes = 512 << 20

type Target struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}
type Config struct {
	Version     int               `json:"version"`
	Target      string            `json:"target"`
	CLI         *Target           `json:"cli,omitempty"`
	Harness     *Target           `json:"harness,omitempty"`
	Environment map[string]string `json:"environment"`
}

// CaptureTarget binds activation to explicitly selected bytes at a stable path.
// A digest detects a later replacement; it does not establish vendor provenance.
func CaptureTarget(path string) (Target, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return Target{}, errors.New("cannot resolve Copilot executable path")
	}
	digest, err := targetDigest(absolute)
	if err != nil {
		return Target{}, err
	}
	return Target{Path: absolute, SHA256: digest}, nil
}

func targetDigest(path string) (string, error) {
	before, err := os.Stat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() > MaxTargetBytes {
		return "", errors.New("configured Copilot executable is not a supported regular file")
	}
	f, err := openTarget(path)
	if err != nil {
		return "", errors.New("configured Copilot executable is unavailable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxTargetBytes {
		return "", errors.New("configured Copilot executable is not a supported regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0 {
		return "", errors.New("configured Copilot file is not executable")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, MaxTargetBytes+1))
	if err != nil || n > MaxTargetBytes {
		return "", errors.New("cannot fingerprint Copilot executable")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (t Target) Validate() error {
	if !filepath.IsAbs(t.Path) || strings.ContainsAny(t.Path, "\x00\r\n") {
		return errors.New("Copilot executable must use an absolute path")
	}
	decoded, err := hex.DecodeString(t.SHA256)
	if err != nil || len(decoded) != sha256.Size {
		return errors.New("invalid Copilot executable fingerprint")
	}
	return nil
}

var allowedEnvironment = map[string]bool{
	"COPILOT_OTEL_ENABLED": true, "COPILOT_OTEL_EXPORTER_TYPE": true,
	"COPILOT_OTEL_FILE_EXPORTER_PATH": true,
	"OTEL_EXPORTER_OTLP_ENDPOINT":     true, "OTEL_EXPORTER_OTLP_PROTOCOL": true,
	"OTEL_EXPORTER_OTLP_CERTIFICATE": true, "OTEL_EXPORTER_OTLP_HEADERS": true,
	"OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT":         true,
	"OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT": true,
	"NODE_EXTRA_CA_CERTS":                                true,
}

func (c Config) Validate() error {
	if c.Version != SchemaVersion {
		return errors.New("unsupported Copilot activation version; reinstall the selected integration")
	}
	if !copilottarget.Valid(c.Target) {
		return errors.New("Copilot activation requires an explicit integration target")
	}
	if (c.Target == copilottarget.CLI && (c.CLI == nil || c.Harness != nil)) || (c.Target == copilottarget.VSCode && (c.Harness == nil || c.CLI != nil)) {
		return errors.New("Copilot executable does not match its integration target")
	}
	for _, t := range []*Target{c.CLI, c.Harness} {
		if t != nil {
			if err := t.Validate(); err != nil {
				return err
			}
		}
	}
	for key, value := range c.Environment {
		if !allowedEnvironment[key] || strings.ContainsAny(value, "\x00\r\n") {
			return errors.New("invalid Copilot activation environment")
		}
	}
	if c.Environment["COPILOT_OTEL_ENABLED"] != "true" && c.Environment["COPILOT_OTEL_ENABLED"] != "false" {
		return errors.New("invalid Copilot activation switch")
	}
	if c.Environment["COPILOT_OTEL_ENABLED"] == "true" {
		u, err := url.Parse(c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"])
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("Copilot activation requires a local HTTPS OTLP endpoint")
		}
		if strings.TrimSuffix(u.Path, "/") != "/agents/"+c.Target {
			return errors.New("Copilot activation endpoint does not match its integration target")
		}
		host := u.Hostname()
		if host != "localhost" {
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return errors.New("Copilot activation endpoint must use loopback")
			}
		}
		if c.Environment["COPILOT_OTEL_EXPORTER_TYPE"] != "otlp-http" || c.Environment["OTEL_EXPORTER_OTLP_PROTOCOL"] != "http/json" {
			return errors.New("Copilot activation requires native OTLP HTTP JSON")
		}
		if !filepath.IsAbs(c.Environment["OTEL_EXPORTER_OTLP_CERTIFICATE"]) || c.Environment["OTEL_EXPORTER_OTLP_HEADERS"] == "" {
			return errors.New("Copilot activation requires local TLS trust and authentication")
		}
	}
	return nil
}

func Load(path string) (Config, error) {
	var c Config
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxConfigBytes {
		return c, errors.New("Copilot activation is unavailable; reinstall the selected integration or open a new terminal after removal")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return c, errors.New("Copilot activation must be private to its owner")
	}
	f, err := os.Open(path)
	if err != nil {
		return c, errors.New("cannot open Copilot activation")
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil || len(body) > MaxConfigBytes {
		return c, errors.New("Copilot activation exceeds its size limit")
	}
	if json.Unmarshal(body, &c) != nil {
		return c, errors.New("invalid Copilot activation")
	}
	if err = c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}
