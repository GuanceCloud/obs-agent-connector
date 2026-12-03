package hook

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/qwenwork/parse"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func TestExportAgentVersion(t *testing.T) {
	const nativeVersion = "1.1.59"
	for _, tc := range []struct {
		name, transcriptVersion, appVersion, want string
	}{
		{"transcript", `,"version":"1.1.59"`, "2.3.4", nativeVersion},
		{"installed app", "", "2.3.4", "2.3.4"},
		{"blank transcript version", `,"version":"  "`, "2.3.4", "2.3.4"},
		{"no version", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, in := setup(t)
			body, err := os.ReadFile(in.TranscriptPath)
			if err != nil {
				t.Fatal(err)
			}
			withVersion := strings.Replace(string(body), `,"version":"1.1.59"`, tc.transcriptVersion, 1)
			if err := os.WriteFile(in.TranscriptPath, []byte(withVersion), 0600); err != nil {
				t.Fatal(err)
			}
			turns, pending, err := parse.Read(in, cfg, nil)
			if err != nil || pending || len(turns) != 1 {
				t.Fatalf("transcript: turns=%d pending=%v err=%v", len(turns), pending, err)
			}
			checkVersion := func(attrs []otlp.KeyValue, key string) {
				t.Helper()
				for _, attr := range attrs {
					if attr.Key == key {
						if tc.want == "" || attr.Value.StringValue == nil || *attr.Value.StringValue != tc.want {
							t.Errorf("%s = %#v, want %q", key, attr.Value, tc.want)
						}
						return
					}
				}
				if tc.want != "" {
					t.Errorf("%s missing, want %q", key, tc.want)
				}
			}
			var traces, metrics atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if strings.Contains(r.URL.Path, "metrics") {
					metrics.Add(1)
					request, err := proto.DecodeExportMetricsServiceRequest(payload)
					if err != nil || len(request.ResourceMetrics) != 1 {
						t.Errorf("metrics payload: resources=%d err=%v", len(request.ResourceMetrics), err)
						return
					}
					checkVersion(request.ResourceMetrics[0].Resource.Attributes, "agent_version")
					return
				}
				traces.Add(1)
				request, err := proto.DecodeExportTraceServiceRequest(payload)
				if err != nil || len(request.ResourceSpans) != 1 {
					t.Errorf("trace payload: resources=%d err=%v", len(request.ResourceSpans), err)
					return
				}
				resource := request.ResourceSpans[0]
				checkVersion(resource.Resource.Attributes, "agent_version")
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						if span.Name == "invoke_agent" {
							checkVersion(span.Attributes, "gen_ai.agent.version")
							return
						}
					}
				}
				t.Error("missing invoke_agent span")
			}))
			defer server.Close()
			cfg.Transport.Endpoint = server.URL
			cfg.Transport.Headers = map[string]string{"Content-Encoding": "identity"}
			lookups := 0
			lookup := func() string {
				lookups++
				return tc.appVersion
			}
			for range 2 {
				if err := export(cfg, turns[0], server.Client(), lookup); err != nil {
					t.Fatal(err)
				}
			}
			wantLookups := 1
			if tc.name == "transcript" {
				wantLookups = 0
			}
			if traces.Load() != 1 || metrics.Load() != 1 || lookups != wantLookups {
				t.Fatalf("traces=%d metrics=%d app lookups=%d (want %d)", traces.Load(), metrics.Load(), lookups, wantLookups)
			}
		})
	}
}
