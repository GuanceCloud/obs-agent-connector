package integration_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	copilotreceiver "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	sharedreceiver "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

// Identical native IDs are deliberately sent to both real ingress routes. The
// target route, private profile and independent processor determine Agent
// identity and accounting without rewriting the producer's Trace/Span IDs.
func TestCopilotIndependentTargetRoutesAndUploads(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(home, "connector.json"))
	cfg := sharedreceiver.DefaultConfig()
	cfg.AuthToken = strings.Repeat("a", 64)
	cfg.Consumers = map[string]sharedreceiver.Consumer{}
	processors := map[string]sharedreceiver.Processor{}
	readers := map[string]func() []request{}
	concrete := map[string]*copilotreceiver.Processor{}
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		endpoint, requests := copilotTargetBackend(t, "synthetic-"+targetName)
		mode := "full"
		if targetName == copilottarget.VSCode {
			mode = "none"
		}
		path := filepath.Join(home, targetName+".json")
		body, err := json.Marshal(map[string]any{
			"enabled": true, "endpoint": endpoint, "tracePath": tracePath, "metricsPath": metricsPath,
			"headers":        map[string]string{"X-Token": "synthetic-" + targetName},
			"captureContent": mode,
			"resourceAttributes": map[string]any{
				"agent_id": "fixture-" + targetName, "agent_name": "Fixture " + targetName,
				"agent_runtime": "untrusted-override", "copilot.entrypoint": "untrusted-override",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, body)
		p, err := copilotreceiver.NewProcessor(targetName, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close(context.Background()) })
		cfg.Consumers[targetName] = sharedreceiver.Consumer{Enabled: true, ConfigFile: path}
		processors[targetName], concrete[targetName], readers[targetName] = p, p, requests
	}
	s, err := sharedreceiver.New(cfg, processors)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	ingress := httptest.NewTLSServer(s.Handler())
	t.Cleanup(ingress.Close)
	client := ingress.Client()
	t.Cleanup(client.CloseIdleConnections)
	payload := copilotPrivacyRequest(t)
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		for i := 0; i < 2; i++ {
			request, err := http.NewRequest(http.MethodPost, ingress.URL+"/agents/"+targetName+"/v1/traces", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("target %s returned HTTP %d", targetName, response.StatusCode)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		got := decodeUpload(t, readers[targetName]())
		assertCopilotTargetIdentity(t, got, targetName, "fixture-"+targetName)
		got.assertTraceMarker(t, "privacy-user-marker", targetName == copilottarget.CLI)
		if len(got.spans) != 3 {
			t.Fatal("target lost its root, LLM or tool span")
		}
		for _, span := range got.spans {
			if hex.EncodeToString(span.TraceID) != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
				t.Fatal("target routing rewrote the native Trace ID")
			}
			if span.Name == "llm" {
				if input := attribute(span.Attributes, "gen_ai.usage.input_tokens").IntValue; input == nil || *input != 42 {
					t.Fatal("separate identity changed model input token usage")
				}
				if output := attribute(span.Attributes, "gen_ai.usage.output_tokens").IntValue; output == nil || *output != 17 {
					t.Fatal("separate identity changed model output token usage")
				}
			}
		}
		stats := concrete[targetName].Stats()
		if stats.AcceptedSpans != 3 || stats.DuplicateSpans != 3 || stats.CompletedBatches != 1 {
			t.Fatalf("target %s lost independent replay accounting: %#v", targetName, stats)
		}
	}
}

func assertCopilotTargetIdentity(t *testing.T, got upload, targetName, agentID string) {
	t.Helper()
	assertResource := func(attrs []otlp.KeyValue) {
		for key, want := range map[string]string{"agent_runtime": targetName, "copilot.entrypoint": copilottarget.Entrypoint(targetName)} {
			value := attribute(attrs, key).StringValue
			if value == nil || *value != want {
				t.Fatalf("target %s resource %s is not authoritative", targetName, key)
			}
		}
		if agentID != "" {
			if value := attribute(attrs, "agent_id").StringValue; value == nil || *value != agentID {
				t.Fatal("target upload used another Agent identity")
			}
		}
	}
	assertResource(got.resource) // Applies to every Span in the decoded resource.
	for _, span := range got.spans {
		if span.Name == "invoke_agent" {
			if value := attribute(span.Attributes, "copilot.entrypoint").StringValue; value == nil || *value != copilottarget.Entrypoint(targetName) {
				t.Fatal("root entrypoint differs from its target resource")
			}
		}
	}
	metrics, err := wire.DecodeExportMetricsServiceRequest(got.metrics)
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range metrics.ResourceMetrics {
		assertResource(resource.Resource.Attributes)
	}
}

func copilotTargetBackend(t *testing.T, token string) (string, func() []request) {
	t.Helper()
	var mu sync.Mutex
	var requests []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") != token || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("target upload crossed destination credentials or encoding")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer z.Close()
			reader = z
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, request{r.URL.Path, body})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []request {
		mu.Lock()
		defer mu.Unlock()
		return append([]request(nil), requests...)
	}
}
