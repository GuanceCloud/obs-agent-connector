package activation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func fixtureActivation(t *testing.T) (Config, string) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "native runtime")
	if err := os.WriteFile(target, []byte("synthetic executable"), 0700); err != nil {
		t.Fatal(err)
	}
	captured, err := CaptureTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	c := Config{Version: SchemaVersion, Target: "copilot-cli", CLI: &captured, Environment: map[string]string{
		"COPILOT_OTEL_ENABLED": "true", "COPILOT_OTEL_EXPORTER_TYPE": "otlp-http",
		"COPILOT_OTEL_FILE_EXPORTER_PATH":            "",
		"OTEL_EXPORTER_OTLP_ENDPOINT":                "https://127.0.0.1:14318/agents/copilot-cli",
		"OTEL_EXPORTER_OTLP_PROTOCOL":                "http/json",
		"OTEL_EXPORTER_OTLP_CERTIFICATE":             filepath.Join(t.TempDir(), "ca.pem"),
		"OTEL_EXPORTER_OTLP_HEADERS":                 "Authorization=Bearer%20synthetic-local-ingress",
		"OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT": "SPAN_ONLY",
	}}
	path := filepath.Join(t.TempDir(), "activation.json")
	writeActivation(t, path, c)
	return c, path
}
func writeActivation(t *testing.T, path string, c Config) {
	t.Helper()
	body, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}
func envValues(env []string) map[string]string {
	result := map[string]string{}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			result[k] = v
		}
	}
	return result
}
func TestChildEnvironmentPreservesCallerAndCustomerNodeTrust(t *testing.T) {
	c, _ := fixtureActivation(t)
	inherited := []string{"KEEP=unchanged", "OTEL_EXPORTER_OTLP_ENDPOINT=https://customer.invalid", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://customer.invalid/trace",
		"OTEL_EXPORTER_OTLP_METRICS_HEADERS=customer=value", "OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE=customer-ca", "COPILOT_OTEL_ENDPOINT=https://legacy.invalid",
		"NODE_EXTRA_CA_CERTS=/customer/node-ca.pem"}
	before := append([]string(nil), inherited...)
	original := append([]string(nil), os.Environ()...)
	child, err := ChildEnvironment(inherited, c.Environment)
	if err != nil {
		t.Fatal(err)
	}
	got := envValues(child)
	if got["OTEL_EXPORTER_OTLP_ENDPOINT"] != c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] || got["KEEP"] != "unchanged" || got["NODE_EXTRA_CA_CERTS"] != "/customer/node-ca.pem" {
		t.Fatal("child activation lost scoped settings or customer values")
	}
	for _, key := range []string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", "COPILOT_OTEL_ENDPOINT"} {
		if _, ok := got[key]; ok {
			t.Fatalf("inherited override retained: %s", key)
		}
	}
	if !reflect.DeepEqual(inherited, before) || !reflect.DeepEqual(os.Environ(), original) {
		t.Fatal("activation modified the caller environment")
	}
}
func TestChildEnvironmentPreservesWindowsDriveDirectories(t *testing.T) {
	c, _ := fixtureActivation(t)
	inherited := []string{`=C:=C:\work`, `=D:=D:\data`, "KEEP=unchanged", "OTEL_EXPORTER_OTLP_ENDPOINT=https://customer.invalid"}
	child, err := ChildEnvironment(inherited, c.Environment)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range inherited[:3] {
		found := false
		for _, entry := range child {
			found = found || entry == want
		}
		if !found {
			t.Fatalf("child lost inherited environment entry %q", want)
		}
	}
	if got := envValues(child)["OTEL_EXPORTER_OTLP_ENDPOINT"]; got != c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] {
		t.Fatal("private endpoint was not applied")
	}
}

