// Package receiver normalizes Copilot native OTLP in the shared receiver.
package receiver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

type processorOptions struct {
	Config                                                         config.Config
	MemoryMaxBytes, TraceMaxBytes, RequestMaxBytes                 int64
	MaxIdentities, MaxAttempts                                     int
	IncompleteTTL, DedupTTL, BatchTimeout, RetryDelay, SettleDelay time.Duration
	AncestryWait                                                   time.Duration
	HTTPClient                                                     *http.Client
	Now                                                            func() time.Time
}

type counters struct {
	AcceptedRequests, AcceptedSpans, FilteredSpans, Duplicates, UploadAttempts, UploadFailures, CompletedBatches atomic.Uint64
	DroppedSpans, DroppedBatches, DroppedTraceBatches, DroppedMetricBatches, IncompleteSpans, LateSpans          atomic.Uint64
	EvictedTraces, EvictedSpans                                                                                  atomic.Uint64
}

// engine owns bounded, ephemeral state only; the shared receiver owns ingress
// sockets, process lifecycle and immutable processor configuration snapshots.
type engine struct {
	admissionClosed    atomic.Bool
	o                  processorOptions
	stateMu, processMu sync.Mutex
	cfg                config.Config
	stats              counters
	wake               chan struct{}
	ctx                context.Context
	cancel             context.CancelFunc
	client             *http.Client
	traces             map[string]*traceBuffer
	seen               map[string]identity
	expiry             expiryQueue
	batches            map[string]*batch
	used               int64
	lastError          string
	workflowObserved   time.Time
	interactionInputs  map[interactionInputKey]*interactionInput
	interactionBytes   int64
	interactionPrivacy string
}

func (r *engine) now() time.Time {
	if r.o.Now != nil {
		return r.o.Now()
	}
	return time.Now()
}
func (r *engine) config() config.Config { return r.cfg }
func privacyKey(c config.Config) string {
	return privacy.NewCollector(c.Target, c.CaptureContent, c.MaxChars).Revision()
}
func (r *engine) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}
func digest(v []byte) string { s := sha256.Sum256(v); return hex.EncodeToString(s[:]) }
