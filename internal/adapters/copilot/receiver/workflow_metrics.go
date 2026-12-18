package receiver

import (
	"errors"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

// sampleWorkflowMetrics records workflow duration at collection time, leaving
// the measured duration and native span times intact. Parent and child spans
// can end at the same instant; using that source time for both histogram points
// would overwrite one in a millisecond-resolution series store.
//
// processMu serializes callers. A clock collision uses the existing batch
// timer, with no additional queue, synthetic timestamps or retry attempts.
func (r *engine) sampleWorkflowMetrics(b *batch) (time.Time, error) {
	if b.MetricsSampled {
		return time.Time{}, nil
	}
	packet, err := proto.DecodeExportMetricsServiceRequest(b.MetricsPayload)
	if err != nil {
		return time.Time{}, err
	}
	var point *otlp.HistogramDataPoint
	for ri := range packet.ResourceMetrics {
		for si := range packet.ResourceMetrics[ri].ScopeMetrics {
			for mi := range packet.ResourceMetrics[ri].ScopeMetrics[si].Metrics {
				metric := &packet.ResourceMetrics[ri].ScopeMetrics[si].Metrics[mi]
				if metric.Name != "gen_ai.workflow.duration" || metric.Histogram == nil {
					continue
				}
				for pi := range metric.Histogram.DataPoints {
					// Normalization queues one native invocation per batch. Do not
					// silently reintroduce collisions if that invariant changes.
					if point != nil {
						return time.Time{}, errors.New("multiple workflow observations in one native batch")
					}
					point = &metric.Histogram.DataPoints[pi]
				}
			}
		}
	}
	if point == nil {
		b.MetricsSampled = true
		return time.Time{}, nil
	}
	now := r.now()
	if now.UnixNano() <= 0 {
		return time.Time{}, errors.New("workflow collection time is unavailable")
	}
	if !r.workflowObserved.IsZero() && now.UnixMilli() <= r.workflowObserved.UnixMilli() {
		return time.UnixMilli(r.workflowObserved.UnixMilli() + 1), nil
	}
	point.StartTimeUnixNano = 0 // The first collection interval is unknown.
	if !r.workflowObserved.IsZero() {
		point.StartTimeUnixNano = uint64(r.workflowObserved.UnixNano())
	}
	point.TimeUnixNano = uint64(now.UnixNano())
	payload := proto.EncodeExportMetricsServiceRequest(packet)
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	delta := int64(len(payload) - len(b.MetricsPayload))
	if delta > 0 && (b.Bytes+delta > r.o.TraceMaxBytes || r.used+delta > r.o.MemoryMaxBytes) {
		return time.Time{}, ErrCapacity
	}
	b.MetricsPayload = payload
	b.MetricsSampled = true
	b.Bytes += delta
	r.used += delta
	r.workflowObserved = now
	return time.Time{}, nil
}
