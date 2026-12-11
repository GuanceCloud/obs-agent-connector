package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	claudeconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/config"
	codebuddyconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/codebuddy/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	kiroconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/kiro/config"
	qwenworkconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/qwenwork/config"
	sharedreceiver "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

const copilotActivationHelper = "OBS_COPILOT_ACTIVATION_TEST_HELPER"

type copilotProcessSnapshot struct {
	Environment map[string]string `json:"environment"`
	Arguments   []string          `json:"arguments,omitempty"`
}

type coexistenceTransport struct {
	Endpoint string
	Headers  map[string]string
}

// This helper is entered only by temporary fixture scripts. The launcher still
// executes its real argument parser and child-environment construction; it never
// invokes a model, an installed Copilot, or the user's service manager.
func TestCopilotActivationProcessHelper(t *testing.T) {
	if os.Getenv(copilotActivationHelper) != "1" {
		t.Skip("subprocess helper")
	}
	var args []string
	for i, value := range os.Args {
		if value == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(90)
	}
	switch args[0] {
	case "connector":
		if len(args) < 3 || args[1] != "internal" || args[2] != "copilot-launch" {
			os.Exit(91)
		}
		os.Exit(activation.RunCLI(args[3:]))
	case "snapshot":
		if len(args) != 2 {
			os.Exit(92)
		}
		writeCopilotProcessSnapshot(args[1], nil)
	case "copilot":
		writeCopilotProcessSnapshot(os.Getenv("OBS_COPILOT_ACTIVATION_CHILD_REPORT"), args[1:])
		os.Exit(23)
	default:
		os.Exit(93)
	}
	os.Exit(0)
}

func writeCopilotProcessSnapshot(path string, args []string) {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	body, err := json.Marshal(copilotProcessSnapshot{Environment: env, Arguments: args})
	if err != nil || os.WriteFile(path, body, 0600) != nil {
		os.Exit(94)
	}
}

