package receiver

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/buildinfo"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

var (
	ErrCapacity = errors.New("Copilot receiver memory capacity exceeded")
	ErrConflict = errors.New("Copilot native span identity has conflicting content")
)

const identityBytes int64 = 512
const traceBytes int64 = 128

type memoryRecord struct {
	Record native.Record
	At     time.Time
	Bytes  int64
}
type traceBuffer struct {
	Records          map[string]memoryRecord
	Bytes            int64
	Revision         uint64
	First, Last, Due time.Time
}
type identity struct {
	Hash          [32]byte
	Parent, Owner string
	Closed        bool
	Invocation    bool
	Tool          bool
	CallID        string
	Expires       time.Time
}
type expiryItem struct {
	ID string
	At time.Time
}
type expiryQueue []expiryItem

func (q expiryQueue) Len() int           { return len(q) }
func (q expiryQueue) Less(i, j int) bool { return q[i].At.Before(q[j].At) }
func (q expiryQueue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *expiryQueue) Push(v any)        { *q = append(*q, v.(expiryItem)) }
func (q *expiryQueue) Pop() any {
	old := *q
	i := len(old) - 1
	v := old[i]
	old[i] = expiryItem{}
	*q = old[:i]
	return v
}

type batch struct {
	ID, Privacy                  string
	TracePayload, MetricsPayload []byte
	SourceCount                  int
	Bytes                        int64
	Deadline, Next               time.Time
	Attempts                     [2]int
	Done, Failed                 [2]bool
}

func recordID(r native.Record) string { return r.TraceID + "/" + r.SpanID }
func encoded(v any) []byte            { b, _ := json.Marshal(v); return b }
func (r *Receiver) collectExpiredLocked(now time.Time) {
	for r.expiry.Len() > 0 && !r.expiry[0].At.After(now) {
		item := heap.Pop(&r.expiry).(expiryItem)
		if s, ok := r.seen[item.ID]; ok && !s.Expires.IsZero() && !s.Expires.After(now) {
			delete(r.seen, item.ID)
			r.used -= identityBytes
		}
	}
}
func (r *Receiver) retireLocked(id, owner string, now time.Time) {
	s, ok := r.seen[id]
	if !ok {
		return
	}
	s.Closed = true
	s.Owner = owner
	if s.Expires.IsZero() {
		s.Expires = now.Add(r.o.DedupTTL)
		heap.Push(&r.expiry, expiryItem{ID: id, At: s.Expires})
	}
	r.seen[id] = s
}
func (r *Receiver) closedOwnerLocked(rec native.Record) string {
	id := recordID(rec)
	for depth := 0; depth < 128; depth++ {
		s, ok := r.seen[id]
		if !ok {
			return ""
		}
		if s.Closed {
			return s.Owner
		}
		if s.Invocation {
			return ""
		}
		if s.Parent == "" {
			return ""
		}
		id = rec.TraceID + "/" + s.Parent
	}
	return ""
}
func (r *Receiver) ingest(records []native.Record) (int, int, error) {
	now := r.now()
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.ctx.Err() != nil || r.admissionClosed.Load() {
		return 0, 0, ErrProcessorClosed
	}
	r.collectExpiredLocked(now)
	staged := map[string]memoryRecord{}
	hashes := map[string][32]byte{}
	traceAdded := map[string]int64{}
	newTraces := map[string]bool{}
	duplicates := 0
	var added int64
	for _, rec := range records {
		id := recordID(rec)
		body := encoded(rec)
		hash := sha256.Sum256(body)
		if s, ok := r.seen[id]; ok {
			if s.Hash != hash {
				return 0, 0, ErrConflict
			}
			duplicates++
			continue
		}
		if old, ok := hashes[id]; ok {
			if old != hash {
				return 0, 0, ErrConflict
			}
			duplicates++
			continue
		}
		size := int64(len(body)) + 96
		staged[id] = memoryRecord{Record: rec, At: now, Bytes: size}
		hashes[id] = hash
		added += size + identityBytes
		traceAdded[rec.TraceID] += size
		if _, ok := r.traces[rec.TraceID]; !ok {
			newTraces[rec.TraceID] = true
		}
	}
	for trace, n := range traceAdded {
		if t := r.traces[trace]; t != nil {
			n += t.Bytes
		}
		if n > r.o.TraceMaxBytes {
			return 0, 0, ErrCapacity
		}
	}
	added += int64(len(newTraces)) * traceBytes
	if r.used+added > r.o.MemoryMaxBytes || len(r.seen)+len(staged) > r.o.MaxIdentities {
		return 0, 0, ErrCapacity
	}
	// Commit the entire request to memory only after every admission check.
	for id, sr := range staged {
		r.seen[id] = identity{Hash: hashes[id], Parent: sr.Record.ParentSpanID, Invocation: operation(sr.Record) == "invoke_agent", Tool: operation(sr.Record) == "execute_tool", CallID: clip(nativeString(sr.Record.Attributes["gen_ai.tool.call.id"]), 256)}
		r.used += identityBytes
	}
	for id, sr := range staged {
		if owner := r.closedOwnerLocked(sr.Record); owner != "" {
			r.retireLocked(id, owner, now)
			r.stats.DroppedSpans.Add(1)
			r.stats.LateSpans.Add(1)
			continue
		}
		t := r.traces[sr.Record.TraceID]
		if t == nil {
			t = &traceBuffer{Records: map[string]memoryRecord{}, First: now, Last: now}
			r.traces[sr.Record.TraceID] = t
			r.used += traceBytes
		}
		t.Records[id] = sr
		t.Bytes += sr.Bytes
		t.Revision++
		if operation(sr.Record) != "" {
			t.Last = now
		}
		t.Due = now.Add(r.o.SettleDelay)
		r.used += sr.Bytes
	}
	return len(staged), duplicates, nil
}

