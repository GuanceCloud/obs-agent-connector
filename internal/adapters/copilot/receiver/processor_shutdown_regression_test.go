package receiver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type shutdownUploadCounts struct {
	traces, metrics atomic.Int64
}

func shutdownProcessor(t *testing.T, now func() time.Time) (*Processor, *shutdownUploadCounts) {
	t.Helper()
	counts := &shutdownUploadCounts{}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
		if strings.HasSuffix(req.URL.Path, "/traces") {
			counts.traces.Add(1)
		} else if strings.HasSuffix(req.URL.Path, "/metrics") {
			counts.metrics.Add(1)
		} else {
			return nil, fmt.Errorf("unexpected upload path %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
	})}
	cfg := fakeConfig()
	cfg.Enabled = true
	p := newProcessor(processorOptions{Config: cfg, HTTPClient: client, SettleDelay: time.Hour, Now: now}, false)
	t.Cleanup(p.engine.cancel)
	return p, counts
}

func startShutdownWorker(t *testing.T, p *Processor) {
	t.Helper()
	go p.work()
	t.Cleanup(func() {
		p.engine.cancel()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			t.Error("shutdown worker did not stop")
		}
	})
}

func TestProcessorCloseDuringUnsettledPrepareFlushesCompleteTrace(t *testing.T) {
	now := time.Now()
	entered, release := make(chan struct{}), make(chan struct{})
	var pause atomic.Bool
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	p, counts := shutdownProcessor(t, func() time.Time {
		if pause.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return now
	})
	if err := p.Process(context.Background(), "traces", "application/json", nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	// Remove admission's wake before the worker starts. The next wake is the
	// explicit Close notification, after admission and closing are published.
	<-p.engine.wake
	pause.Store(true)
	startShutdownWorker(t, p)
	t.Cleanup(unblock)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not reach the unsettled prepare barrier")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- p.Close(ctx) }()
	select {
	case <-p.engine.wake:
	case <-ctx.Done():
		t.Fatal("Close did not publish its shutdown notification")
	}
	unblock()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	stats := p.Stats()
	if stats.CompletedBatches != 1 || counts.traces.Load() != 1 || counts.metrics.Load() != 1 || stats.DroppedBatches != 0 {
		t.Fatalf("shutdown dropped a complete unsettled trace: %#v", stats)
	}
}

func TestProcessorCloseDrainsBeyondOneWorkerBudget(t *testing.T) {
	const complete, incomplete = 65, 40
	// Workflow samples use real collection intervals, so the shutdown clock
	// must advance while the worker drains more than one millisecond of work.
	p, counts := shutdownProcessor(t, time.Now)
	for i := 0; i < complete+incomplete; i++ {
		packet, spans := processorJSON(t, nativeRequest(true))
		if i >= complete {
			packet, spans = processorJSON(t, ancestrySubset(t, encoded(packet), 1))
		}
		for _, value := range spans {
			value.(map[string]any)["traceId"] = fmt.Sprintf("%032x", i+1)
		}
		if err := p.Process(context.Background(), "traces", "application/json", encoded(packet)); err != nil {
			t.Fatal(err)
		}
	}
	startShutdownWorker(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	stats := p.Stats()
	if stats.CompletedBatches != complete || counts.traces.Load() != complete || counts.metrics.Load() != complete || stats.DroppedBatches != 0 {
		t.Fatalf("shutdown stopped at the per-iteration work budget: %#v", stats)
	}
	if stats.MemoryBytes != 0 || stats.NativeTraces != 0 || stats.PendingBatches != 0 || stats.Identities != 0 {
		t.Fatal("shutdown retained native or deduplication state")
	}
}
