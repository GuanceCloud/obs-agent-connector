package receiver

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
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
	UserInput        bool
}
type identity struct {
	Hash            [32]byte
	Parent, Owner   string
	NormalizedTrace string
	Context         bool
	Closed          bool
	Invocation      bool
	Tool            bool
	CallID          string
	Expires         time.Time
	RecordContext   *native.Record
	ContextBytes    int64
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
	MetricsSampled               bool
}

func recordID(r native.Record) string { return r.TraceID + "/" + r.SpanID }
func encoded(v any) []byte            { b, _ := json.Marshal(v); return b }
func (r *engine) collectExpiredLocked(now time.Time) {
	r.expireInteractionInputsLocked(now)
	for r.expiry.Len() > 0 && !r.expiry[0].At.After(now) {
		item := heap.Pop(&r.expiry).(expiryItem)
		if s, ok := r.seen[item.ID]; ok && !s.Expires.IsZero() && !s.Expires.After(now) {
			delete(r.seen, item.ID)
			r.used -= identityBytes + s.ContextBytes
		}
	}
}
func (r *engine) retireLocked(id, owner string, now time.Time) {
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

// makeRoomLocked reclaims optional interaction inputs before the oldest pending
// native buffers. Stage validation and select enough victims before deleting
// any: a rejected request must not destroy unrelated data. Queued uploads and
// their closed deduplication identities are never eviction candidates.
func (r *engine) makeRoomLocked(bytes int64, identities int, protected map[string]int64) bool {
	fits := func(freed int64, removed int) bool {
		return r.used+bytes-freed <= r.o.MemoryMaxBytes && len(r.seen)+identities-removed <= r.o.MaxIdentities
	}
	if fits(0, 0) {
		return true
	}
	if bytes > r.o.MemoryMaxBytes || identities > r.o.MaxIdentities {
		return false
	}
	cacheVictims, cacheFreed := r.interactionVictimsLocked(bytes)
	if fits(cacheFreed, 0) {
		for _, key := range cacheVictims {
			r.deleteInteractionInputLocked(key)
		}
		return true
	}
	ids := make([]string, 0, len(r.traces))
	for id := range r.traces {
		if _, keep := protected[id]; !keep {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := r.traces[ids[i]].First, r.traces[ids[j]].First
		if !a.Equal(b) {
			return a.Before(b)
		}
		return ids[i] < ids[j]
	})
	freed := cacheFreed
	var removed int
	for i, id := range ids {
		t := r.traces[id]
		freed += t.Bytes + traceBytes
		for key := range t.Records {
			if s, ok := r.seen[key]; ok && !s.Closed {
				freed += identityBytes
				removed++
			}
		}
		if !fits(freed, removed) {
			continue
		}
		for _, key := range cacheVictims {
			r.deleteInteractionInputLocked(key)
		}
		for _, victim := range ids[:i+1] {
			t := r.traces[victim]
			for key := range t.Records {
				if s, ok := r.seen[key]; ok && !s.Closed {
					delete(r.seen, key)
					r.used -= identityBytes
				}
			}
			r.used -= t.Bytes + traceBytes
			r.stats.DroppedSpans.Add(uint64(len(t.Records)))
			r.stats.EvictedSpans.Add(uint64(len(t.Records)))
			r.stats.EvictedTraces.Add(1)
			delete(r.traces, victim)
		}
		r.lastError = "oldest pending native data evicted under capacity pressure"
		return true
	}
	return false
}

func (r *engine) ingest(records []native.Record) (int, int, error) {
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
	}
	for _, sr := range staged {
		added += identityBytes
		added += sr.Bytes
		traceAdded[sr.Record.TraceID] += sr.Bytes
		if _, ok := r.traces[sr.Record.TraceID]; !ok {
			newTraces[sr.Record.TraceID] = true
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
	allLate := len(staged) > 0
	for _, sr := range staged {
		parent := r.seen[sr.Record.TraceID+"/"+sr.Record.ParentSpanID]
		if operation(sr.Record) == "invoke_agent" || parent.NormalizedTrace == "" {
			allLate = false
			break
		}
	}
	// Late operations may append, but a large body from already reported work
	// must not evict a different Session that is still awaiting its producer.
	if allLate && r.used+added-r.interactionBytes > r.o.MemoryMaxBytes {
		return 0, 0, ErrCapacity
	}
	if !r.makeRoomLocked(added, len(staged), traceAdded) {
		return 0, 0, ErrCapacity
	}
	// Commit the entire request to memory only after every admission check.
	for id, sr := range staged {
		r.seen[id] = identity{Hash: hashes[id], Parent: sr.Record.ParentSpanID, Invocation: operation(sr.Record) == "invoke_agent", Tool: operation(sr.Record) == "execute_tool", Context: sr.Record.Name == "vscode.agent_host.session", CallID: clip(nativeString(sr.Record.Attributes["gen_ai.tool.call.id"]), 256)}
		r.used += identityBytes
	}
	for id, sr := range staged {
		t := r.traces[sr.Record.TraceID]
		if t == nil {
			t = &traceBuffer{Records: map[string]memoryRecord{}, First: now, Last: now}
			r.traces[sr.Record.TraceID] = t
			r.used += traceBytes
		}
		t.Records[id] = sr
		t.UserInput = t.UserInput || recordHasUserInput(sr.Record)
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
	if rec.Name == "vscode.agent_host.session" {
		return ""
	}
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
func (r *engine) dropTraceLocked(id, reason string, now time.Time) {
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
func (r *engine) prepareOne() (bool, error) {
	now := r.now()
	r.stateMu.Lock()
	r.collectExpiredLocked(now)
	var trace string
	var revision uint64
	var records []native.Record
	var snapshot map[string]memoryRecord
	var selected *traceBuffer
	var expired bool
	selectedUser := false
	for id, t := range r.traces {
		candidateExpired := !now.Before(t.Last.Add(r.o.IncompleteTTL))
		if t.Due.After(now) && !candidateExpired {
			continue
		}
		user := t.UserInput
		if selected != nil {
			if selectedUser && !user {
				continue
			}
			if user == selectedUser && (t.First.After(selected.First) || t.First.Equal(selected.First) && id >= trace) {
				continue
			}
		}
		trace, selected, revision, expired, selectedUser = id, t, t.Revision, candidateExpired, user
	}
	if selected != nil {
		snapshot = make(map[string]memoryRecord, len(selected.Records))
		records = make([]native.Record, 0, len(selected.Records))
		for id, sr := range selected.Records {
			snapshot[id] = sr
			records = append(records, sr.Record)
		}
	}
	r.stateMu.Unlock()
	if trace == "" {
		return false, nil
	}
	cfg := r.config()
	maxChars := privacy.RawContent
	records, cached := r.withNativeContext(records)
	all := make(map[string]memoryRecord, len(records))
	for _, rec := range records {
		all[recordID(rec)] = memoryRecord{Record: rec}
	}
	turns, err := native.BuildTurns(records, native.Options{Target: cfg.Target, ResourceAttributes: cfg.ResourceAttributes, CaptureContent: cfg.CaptureContent, MaxChars: maxChars})
	if err != nil {
		r.stateMu.Lock()
		if t := r.traces[trace]; t == selected && t.Revision == revision {
			r.dropTraceLocked(trace, "native normalization failed", now)
		}
		r.stateMu.Unlock()
		return true, nil
	}
	if len(turns) == 0 {
		r.stateMu.Lock()
		if t := r.traces[trace]; t == selected && t.Revision == revision {
			if expired {
				r.dropTraceLocked(trace, "incomplete native records expired", now)
			} else {
				t.Due = t.Last.Add(r.o.IncompleteTTL)

			}
		}
		r.stateMu.Unlock()
		return true, nil
	}
	var turn model.Turn
	var rootID string
	var waitingUntil time.Time
	for _, candidate := range turns {
		id := candidate.TraceID + "/" + candidate.RootSpanID
		var pending bool
		for _, sr := range snapshot {
			if invocationOwner(sr.Record, all) == id {
				pending = true
				break
			}
		}
		if !pending {
			continue
		}
		first := snapshot[id].At
		if first.IsZero() {
			first = selected.First
		}
		deadline := first.Add(r.o.AncestryWait)
		if r.decorateEmbeddedTurn(&candidate, expired || !now.Before(deadline)) {
			turn, rootID = candidate, id
			break
		}
		if waitingUntil.IsZero() || deadline.Before(waitingUntil) {
			waitingUntil = deadline
		}
	}
	if rootID == "" {
		r.stateMu.Lock()
		if t := r.traces[trace]; t == selected && t.Revision == revision {
			if expired || (!waitingUntil.IsZero() && !waitingUntil.After(now)) {
				r.dropTraceLocked(trace, "invalid or incomplete native ancestry expired", now)
			} else if waitingUntil.IsZero() {
				t.Due = t.Last.Add(r.o.IncompleteTTL)
			} else {
				t.Due = waitingUntil
			}
		}
		r.stateMu.Unlock()
		return true, nil
	}
	annotateNativeInteraction(&turn, all[rootID].Record)
	inputSource := interactionSource(turn)
	collector := privacy.NewCollector(cfg.Target, cfg.CaptureContent, cfg.MaxChars)
	protectExtraContent(&turn, collector)
	found := native.FilterTurn(collector, &turn)
	markFilteredNotificationInput(&turn, all[rootID].Record)
	markDisabledContent(&turn, collector)
	received := snapshot[rootID].At
	if received.IsZero() {
		received = selected.First
	}
	interactionInput := r.associateInteractionInput(&turn, all[rootID].Record, collector, inputSource, received)
	spans := (semantic.Builder{ScopeName: "obs-agent-connector/copilot", ScopeVersion: buildinfo.Version}).Build(turn)
	stabilizeSpans(spans)
	r.preserveNativeParents(spans, all)
	found.Attach(spans)
	spans = r.unreportedSpans(spans, cached)
	spanIDs := make([]string, 0, len(spans))
	for _, span := range spans {
		spanIDs = append(spanIDs, span.SpanID)
	}
	b := &batch{ID: rootID + "/" + digest(encoded(spanIDs)), Privacy: collector.Revision(), TracePayload: proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans)), MetricsPayload: proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(metrics.Build(spans))), Deadline: now.Add(r.o.BatchTimeout), Next: now}
	owned := []string{}
	var released int64
	for id, sr := range snapshot {
		if invocationOwner(sr.Record, all) == rootID {
			owned = append(owned, id)
			released += sr.Bytes
		}
	}
	b.SourceCount = len(owned)
	b.Bytes = int64(len(b.TracePayload)+len(b.MetricsPayload)) + 256
	contexts, contextBytes := r.nativeContexts(spans, all)
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	t := r.traces[trace]
	if t != selected || t.Revision != revision {
		return true, nil
	}
	for _, id := range owned {
		delete(t.Records, id)
		r.retireLocked(id, rootID, now)
	}
	t.Bytes -= released
	r.used -= released
	t.Revision++
	if len(spans) == 0 || b.SourceCount == 0 || b.Bytes > r.o.TraceMaxBytes || !r.makeRoomLocked(b.Bytes+contextBytes, 0, map[string]int64{trace: 0}) {
		r.stats.DroppedSpans.Add(uint64(len(owned)))
		r.stats.DroppedBatches.Add(1)
		r.lastError = "memory budget prevented normalization; batch dropped"
	} else {
		r.batches[b.ID] = b
		r.used += b.Bytes
		// Cache only real output spans after the batch fits the queue. Raw
		// parents that were filtered or refused cannot anchor later children.
		for _, span := range spans {
			id := trace + "/" + span.SpanID
			if parent, ok := r.seen[id]; ok {
				parent.NormalizedTrace = span.TraceID
				if ctx := contexts[id]; ctx != nil && parent.RecordContext == nil {
					parent.RecordContext = ctx
					parent.ContextBytes = int64(len(encoded(ctx))) + 96
					r.used += parent.ContextBytes
				}
				r.seen[id] = parent
			}
		}
		r.rememberInteractionInputLocked(turn, interactionInput, now)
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