func TestCopilotActivationPreservesOtherAgentsAndParentEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell activation; native Windows process behavior is tested separately")
	}
	for _, inheritedExporter := range []bool{false, true} {
		name := "clean-shell"
		if inheritedExporter {
			name = "existing-customer-exporter"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			project := t.TempDir()
			connector := filepath.Join(home, "connector with spaces'", "obs-agent-connector")
			copilot := filepath.Join(home, "renamed CLI's directory", "user-selected-copilot")
			profile := filepath.Join(home, ".bashrc")
			commonConfig := filepath.Join(home, ".obs-agent-connector", "config.json")
			receiverConfig := filepath.Join(home, ".obs-agent-connector", "receiver", "config.json")
			testBinary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			for path, mode := range map[string]string{connector: "connector", copilot: "copilot"} {
				body := "#!/bin/sh\nexec \"$OBS_COPILOT_ACTIVATION_TEST_BINARY\" -test.run='^TestCopilotActivationProcessHelper$' -- " + mode + " \"$@\"\n"
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			originalProfile := []byte("# Customer profile, preserved by installation and removal.\n")
			writeFile(t, profile, originalProfile)
			for key, value := range map[string]string{
				"HOME": home, "USERPROFILE": home, "COPILOT_HOME": filepath.Join(home, ".copilot"),
				"COPILOT_BINARY": copilot, "COPILOT_VSCODE_APP": filepath.Join(home, "missing-code.app"),
				"OBS_AGENT_CONNECTOR_CONFIG": commonConfig, "NODE_EXTRA_CA_CERTS": "",
			} {
				t.Setenv(key, value)
			}
			for _, entry := range os.Environ() {
				key, _, _ := strings.Cut(entry, "=")
				if strings.HasPrefix(key, "OTEL_") || strings.HasPrefix(key, "COPILOT_OTEL_") || strings.HasPrefix(key, "GTRACE_") || key == "TRACE_TO_GTRACE" || key == "X_TOKEN" {
					t.Setenv(key, "")
				}
			}
			if err := os.MkdirAll(filepath.Dir(commonConfig), 0700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, commonConfig, []byte(`{}`))
			agentFiles := map[string][]byte{}
			for _, agent := range []string{"claude", "codebuddy", "kiro", "qwenwork-cn"} {
				path := filepath.Join(home, ".obs-agent-connector", agent, "gtrace.json")
				body := []byte(fmt.Sprintf(`{"enabled":true,"endpoint":"https://%s-cloud.example.invalid","headers":{"X-Token":"synthetic-%s-token"},"captureContent":"none"}`, agent, agent))
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				writeFile(t, path, body)
				agentFiles[path] = body
			}
			parentEnv := map[string]string{
				"PATH": "/usr/bin:/bin", "HOME": home, "USERPROFILE": home, "SHELL": "/bin/bash",
				"OBS_AGENT_CONNECTOR_CONFIG": commonConfig, copilotActivationHelper: "1",
				"OBS_COPILOT_ACTIVATION_TEST_BINARY":  testBinary,
				"OBS_COPILOT_ACTIVATION_CHILD_REPORT": filepath.Join(home, "child.json"),
			}
			if inheritedExporter {
				for key, value := range map[string]string{
					"OTEL_EXPORTER_OTLP_ENDPOINT":    "https://customer-exporter.example.invalid",
					"OTEL_EXPORTER_OTLP_PROTOCOL":    "http/protobuf",
					"OTEL_EXPORTER_OTLP_HEADERS":     "Authorization=Bearer%20synthetic-customer-token",
					"OTEL_EXPORTER_OTLP_CERTIFICATE": "/synthetic/customer-otel-ca.pem",
					"NODE_EXTRA_CA_CERTS":            "/synthetic/customer-node-ca.pem",
				} {
					parentEnv[key] = value
					t.Setenv(key, value)
				}
			}
			baseline := coexistenceTransports(home, project, parentEnv)
			for agent, transport := range baseline {
				wantEndpoint := "https://" + agent + "-cloud.example.invalid"
				if inheritedExporter {
					wantEndpoint = parentEnv["OTEL_EXPORTER_OTLP_ENDPOINT"]
				}
				if transport.Endpoint != wantEndpoint || transport.Headers["X-Token"] != "synthetic-"+agent+"-token" {
					t.Fatal("fixture did not load the existing Agent transport")
				}
			}
			startCalls := 0
			_, err = telemetryinstall.InstallCopilot(telemetryinstall.CopilotOptions{
				CodexOptions: telemetryinstall.CodexOptions{
					Home: home, SourceExecutable: connector, DestinationExecutable: connector,
					Endpoint: "https://copilot-cloud.example.invalid", XToken: "synthetic-copilot-token",
				},
				CLICommand: copilot, CopilotHome: filepath.Join(home, ".copilot"),
				CLIProfileFiles: []string{profile}, VSCodeSettingsFiles: []string{},
				SharedReceiverConfigFile: receiverConfig,
				StartSharedReceiver: func(path, binary string) error {
					startCalls++
					if path != receiverConfig || binary != connector {
						t.Fatal("service reconciliation escaped the isolated fixture")
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if startCalls != 1 {
				t.Fatal("installation did not reconcile exactly one shared service")
			}
			cfg, err := sharedreceiver.LoadConfig(receiverConfig)
			if err != nil {
				t.Fatal(err)
			}
			for path, original := range agentFiles {
				if body, err := os.ReadFile(path); err != nil || !bytes.Equal(body, original) {
					t.Fatal("Copilot installation changed another Agent's config")
				}
			}
			beforePath, sourcedPath, afterPath := filepath.Join(home, "before.json"), filepath.Join(home, "sourced.json"), filepath.Join(home, "after.json")
			script := `"$1" -test.run='^TestCopilotActivationProcessHelper$' -- snapshot "$3"
. "$2"
"$1" -test.run='^TestCopilotActivationProcessHelper$' -- snapshot "$4"
copilot 'argument with spaces' 'literal $(not-executed)' "single'quote"
status=$?
"$1" -test.run='^TestCopilotActivationProcessHelper$' -- snapshot "$5"
exit "$status"`
			cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", script, "copilot-coexistence", testBinary, profile, beforePath, sourcedPath, afterPath)
			cmd.Dir = project
			for key, value := range parentEnv {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			output, launchErr := cmd.CombinedOutput()
			if bytes.Contains(output, []byte(cfg.AuthToken)) {
				t.Fatal("activation diagnostics exposed the private ingress credential")
			}
			if launchErr == nil {
				t.Fatal("the native exit status was not preserved")
			} else if exit, ok := launchErr.(*exec.ExitError); !ok || exit.ExitCode() != 23 {
				// Diagnostics intentionally avoid logging environment contents or tokens.
				t.Fatalf("isolated launch failed with exit %v and %d diagnostic bytes", launchErr, len(output))
			}
			before := readCopilotProcessSnapshot(t, beforePath)
			for _, path := range []string{sourcedPath, afterPath} {
				got := readCopilotProcessSnapshot(t, path)
				delete(before.Environment, "_")
				delete(got.Environment, "_")
				if !reflect.DeepEqual(got.Environment, before.Environment) {
					t.Fatal("loading or calling the Copilot function changed the parent environment")
				}
				if !reflect.DeepEqual(coexistenceTransports(home, project, got.Environment), baseline) {
					t.Fatal("Copilot activation redirected another Agent's exporter")
				}
			}
			child := readCopilotProcessSnapshot(t, parentEnv["OBS_COPILOT_ACTIVATION_CHILD_REPORT"])
			if child.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://"+cfg.Listen+"/agents/copilot" || child.Environment["COPILOT_OTEL_EXPORTER_TYPE"] != "otlp-http" || child.Environment["OTEL_EXPORTER_OTLP_PROTOCOL"] != "http/json" {
				t.Fatal("the selected Copilot child did not receive native OTLP activation")
			}
			if !strings.Contains(child.Environment["OTEL_EXPORTER_OTLP_HEADERS"], cfg.AuthToken) {
				t.Fatal("the selected Copilot child did not receive its private ingress authorization")
			}
			if !reflect.DeepEqual(child.Arguments, []string{"argument with spaces", "literal $(not-executed)", "single'quote"}) {
				t.Fatal("the Copilot function reinterpreted caller arguments")
			}
			later := []byte("# Customer added this after installation.\n")
			body, err := os.ReadFile(profile)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, profile, append(body, later...))
			if _, err := telemetryinstall.RemoveAdapter("copilot", home, telemetryinstall.RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
				t.Fatal(err)
			}
			if body, err := os.ReadFile(profile); err != nil || !bytes.Equal(body, append(originalProfile, later...)) {
				t.Fatal("Copilot removal did not preserve the customer profile")
			}
			for path, original := range agentFiles {
				if body, err := os.ReadFile(path); err != nil || !bytes.Equal(body, original) {
					t.Fatal("Copilot removal changed another Agent's config")
				}
			}
		})
	}
}

func readCopilotProcessSnapshot(t *testing.T, path string) copilotProcessSnapshot {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("fixture process did not write its result")
	}
	var snapshot copilotProcessSnapshot
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal("invalid fixture process result")
	}
	return snapshot
}

func coexistenceTransports(home, project string, env map[string]string) map[string]coexistenceTransport {
	claude := claudeconfig.Resolve(claudeconfig.ResolveOptions{Home: home, Cwd: project, Env: env})
	codebuddy := codebuddyconfig.Resolve(codebuddyconfig.ResolveOptions{Home: home, Cwd: project, Env: env})
	kiro := kiroconfig.Resolve(kiroconfig.ResolveOptions{Home: home, Cwd: project, Env: env})
	qwenwork := qwenworkconfig.Resolve(qwenworkconfig.ResolveOptions{Home: home, Env: env})
	return map[string]coexistenceTransport{
		"claude":      {Endpoint: claude.Transport.Endpoint, Headers: claude.Transport.Headers},
		"codebuddy":   {Endpoint: codebuddy.Transport.Endpoint, Headers: codebuddy.Transport.Headers},
		"kiro":        {Endpoint: kiro.Transport.Endpoint, Headers: kiro.Transport.Headers},
		"qwenwork-cn": {Endpoint: qwenwork.Transport.Endpoint, Headers: qwenwork.Transport.Headers},
	}
}