func operation(rec native.Record) string {
	v, _ := rec.Attributes["gen_ai.operation.name"].(string)
	return v
}
func invocationOwner(rec native.Record, all map[string]memoryRecord) string {
	for depth := 0; depth < 128; depth++ {
		if operation(rec) == "invoke_agent" {
			return recordID(rec)
		}
		parent, ok := all[rec.TraceID+"/"+rec.ParentSpanID]
		if !ok {
			return ""
		}
		rec = parent.Record
	}
	return ""
}
func (r *Receiver) dropTraceLocked(id, reason string, now time.Time) {
	t := r.traces[id]
	if t == nil {
		return
	}
	for id := range t.Records {
		r.retireLocked(id, "", now)
	}
	r.stats.DroppedSpans.Add(uint64(len(t.Records)))
	r.stats.IncompleteSpans.Add(uint64(len(t.Records)))
	r.used -= t.Bytes + traceBytes
	delete(r.traces, id)
	r.lastError = reason
}
func (r *Receiver) prepareOne() (bool, error) {
	now := r.now()
	r.stateMu.Lock()
	r.collectExpiredLocked(now)
	var trace string
	var revision uint64
	var records []native.Record
	var snapshot map[string]memoryRecord
	for id, t := range r.traces {
		if !now.Before(t.Last.Add(r.o.IncompleteTTL)) {
			r.dropTraceLocked(id, "incomplete native records expired", now)
			r.stateMu.Unlock()
			return true, nil
		}
		if t.Due.After(now) {
			continue
		}
		trace = id
		revision = t.Revision
		snapshot = make(map[string]memoryRecord, len(t.Records))
		records = make([]native.Record, 0, len(t.Records))
		for id, sr := range t.Records {
			snapshot[id] = sr
			records = append(records, sr.Record)
		}
		break
	}
	r.stateMu.Unlock()
	if trace == "" {
		return false, nil
	}
	cfg := r.config()
	maxChars := cfg.MaxChars
	if r.embedded {
		maxChars = privacy.RawContent
	}
	turns, err := native.BuildTurns(records, native.Options{ResourceAttributes: cfg.ResourceAttributes, CaptureContent: cfg.CaptureContent, MaxChars: maxChars})
	if err != nil {
		r.stateMu.Lock()
		if t := r.traces[trace]; t != nil && t.Revision == revision {
			r.dropTraceLocked(trace, "native normalization failed", now)
		}
		r.stateMu.Unlock()
		return true, nil
	}
	if len(turns) == 0 {
		r.stateMu.Lock()
		if t := r.traces[trace]; t != nil && t.Revision == revision {
			t.Due = t.Last.Add(r.o.IncompleteTTL)
		}
		r.stateMu.Unlock()
		return true, nil
	}
	turn := turns[0]
	rootID := turn.TraceID + "/" + turn.RootSpanID
	var found privacy.TurnFindings
	if r.embedded {
		r.decorateEmbeddedTurn(&turn)
		collector := privacy.NewCollector("copilot", cfg.CaptureContent, cfg.MaxChars)
		protectExtraContent(&turn, collector)
		found = collector.FilterTurn(&turn)
	}
	spans := (semantic.Builder{ScopeName: "obs-agent-connector/copilot", ScopeVersion: buildinfo.Version}).Build(turn)
	stabilizeSpans(spans)
	found.Attach(spans)
	b := &batch{ID: rootID, Privacy: privacyKey(cfg), TracePayload: proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans)), MetricsPayload: proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(metrics.Build(spans))), Deadline: now.Add(r.o.BatchTimeout), Next: now}
	owned := []string{}
	var released int64
	for id, sr := range snapshot {
		if invocationOwner(sr.Record, snapshot) == rootID {
			owned = append(owned, id)
			released += sr.Bytes
		}
	}
	b.SourceCount = len(owned)
	b.Bytes = int64(len(b.TracePayload)+len(b.MetricsPayload)) + 256
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	t := r.traces[trace]
	if t == nil || t.Revision != revision {
		return true, nil
	}
	for _, id := range owned {
		delete(t.Records, id)
		r.retireLocked(id, rootID, now)
	}
	t.Bytes -= released
	r.used -= released
	t.Revision++
	if r.used+b.Bytes > r.o.MemoryMaxBytes || len(spans) == 0 || b.SourceCount == 0 {
		r.stats.DroppedSpans.Add(uint64(len(owned)))
		r.stats.DroppedBatches.Add(1)
		r.lastError = "memory budget prevented normalization; batch dropped"
	} else {
		r.batches[b.ID] = b
		r.used += b.Bytes
	}
	// Session anchors and plans above an invocation carry context only. Once
	// no unfinished business spans remain, release them with the completed turn.
	business := false
	var first, last time.Time
	for _, sr := range t.Records {
		op := operation(sr.Record)
		if op == "invoke_agent" || op == "chat" || op == "execute_tool" {
			business = true
			if first.IsZero() || sr.At.Before(first) {
				first = sr.At
			}
			if sr.At.After(last) {
				last = sr.At
			}
		}
	}
	if !business {
		for id := range t.Records {
			r.retireLocked(id, "", now)
		}
		r.used -= t.Bytes + traceBytes
		delete(r.traces, trace)
	} else {
		t.First = first
		t.Last = last
		t.Due = now
	}
	return true, nil
}
func stabilizeSpans(spans []model.Span) {
	changed := map[string]string{}
	for i := range spans {
		s := &spans[i]
		old := s.SpanID
		if id, ok := s.Attributes["copilot.native.span_id"].(string); ok && validID(id, 8) {
			s.SpanID = id
		} else if strings.HasPrefix(s.Name, "skill:") {
			sum := sha256.Sum256([]byte(s.TraceID + "/" + s.ParentID + "/" + s.Name))
			s.SpanID = hex.EncodeToString(sum[:8])
		}
		changed[old] = s.SpanID
	}
	for i := range spans {
		s := &spans[i]
		if id := changed[s.ParentID]; id != "" {
			s.ParentID = id
		}
		if id, ok := s.Attributes["triggered_by.llm_span_id"].(string); ok {
			if stable := changed[id]; stable != "" {
				s.Attributes["triggered_by.llm_span_id"] = stable
			}
		}
	}
}
