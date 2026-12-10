package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/collector"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

func TestEnvironmentOnlyEmitsNativeExporterControls(t *testing.T) {
	cfg := config.Config{Enabled: true, CaptureContent: "preview", NativeFiles: []string{"/synthetic/native/cli.jsonl", "/synthetic/native/vscode.jsonl"},
		Transport:          transport.Config{Endpoint: "https://private-upload.invalid", Headers: map[string]string{"X-Token": "synthetic-upload-token", "Authorization": "synthetic-authorization"}, PublicKey: "synthetic-public", SecretKey: "synthetic-secret"},
		ResourceAttributes: map[string]any{"sensitive": "synthetic-private-resource"},
	}
	for _, shell := range []string{"sh", "powershell"} {
		t.Run(shell, func(t *testing.T) {
			var output bytes.Buffer
			if err := WriteEnvironment(&output, shell, cfg); err != nil {
				t.Fatal(err)
			}
			text := output.String()
			for _, secret := range []string{"private-upload.invalid", "synthetic-upload-token", "synthetic-authorization", "synthetic-public", "synthetic-secret", "synthetic-private-resource", "vscode.jsonl", "COPILOT_BASE_URL", "COPILOT_API_KEY", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS"} {
				if strings.Contains(text, secret) {
					t.Fatalf("activation output leaked or altered non-exporter config %q: %s", secret, text)
				}
			}
			for _, expected := range []string{"COPILOT_OTEL_ENABLED", "true", "COPILOT_OTEL_EXPORTER_TYPE", "file", "COPILOT_OTEL_FILE_EXPORTER_PATH", "cli.jsonl", "OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT", "SPAN_ONLY"} {
				if !strings.Contains(text, expected) {
					t.Fatalf("activation missing native control %q: %s", expected, text)
				}
			}
		})
	}
}

func TestShActivationQuotesPathAsLiteral(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh round-trip is exercised on Unix")
	}
	path := "/synthetic/a path/'quote'/$literal/$(printf injected)/`printf injected`/back\\slash\nnext.jsonl"
	var output bytes.Buffer
	if err := WriteEnvironment(&output, "sh", config.Config{Enabled: true, CaptureContent: "none", NativeFiles: []string{path}}); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("sh", "-c", output.String()+`printf '%s\000%s\000%s' "$COPILOT_OTEL_FILE_EXPORTER_PATH" "$COPILOT_OTEL_ENABLED" "$OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT"`)
	command.Env = []string{"PATH=/usr/bin:/bin"}
	body, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(strings.Split(string(body), "\x00"), []string{path, "true", "NO_CONTENT"}) {
		t.Fatalf("shell interpreted path contents instead of literal value: %q", body)
	}
}

func TestPowerShellActivationEscapesQuotesAndPreservesLiteralSyntax(t *testing.T) {
	path := "C:\\synthetic path\\O'Brien\\$literal\\`tick`\\cli.jsonl"
	var output bytes.Buffer
	if err := WriteEnvironment(&output, "powershell", config.Config{Enabled: true, CaptureContent: "full", NativeFiles: []string{path}}); err != nil {
		t.Fatal(err)
	}
	expected := "$env:COPILOT_OTEL_FILE_EXPORTER_PATH = 'C:\\synthetic path\\O''Brien\\$literal\\`tick`\\cli.jsonl'\n"
	if !strings.Contains(output.String(), expected) || !strings.Contains(output.String(), "$env:OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT = 'SPAN_ONLY'") {
		t.Fatalf("PowerShell activation did not preserve single-quoted literal path: %s", output.String())
	}
}

