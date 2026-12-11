package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func splitTargetString(attributes []otlp.KeyValue, key string) string {
	for _, attribute := range attributes {
		if attribute.Key == key && attribute.Value.StringValue != nil {
			return *attribute.Value.StringValue
		}
	}
	return ""
}

func TestIndependentTargetsDoNotShareIdentityUploadsOrPrivacy(t *testing.T) {
	policy := filepath.Join(t.TempDir(), "privacy.json")
	if err := os.WriteFile(policy, []byte(`{"privacy":{"agents":{"copilot-cli":{"categories":{"userInput":false}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
	traceIDs := map[string]string{}
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			uploads := map[string][]byte{}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != name+".invalid" || req.Header.Get("X-Token") != name+"-credential" {
					t.Fatal("target uploaded through another profile")
				}
				compressed, err := gzip.NewReader(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(compressed)
				_ = compressed.Close()
				if err != nil {
					t.Fatal(err)
				}
				if _, duplicate := uploads[req.URL.Path]; duplicate {
					t.Fatal("duplicate native packet produced a repeated signal upload")
				}
				uploads[req.URL.Path] = body
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
			})}
			cfg := fakeConfig()
			cfg.Target = name
			cfg.Transport.Endpoint = "https://" + name + ".invalid"
			cfg.Transport.Headers = map[string]string{"X-Token": name + "-credential"}
			cfg.ResourceAttributes = map[string]any{"agent_id": name + "-id", "agent_name": name + "-display", "agent_runtime": "spoofed", "copilot.entrypoint": "spoofed"}
			p := processorForTest(t, processorOptions{Config: cfg, HTTPClient: client})
			for replay := 0; replay < 2; replay++ {
				if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
					t.Fatal(err)
				}
			}
			for step := 0; step < 4; step++ {
				if err := p.engine.ProcessOnce(); err != nil {
					t.Fatal(err)
				}
			}
			if len(uploads) != 2 || p.Stats().AcceptedSpans != 3 || p.Stats().DuplicateSpans != 3 || p.Stats().CompletedBatches != 1 {
				t.Fatalf("target-local deduplication or signal count differs: %#v", p.Stats())
			}
			packet, err := wire.DecodeExportTraceServiceRequest(uploads["/v1/traces"])
			if err != nil {
				t.Fatal(err)
			}
			spanCount := 0
			for _, resource := range packet.ResourceSpans {
				if splitTargetString(resource.Resource.Attributes, "agent_runtime") != name || splitTargetString(resource.Resource.Attributes, "copilot.entrypoint") != target.Entrypoint(name) || splitTargetString(resource.Resource.Attributes, "agent_id") != name+"-id" {
					t.Fatal("a trace resource lost authoritative target identity")
				}
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						spanCount++
						if traceIDs[name] == "" {
							traceIDs[name] = hex.EncodeToString(span.TraceID)
						}
						if hex.EncodeToString(span.TraceID) != traceIDs[name] {
							t.Fatal("one invocation was split across trace identities")
						}
						if span.Name == "llm" {
							var input, output int64
							for _, attribute := range span.Attributes {
								if attribute.Key == "gen_ai.usage.input_tokens" && attribute.Value.IntValue != nil {
									input = *attribute.Value.IntValue
								}
								if attribute.Key == "gen_ai.usage.output_tokens" && attribute.Value.IntValue != nil {
									output = *attribute.Value.IntValue
								}
							}
							if input != 11 || output != 7 {
								t.Fatal("target identity or privacy changed single-call Token")
							}
						}
					}
				}
			}
			if spanCount != 3 {
				t.Fatal("a target lost a root, model or tool span")
			}
			if captured := bytes.Contains(uploads["/v1/traces"], []byte("hello")); captured != (name == target.VSCode) {
				t.Fatal("one target's privacy policy affected the other target")
			}
			metrics, err := wire.DecodeExportMetricsServiceRequest(uploads["/v1/metrics"])
			if err != nil {
				t.Fatal(err)
			}
			names := map[string]bool{}
			for _, resource := range metrics.ResourceMetrics {
				if splitTargetString(resource.Resource.Attributes, "agent_runtime") != name || splitTargetString(resource.Resource.Attributes, "copilot.entrypoint") != target.Entrypoint(name) || splitTargetString(resource.Resource.Attributes, "agent_id") != name+"-id" {
					t.Fatal("derived metrics lost authoritative target identity")
				}
				for _, scope := range resource.ScopeMetrics {
					for _, metric := range scope.Metrics {
						names[metric.Name] = true
					}
				}
			}
			if len(names) != 4 {
				t.Fatal("target identity changed the four derived metric families")
			}
		})
	}
	if traceIDs[target.CLI] == "" || traceIDs[target.CLI] == traceIDs[target.VSCode] {
		t.Fatal("identical native IDs from independent targets shared a cloud Trace ID")
	}
}

func TestNewProcessorRejectsMissingOrUnknownTargetBeforeLoading(t *testing.T) {
	for _, name := range []string{"", "copilot", "other-agent"} {
		if p, err := NewProcessor(name, filepath.Join(t.TempDir(), "missing.json")); err == nil || p != nil || strings.Contains(err.Error(), "cannot read") {
			t.Fatal("missing or unknown target was not rejected before loading configuration")
		}
	}
}