func TestLauncherScopesArgumentsAndDetectsExecutableReplacement(t *testing.T) {
	c, path := fixtureActivation(t)
	parent := []string{"KEEP=caller", "OTEL_EXPORTER_OTLP_ENDPOINT=https://customer.invalid"}
	args := []string{"--model", "value with spaces", "; literal"}
	var warning bytes.Buffer
	code := launch(path, "cli", args, parent, &warning, func(target string, gotArgs, gotEnv []string) int {
		if target != c.CLI.Path || !reflect.DeepEqual(gotArgs, args) || envValues(gotEnv)["OTEL_EXPORTER_OTLP_ENDPOINT"] != c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] {
			t.Fatal("scoped launch lost target, literal args, or private environment")
		}
		return 37
	})
	if code != 37 || warning.Len() != 0 {
		t.Fatal("launcher changed the native exit code or warned unexpectedly")
	}
	// A different program at the same name must not receive connector settings.
	if err := os.WriteFile(c.CLI.Path, []byte("replaced by another application"), 0700); err != nil {
		t.Fatal(err)
	}
	warning.Reset()
	code = launch(path, "cli", args, parent, &warning, func(_ string, _ []string, env []string) int {
		if !reflect.DeepEqual(parent, env) {
			t.Fatal("unverified replacement received injected environment")
		}
		return 0
	})
	if code != 0 || warning.Len() == 0 || strings.Contains(warning.String(), "synthetic-local-ingress") {
		t.Fatal("replacement fallback was silent or leaked credentials")
	}
}
func TestDisabledActivationDoesNotOverrideCustomerEnvironment(t *testing.T) {
	c, path := fixtureActivation(t)
	c.Environment["COPILOT_OTEL_ENABLED"] = "false"
	writeActivation(t, path, c)
	inherited := []string{"OTEL_EXPORTER_OTLP_ENDPOINT=https://customer.invalid"}
	if code := launch(path, "cli", nil, inherited, &bytes.Buffer{}, func(_ string, _ []string, env []string) int {
		if !reflect.DeepEqual(env, inherited) {
			t.Fatal("disabled activation changed environment")
		}
		return 0
	}); code != 0 {
		t.Fatal(code)
	}
}
func TestActivationRejectsUnsafeOrUnboundedConfiguration(t *testing.T) {
	c, path := fixtureActivation(t)
	for _, mutate := range []func(*Config){
		func(c *Config) { c.Version = 99 },
		func(c *Config) { c.Target = "copilot" },
		func(c *Config) { c.Target = "copilot-vscode" },
		func(c *Config) { c.Harness = c.CLI },
		func(c *Config) { c.Environment["LD_PRELOAD"] = "unrelated" },
		func(c *Config) { c.Environment["OTEL_EXPORTER_OTLP_HEADERS"] = "private\ninjected" },
		func(c *Config) { c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://remote.invalid" },
		func(c *Config) {
			c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://127.0.0.1:14318/agents/copilot-vscode"
		},
		func(c *Config) { c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] = "http://127.0.0.1:14318" },
		func(c *Config) { c.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://user:secret@127.0.0.1:14318" },
	} {
		original, _ := json.Marshal(c)
		var changed Config
		_ = json.Unmarshal(original, &changed)
		mutate(&changed)
		writeActivation(t, path, changed)
		if _, err := Load(path); err == nil {
			t.Fatal("invalid activation accepted")
		}
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), MaxConfigBytes+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("unbounded activation accepted")
	}
	if runtime.GOOS != "windows" {
		writeActivation(t, path, c)
		_ = os.Chmod(path, 0644)
		if _, err := Load(path); err == nil {
			t.Fatal("public activation credentials accepted")
		}
		_ = os.Chmod(path, 0600)
		link := path + ".link"
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(link); err == nil {
			t.Fatal("activation symlink accepted")
		}
	}
}
func TestRuntimeShimNamesAreExact(t *testing.T) {
	for _, path := range []string{"/managed/copilot-runtime", "/managed/copilot-runtime.exe"} {
		if !IsRuntimeShim(path) {
			t.Fatal(path)
		}
	}
	for _, path := range []string{"/managed/copilot", "/managed/obs-agent-connector", "/managed/copilot-runtime-copy"} {
		if IsRuntimeShim(path) {
			t.Fatal(path)
		}
	}
}

func TestMissingActivationPreservesBusinessLaunchWithoutInjection(t *testing.T) {
	c, path := fixtureActivation(t)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	parent := []string{"KEEP=parent", "OTEL_EXPORTER_OTLP_ENDPOINT=https://customer.invalid"}
	called := false
	var warning bytes.Buffer
	run := func(binary string, args, env []string) int {
		called = true
		if binary != c.CLI.Path || !reflect.DeepEqual(env, parent) {
			t.Fatal("fallback target or environment changed")
		}
		return 23
	}
	if got := launch(path, "cli", nil, parent, &warning, run, c.CLI.Path); got != 23 || !called {
		t.Fatal("missing config blocked CLI")
	}
	receipt := map[string]any{"version": 2, "target": "copilot-vscode", "activationVersion": 1, "activationFile": path, "harnessCommand": c.CLI.Path}
	body, _ := json.Marshal(receipt)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "registration.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	called = false
	if got := launch(path, "harness", nil, parent, &warning, run); got != 23 || !called {
		t.Fatal("missing config blocked native Harness")
	}
	if bytes.Contains(warning.Bytes(), []byte("synthetic-local-ingress")) {
		t.Fatal("fallback diagnostic leaked ingress credentials")
	}
}

func BenchmarkCaptureSelectedTarget(b *testing.B) {
	path := os.Getenv("OBS_COPILOT_FINGERPRINT_BENCHMARK_TARGET")
	if path == "" {
		b.Skip("set an explicit local executable to measure startup fingerprint cost")
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(info.Size())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := CaptureTarget(path); err != nil {
			b.Fatal(err)
		}
	}
}
