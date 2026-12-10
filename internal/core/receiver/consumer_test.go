package receiver

import (
	"bytes"
	"context"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type testProcessor struct {
	mu      sync.Mutex
	signals []string
	bodies  [][]byte
	closed  bool
}

func (p *testProcessor) Process(ctx context.Context, signal, media string, body []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.signals = append(p.signals, signal)
	p.bodies = append(p.bodies, append([]byte(nil), body...))
	return nil
}
func (p *testProcessor) Close(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

func TestConsumerOwnsDemandAndExplicitProductRoute(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Consumers = map[string]Consumer{"sample": {Enabled: true, ConfigFile: filepath.Join(t.TempDir(), "config.json")}}
	if !cfg.Active() || cfg.Validate() != nil {
		t.Fatal("consumer demand needs no raw forwarding destination")
	}
	if _, err := New(cfg); err == nil {
		t.Fatal("unregistered product processor accepted")
	}
	p := &testProcessor{}
	s, err := New(cfg, map[string]Processor{"sample": p})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"source content"}}]}]}]}`)
	for _, tc := range []struct {
		path string
		want int
	}{{"/v1/logs", 404}, {"/agents/unknown/v1/logs", 404}, {"/agents/sample/v1/logs", 200}} {
		req := httptest.NewRequest("POST", tc.path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("%s: %d", tc.path, w.Code)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.signals) != 1 || p.signals[0] != "logs" || !bytes.Equal(p.bodies[0], body) || !p.closed {
		t.Fatal("product route did not preserve input or close processor")
	}
	if stats := s.Stats(); stats.Processed != 1 || stats.Exported != 0 {
		t.Fatalf("product admission mislabeled raw backend delivery: %+v", stats)
	}
}

func TestConsumerRemovalPreservesOtherDemand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receiver.json")
	for _, name := range []string{"one", "two"} {
		if err := SetConsumer(path, name, filepath.Join(t.TempDir(), name+".json"), true); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetConsumer(path, "one", "", false); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Active() || len(cfg.Consumers) != 1 || !cfg.Consumers["two"].Enabled {
		t.Fatal("one integration removed another integration's demand")
	}
	if err := SetConsumer(path, "two", "", false); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(path)
	if err != nil || cfg.Active() {
		t.Fatal("last consumer left a running-service demand")
	}
}