func TestDisabledActivationClearsAutoEnablingFileSettings(t *testing.T) {
	for _, shell := range []string{"sh", "powershell"} {
		t.Run(shell, func(t *testing.T) {
			var output bytes.Buffer
			if err := WriteEnvironment(&output, shell, config.Config{Enabled: false, NativeFiles: []string{"must-not-remain.jsonl"}}); err != nil {
				t.Fatal(err)
			}
			text := output.String()
			for _, name := range []string{"COPILOT_OTEL_FILE_EXPORTER_PATH", "COPILOT_OTEL_EXPORTER_TYPE"} {
				expected := "unset " + name
				if shell == "powershell" {
					expected = "Remove-Item Env:" + name + " -ErrorAction SilentlyContinue"
				}
				if !strings.Contains(text, expected) {
					t.Fatalf("disabled exporter retained auto-enabling native variable: %s", text)
				}
			}
			if !strings.Contains(text, "false") || !strings.Contains(text, "NO_CONTENT") || strings.Contains(text, "must-not-remain") {
				t.Fatalf("disabled activation mismatch: %s", text)
			}
		})
	}
}

func TestEnvironmentRejectsUnsupportedShellMissingFileAndWriterFailure(t *testing.T) {
	var output bytes.Buffer
	if err := WriteEnvironment(&output, "fish", config.Config{}); err == nil || output.Len() != 0 {
		t.Fatal("unsupported shell should fail before writing activation")
	}
	if err := WriteEnvironment(&output, "sh", config.Config{Enabled: true}); err == nil || output.Len() != 0 {
		t.Fatal("enabled exporter without native path should fail before writing activation")
	}
	if err := WriteEnvironment(failingWriter{}, "sh", config.Config{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("activation write failure was swallowed: %v", err)
	}
}

func TestWakeRetainsOnlyReliableAgentStopMetadata(t *testing.T) {
	payload := map[string]any{
		"traceparent": "00-11111111111111111111111111111111-AAAAAAAAAAAAAAAA-01", "stopReason": "end_turn",
		"prompt": "must-not-retain-prompt", "transcriptPath": "/must-not-retain/transcript", "cwd": "/must-not-retain/cwd", "sessionId": "must-not-retain-session",
		"Authorization": "must-not-retain-auth", "X-Token": "must-not-retain-token", "timestamp": 12345,
	}
	for _, event := range []string{"userPromptSubmitted", "errorOccurred", "sessionEnd"} {
		wake := WakeFromPayload(event, payload)
		if !reflect.DeepEqual(wake, collector.Wake{Event: event}) {
			t.Fatalf("non-stop hook retained payload metadata: %#v", wake)
		}
	}
	wake := WakeFromPayload("agentStop", payload)
	if wake.TraceID != "11111111111111111111111111111111" || wake.SpanID != "aaaaaaaaaaaaaaaa" || wake.StopReason != "end_turn" || wake.Timestamp != 0 {
		t.Fatalf("valid stop metadata mismatch: %#v", wake)
	}
	body, _ := json.Marshal(wake)
	if strings.Contains(string(body), "must-not-retain") || strings.Contains(string(body), "Authorization") || strings.Contains(string(body), "X-Token") {
		t.Fatalf("Hook retained unrelated/private fields: %s", body)
	}
	payload["stopReason"] = "must-not-retain-arbitrary-reason"
	if wake := WakeFromPayload("agentStop", payload); wake.StopReason != "" {
		t.Fatalf("arbitrary stop reason was retained: %#v", wake)
	}
}

func TestWakeRejectsInvalidTraceparentContext(t *testing.T) {
	for _, traceparent := range []string{
		"zz-11111111111111111111111111111111-aaaaaaaaaaaaaaaa-yy",
		"ff-11111111111111111111111111111111-aaaaaaaaaaaaaaaa-01",
		"01-11111111111111111111111111111111-aaaaaaaaaaaaaaaa-01",
		"00-11111111111111111111111111111111-aaaaaaaaaaaaaaaa-0",
		"00-11111111111111111111111111111111-aaaaaaaaaaaaaaaa-zz",
		"00-00000000000000000000000000000000-aaaaaaaaaaaaaaaa-01",
		"00-11111111111111111111111111111111-0000000000000000-01",
		"00-11111111111111111111111111111111-aaaaaaaaaaaaaaaa-01-extra",
	} {
		wake := WakeFromPayload("agentStop", map[string]any{"traceparent": traceparent, "stopReason": "cancelled"})
		if wake.TraceID != "" || wake.SpanID != "" {
			t.Fatalf("invalid traceparent supplied invocation identity: %q %#v", traceparent, wake)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
