package antigravity

import (
	"errors"
	"maps"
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

const workWait = 2 * time.Second

func processJob(store localStore, cfg Config, id string, options RunOptions) error {
	_, err := attemptJob(store, cfg, id, workWait, options)
	return err
}

func attemptJob(store localStore, cfg Config, id string, wait time.Duration, options RunOptions) (bool, error) {
	job, err := store.job(id)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		logJob(cfg, job, "job unavailable", err)
		return false, err
	}
	// Serialize workers for a conversation through replay and the core claim.
	// This also prevents two processes from reclaiming the same stale lock.
	unlock, err := store.workLock(digest(job.SessionID), wait)
	if err != nil {
		logJob(cfg, job, "job skipped", err)
		return false, err
	}
	defer unlock()
	// Another worker may have made the first attempt while we waited.
	current, err := store.job(id)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err == nil && current.SessionID != job.SessionID {
		err = errQueue
	}
	if err != nil {
		logJob(cfg, job, "job unavailable", err)
		return false, err
	}
	job = current
	if job.Failures == maxJobFailures {
		// A previous cleanup failed. Do not export this job again.
		return false, discardExhausted(store, cfg, id, job, nil)
	}
	err = exportJob(store, cfg, id, &job, options)
	if errors.Is(err, errBusy) || errors.Is(err, errAwaitIdle) {
		logJob(cfg, job, "job skipped", err)
		return false, err
	}
	if err == nil {
		cleanup := store.removeJob(id)
		if job.TurnID != "" {
			cleanup = errors.Join(cleanup, store.removeMetrics(digest(job.SessionID+"\x00"+job.TurnID)))
		}
		if cleanup != nil {
			logJob(cfg, job, "job cleanup failed", cleanup)
		}
		return true, cleanup
	}

	// Persist a real failure before releasing the conversation lock. An
	// exhausted record can only retry cleanup if deletion is interrupted.
	job.Failures++
	saveErr := store.saveJob(id, job)
	if saveErr != nil {
		logJob(cfg, job, "job state save failed", saveErr)
	}
	if job.Failures == maxJobFailures {
		return true, errors.Join(err, saveErr, discardExhausted(store, cfg, id, job, err))
	}
	if saveErr == nil {
		logJob(cfg, job, "job retry pending", err)
	}
	return true, errors.Join(err, saveErr)
}

func discardExhausted(store localStore, cfg Config, id string, job queuedEvent, cause error) error {
	if err := store.discardJob(id, job); err != nil {
		logJob(cfg, job, "job exhausted", cause)
		logJob(cfg, job, "job cleanup failed", err)
		return err
	}
	logJob(cfg, job, "job discarded", cause)
	return nil
}

func exportJob(store localStore, cfg Config, id string, job *queuedEvent, options RunOptions) error {
	collector := cfg.collector(cfg.MaxChars)
	var turn model.Turn
	if job.TurnID == "" {
		var ok bool
		var err error
		turn, ok, err = waitForTurn(store, *job, collector, options)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		job.TurnID = turn.TurnID
		if err := store.saveJob(id, *job); err != nil {
			return err
		}
	}

	key := digest(job.SessionID + "\x00" + job.TurnID)
	manager := state.Manager{Root: filepath.Join(store.root, "uploads")}
	if err := checkUploadDir(filepath.Join(manager.Root, key)); err != nil {
		return err
	}
	claim, err := manager.Claim(job.SessionID, job.TurnID, key)
	if errors.Is(err, state.ErrAlreadyCompleted) {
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
			if releaseErr := claim.Release(); releaseErr != nil {
				logJob(cfg, *job, "claim cleanup failed", releaseErr)
			}
		}
	}()
	traceDone := claim.SignalWasUploaded("traces")
	metricDone := claim.SignalWasUploaded("metrics")
	identifiers := map[string]any{"session_id_hash": shortHash(job.SessionID), "turn_id_hash": shortHash(job.TurnID)}
	turnFields := maps.Clone(identifiers)
	var traceBody, metricBody []byte
	var spanCount int
	metricCount := -1 // The original count is unavailable when retrying staged metrics.
	if traceDone && !metricDone {
		if err := checkStateFile(store.metricPath(key)); err != nil {
			return err
		}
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
			turn, ok, err = waitForTurn(store, *job, collector, options)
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
		spanCount, metricCount = len(spans), len(derived)
		turnFields["final_status"] = string(turn.FinalStatus)
		if surface, _ := turn.ExtraAttributes["antigravity_surface"].(string); surface != "" {
			turnFields["surface"] = surface
		}
		parsedFields := maps.Clone(turnFields)
		parsedFields["spans"], parsedFields["metrics"] = spanCount, metricCount
		appendLog(cfg, hooklog.ParsedTranscript, parsedFields)
	}

	client := transport.Client{Config: cfg.Transport, HTTPClient: options.HTTPClient}
	if !traceDone {
		if err := upload(cfg, client, claim, identifiers, "traces", traceBody, spanCount); err != nil {
			return err
		}
	}
	if !metricDone {
		if err := upload(cfg, client, claim, identifiers, "metrics", metricBody, metricCount); err != nil {
			return err
		}
	}
	if err := claim.Complete("traces", "metrics"); err != nil {
		return err
	}
	complete = true
	appendLog(cfg, "turn uploaded", turnFields)
	return nil
}

func upload(cfg Config, client transport.Client, claim *state.Claim, identifiers map[string]any, signal string, payload []byte, count int) error {
	result, err := client.Upload(signal, payload)
	fields := maps.Clone(identifiers)
	fields["status"] = result.StatusCode
	if err != nil {
		fields["signal"] = signal
		appendLog(cfg, "signal upload failed", fields)
		return errUpload
	}
	if err := claim.MarkSignalUploaded(signal, map[string]any{"status": result.StatusCode}); err != nil {
		return err
	}
	fields["bytes"] = len(payload)
	if signal == "traces" {
		fields["spans"] = count
		appendLog(cfg, hooklog.UploadedSpans, fields)
		return nil
	}
	if count >= 0 {
		fields["metrics"] = count
	}
	appendLog(cfg, hooklog.UploadedMetrics, fields)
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
