package antigravity

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity/buildinfo"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

var errUpload = errors.New("Antigravity OTLP upload failed")
var errMetricSnapshot = errors.New("Antigravity metrics snapshot is unavailable")

func processJob(store localStore, cfg Config, id string, options RunOptions) error {
	job, err := store.job(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Serialize workers for a conversation through replay and the core claim.
	// This also prevents two processes from reclaiming the same stale lock.
	unlock, err := store.workLock(digest(job.SessionID), 2*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	job, err = store.job(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	collector := cfg.collector(cfg.contentLimit())
	var turn model.Turn
	if job.TurnID == "" {
		var ok bool
		turn, ok, err = waitForTurn(store, job, collector, options)
		if err != nil {
			return err
		}
		if !ok {
			store.removeJob(id)
			return nil
		}
		job.TurnID = turn.TurnID
		if err := store.bindJob(id, job); err != nil {
			return err
		}
	}

	key := digest(job.SessionID + "\x00" + job.TurnID)
	// The OS lock proves that no previous adapter worker owns this claim.
	manager := state.Manager{Root: filepath.Join(cfg.StateDir, "uploads"), StaleAfter: time.Nanosecond}
	claim, err := manager.Claim(job.SessionID, job.TurnID, key)
	if errors.Is(err, state.ErrAlreadyCompleted) {
		store.removeJob(id)
		_ = removeFile(store.metricPath(key))
		return nil
	}
	if err != nil {
		return err
	}
	if claim == nil {
		return errBusy
	}
	complete := false
	defer func() {
		if !complete {
			_ = claim.Release()
		}
	}()
	traceDone := claim.SignalWasUploaded("traces")
	metricDone := claim.SignalWasUploaded("metrics")
	var traceBody, metricBody []byte
	if traceDone && !metricDone {
		metricBody, err = readRegularFile(store.metricPath(key), maxMetricBytes)
		if errors.Is(err, os.ErrNotExist) || (err == nil && len(metricBody) == 0) {
			// An accepted trace fixes the batch. A mutable transcript cannot
			// reconstruct the exact metrics if the retained snapshot is gone.
			return errMetricSnapshot
		}
		if err != nil {
			return err
		}
	}
	if !traceDone {
		if turn.TurnID == "" {
			var ok bool
			turn, ok, err = waitForTurn(store, job, collector, options)
			if err != nil {
				return err
			}
			if !ok || turn.TurnID != job.TurnID {
				return errPending
			}
		}
		turn.Resource = cfg.Resource
		turn.AgentName, _ = cfg.Resource["agent_name"].(string)
		found := collector.FilterTurn(&turn)
		spans := (semantic.Builder{ScopeName: "gtrace-antigravity-collector", ScopeVersion: buildinfo.Version}).Build(turn)
		if len(spans) == 0 {
			return errPending
		}
		stabilizeSpanIDs(spans, key)
		found.Attach(spans)
		for i := range spans {
			attrs := spans[i].Attributes
			if reason, _ := attrs["reason"].(string); attrs["error.type"] != nil && reason != "" {
				attrs["error.message"] = reason
			}
		}

		derived := metrics.Build(spans)
		for i := range derived {
			delete(derived[i].Attributes, "gen_ai.conversation.id")
			delete(derived[i].Attributes, "session_id")
		}
		metricBody = proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(derived))
		// Keep the metrics derived from this exact span batch before sending
		// traces. The worker can retry them when the transcript has changed.
		if err := store.stageMetrics(key, metricBody); err != nil {
			return err
		}
		traceBody = proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans))
		appendLog(cfg, hooklog.ParsedTranscript, map[string]any{"spans": len(spans), "metrics": len(derived)})
	}

	client := transport.Client{Config: cfg.Transport, HTTPClient: options.HTTPClient}
	if !traceDone {
		if err := upload(cfg, client, claim, "traces", hooklog.UploadedSpans, traceBody); err != nil {
			return err
		}
	}
	if !metricDone {
		if err := upload(cfg, client, claim, "metrics", hooklog.UploadedMetrics, metricBody); err != nil {
			return err
		}
	}
	if err := claim.Complete("traces", "metrics"); err != nil {
		return err
	}
	complete = true
	store.removeJob(id)
	_ = removeFile(store.metricPath(key))
	return nil
}

func upload(cfg Config, client transport.Client, claim *state.Claim, signal, message string, payload []byte) error {
	result, err := client.Upload(signal, payload)
	if err != nil {
		appendLog(cfg, "signal upload failed", map[string]any{"signal": signal, "status": result.StatusCode})
		return errUpload
	}
	if err := claim.MarkSignalUploaded(signal, map[string]any{"status": result.StatusCode}); err != nil {
		return err
	}
	appendLog(cfg, message, map[string]any{"status": result.StatusCode})
	return nil
}

func stabilizeSpanIDs(spans []model.Span, key string) {
	traceID := digest("antigravity:trace:" + key)[:32]
	ids := make(map[string]string, len(spans))
	for i, span := range spans {
		ids[span.SpanID] = digest("antigravity:span:" + key + ":" + strconv.Itoa(i))[:16]
	}
	for i := range spans {
		span := &spans[i]
		span.TraceID, span.SpanID = traceID, ids[span.SpanID]
		span.ParentID = ids[span.ParentID]
		if old, ok := span.Attributes["triggered_by.llm_span_id"].(string); ok {
			span.Attributes["triggered_by.llm_span_id"] = ids[old]
		}
	}
}

func validTurnID(value string) bool {
	index, ok := strings.CutPrefix(value, "turn:")
	if !ok {
		return false
	}
	n, err := strconv.ParseUint(index, 10, 31)
	return err == nil && index == strconv.FormatUint(n, 10)
}
