package receiver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

var ErrProcessorClosed = errors.New("Copilot processor is closed or disabled")

// Processor embeds Copilot normalization in the shared ingress process. It
// neither listens on a socket nor reads native export files or session logs.
// Configuration is loaded at construction; lifecycle reconciliation replaces a
// processor when configuration changes. No files are polled while idle.
type Processor struct {
	engine                               *engine
	closing                              atomic.Bool
	done                                 chan struct{}
	ignoredMetrics, ignoredLogs, wakeups atomic.Uint64
}

type ProcessorStats struct {
	AcceptedSpans    uint64 `json:"accepted_spans"`
	DuplicateSpans   uint64 `json:"duplicate_spans"`
	FilteredSpans    uint64 `json:"filtered_spans"`
	IgnoredMetrics   uint64 `json:"ignored_native_metrics_requests"`
	IgnoredLogs      uint64 `json:"ignored_native_logs_requests"`
	UploadAttempts   uint64 `json:"upload_attempts"`
	UploadFailures   uint64 `json:"upload_failures"`
	CompletedBatches uint64 `json:"completed_batches"`
	DroppedBatches   uint64 `json:"dropped_batches"`
	LateSpans        uint64 `json:"late_spans"`
	Wakeups          uint64 `json:"worker_wakeups"`
	MemoryBytes      int64  `json:"memory_bytes"`
	NativeTraces     int    `json:"native_traces"`
	PendingBatches   int    `json:"pending_batches"`
	Identities       int    `json:"identities"`
}

func NewProcessor(targetName, configFile string) (*Processor, error) {
	if !target.Valid(targetName) {
		return nil, errors.New("unsupported Copilot processor target")
	}
	file, err := os.Open(configFile)
	if err != nil {
		return nil, errors.New("cannot read Copilot processor configuration")
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return nil, errors.New("cannot read Copilot processor configuration")
	}
	if len(body) > 1<<20 {
		return nil, errors.New("Copilot processor configuration exceeds 1 MiB")
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil || object == nil {
		return nil, errors.New("invalid Copilot processor configuration")
	}
	cfg := config.Resolve(config.ResolveOptions{Target: targetName, ConfigFile: configFile, ConfigJSON: body, Env: map[string]string{}})
	if !cfg.Enabled {
		return nil, ErrProcessorClosed
	}
	if !processorUploadURLsValid(cfg) {
		return nil, errors.New("Copilot processor requires valid HTTP or HTTPS trace and metrics upload endpoints without URL credentials")
	}
	return newProcessor(processorOptions{Config: cfg}, true), nil
}

func processorUploadURLsValid(cfg config.Config) bool {
	valid := func(value string) bool {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return false
		}
		if port := u.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return false
			}
		}
		return true
	}
	for _, value := range []string{cfg.Transport.Endpoint, cfg.Transport.TraceURL, cfg.Transport.MetricsURL} {
		if value != "" && !valid(value) {
			return false
		}
	}
	traceURL, metricsURL := cfg.Transport.TraceURL, cfg.Transport.MetricsURL
	if traceURL == "" {
		traceURL = transport.JoinEndpoint(cfg.Transport.Endpoint, cfg.Transport.TracePath)
	}
	if metricsURL == "" {
		metricsURL = transport.JoinEndpoint(cfg.Transport.Endpoint, cfg.Transport.MetricsPath)
	}
	return valid(traceURL) && valid(metricsURL)
}

func newProcessor(o processorOptions, start bool) *Processor {
	if !target.Valid(o.Config.Target) {
		o.Config.Enabled = false
	}
	if o.MemoryMaxBytes <= 0 {
		o.MemoryMaxBytes = 16 << 20
	}
	if o.TraceMaxBytes <= 0 {
		o.TraceMaxBytes = 8 << 20
	}
	if o.RequestMaxBytes <= 0 {
		o.RequestMaxBytes = 4 << 20
	}
	if o.MaxIdentities <= 0 {
		o.MaxIdentities = 10000
	}
	if o.MaxAttempts <= 0 || o.MaxAttempts > 3 {
		o.MaxAttempts = 3
	}
	if o.IncompleteTTL <= 0 {
		o.IncompleteTTL = 10 * time.Minute
	}
	if o.DedupTTL <= 0 {
		o.DedupTTL = 5 * time.Minute
	}
	if o.BatchTimeout <= 0 {
		o.BatchTimeout = 30 * time.Second
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = time.Second
	}
	if o.SettleDelay == 0 {
		o.SettleDelay = time.Second
	}
	if o.SettleDelay < 0 {
		o.SettleDelay = 0
	}
	if o.Config.MaxChars <= 0 {
		o.Config.MaxChars = config.DefaultMaxChars
	}
	if o.Config.CaptureContent == "" {
		o.Config.CaptureContent = "preview"
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &engine{o: o, cfg: o.Config, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), traces: map[string]*traceBuffer{}, seen: map[string]identity{}, batches: map[string]*batch{}}
	r.client = o.HTTPClient
	if r.client == nil {
		ownedTransport := &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 2, MaxIdleConnsPerHost: 2, MaxConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 10 * time.Second, ForceAttemptHTTP2: true}
		r.client = &http.Client{Transport: ownedTransport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	p := &Processor{engine: r, done: make(chan struct{})}
	if start {
		go p.work()
	}
	return p
}

// Process acknowledges bounded memory admission, not backend delivery. Native
// metrics and logs are deliberately consumed and counted, never represented as
// GTrace uploads: the four GTrace metrics derive only from normalized spans.
func (p *Processor) Process(ctx context.Context, signal, contentType string, body []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.closing.Load() || !p.engine.config().Enabled {
		return ErrProcessorClosed
	}
	if int64(len(body)) > p.engine.o.RequestMaxBytes {
		return ErrCapacity
	}
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil || (media != "application/json" && media != "application/x-protobuf") {
		return errors.New("Copilot processor requires OTLP JSON or Protobuf")
	}
	if signal == "metrics" || signal == "logs" {
		if err := validateIgnoredSignal(signal, media, body); err != nil {
			return err
		}
		if p.closing.Load() {
			return ErrProcessorClosed
		}
		if signal == "metrics" {
			p.ignoredMetrics.Add(1)
		} else {
			p.ignoredLogs.Add(1)
		}
		return nil
	}
	if signal != "traces" {
		return errors.New("unsupported Copilot telemetry signal")
	}
	cfg := p.engine.config()
	cfg.MaxChars = privacy.RawContent
	records, filtered, err := decodeProcessorRecords(media, body, cfg)
	if err != nil {
		return err
	}
	collector := privacy.NewCollector(cfg.Target, cfg.CaptureContent, p.engine.cfg.MaxChars)
	for i := range records {
		suppressDisabledCategories(records[i].Attributes, collector)
	}
	// ingest rechecks shutdown under its state mutex before committing the
	// entire request. Decode may finish after Close has stopped admission.
	accepted, duplicates, err := p.engine.ingest(records)
	if err != nil {
		return err
	}
	p.engine.stats.AcceptedRequests.Add(1)
	p.engine.stats.AcceptedSpans.Add(uint64(accepted))
	p.engine.stats.FilteredSpans.Add(uint64(filtered))
	p.engine.stats.Duplicates.Add(uint64(duplicates))
	if accepted > 0 {
		p.engine.notify()
	}
	return nil
}

// Available lets the shared ingress report an unavailable consumer after a
// worker failure or shutdown, without polling files or recreating it on demand.
func (p *Processor) Available() bool {
	return p != nil && p.engine != nil && !p.closing.Load() && p.engine.ctx.Err() == nil && p.engine.cfg.Enabled
}

func (p *Processor) Stats() ProcessorStats {
	r := p.engine
	out := ProcessorStats{AcceptedSpans: r.stats.AcceptedSpans.Load(), DuplicateSpans: r.stats.Duplicates.Load(), FilteredSpans: r.stats.FilteredSpans.Load(), IgnoredMetrics: p.ignoredMetrics.Load(), IgnoredLogs: p.ignoredLogs.Load(), UploadAttempts: r.stats.UploadAttempts.Load(), UploadFailures: r.stats.UploadFailures.Load(), CompletedBatches: r.stats.CompletedBatches.Load(), DroppedBatches: r.stats.DroppedBatches.Load(), LateSpans: r.stats.LateSpans.Load(), Wakeups: p.wakeups.Load()}
	select {
	case <-p.done:
		return out
	default:
	}
	r.stateMu.Lock()
	out.MemoryBytes = r.used
	out.NativeTraces = len(r.traces)
	out.PendingBatches = len(r.batches)
	out.Identities = len(r.seen)
	r.stateMu.Unlock()
	return out
}

func (p *Processor) work() {
	r := p.engine
	defer func() {
		// A product worker must never terminate the shared ingress process.
		// On panic, discard this bounded engine with its owner instead of
		// touching a mutex that the interrupted normalization may hold.
		failed := recover() != nil
		p.closing.Store(true)
		r.admissionClosed.Store(true)
		r.cancel()
		if !failed {
			r.stateMu.Lock()
			r.traces, r.batches, r.seen, r.expiry = nil, nil, nil, nil
			r.used = 0
			r.stateMu.Unlock()
		}
		close(p.done)
	}()
	defer r.client.CloseIdleConnections()
	drainPrepared := false
	for {
		select {
		case <-r.ctx.Done():
			return
		default:
		}
		p.wakeups.Add(1)
		draining := p.closing.Load()
		if draining && !drainPrepared {
			r.stateMu.Lock()
			for _, t := range r.traces {
				t.Due = r.now()
			}
			r.stateMu.Unlock()
			// Apply the settle override once. An attempted incomplete trace
			// must keep its future Due while later iterations drain the rest.
			drainPrepared = true
		}
		budgetExhausted := true
		for i := 0; i < 32; i++ {
			r.processMu.Lock()
			a, _ := r.prepareOne()
			b, _ := r.uploadOne()
			r.processMu.Unlock()
			if !a && !b {
				budgetExhausted = false
				break
			}
		}
		if !draining && p.closing.Load() {
			// Close can arrive after this iteration's settle check. Revisit
			// complete traces with their Due advanced before dropping leftovers.
			continue
		}
		r.stateMu.Lock()
		if draining {
			if budgetExhausted {
				r.stateMu.Unlock()
				continue
			}
			for id := range r.traces {
				r.dropTraceLocked(id, "shutdown omitted incomplete native spans", r.now())
			}
			if len(r.batches) == 0 {
				r.stateMu.Unlock()
				r.cancel()
				return
			}
		}
		delay, pending := p.nextWorkLocked()
		r.stateMu.Unlock()
		if !pending {
			select {
			case <-r.ctx.Done():
				return
			case <-r.wake:
				continue
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return
		case <-r.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (p *Processor) nextWorkLocked() (time.Duration, bool) {
	r := p.engine
	now := r.now()
	r.collectExpiredLocked(now)
	var due time.Time
	consider := func(v time.Time) {
		if !v.IsZero() && (due.IsZero() || v.Before(due)) {
			due = v
		}
	}
	for _, t := range r.traces {
		consider(t.Due)
		consider(t.Last.Add(r.o.IncompleteTTL))
	}
	for _, b := range r.batches {
		consider(b.Next)
		consider(b.Deadline)
	}
	if len(r.expiry) > 0 {
		consider(r.expiry[0].At)
	}
	if due.IsZero() {
		return 0, false
	}
	delay := due.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	return delay, true
}

// Close flushes complete batches within the caller's deadline, then releases
// all memory. Incomplete turns are dropped rather than inferred as successful.
func (p *Processor) Close(ctx context.Context) error {
	defer p.engine.client.CloseIdleConnections()
	p.engine.admissionClosed.Store(true)
	p.closing.Store(true)
	p.engine.notify()
	var err error
	select {
	case <-p.done:
	case <-ctx.Done():
		p.engine.cancel()
		err = ctx.Err()
	}
	// The worker owns cleanup. On timeout it may still be returning from a
	// cancelled HTTP request; never clear maps while that code is active.
	return err
}

func nativeString(v any) string { s, _ := v.(string); return s }

// The native exporter can reuse a trace across user turns. Preserve native
// causal ancestry, but give each top-level invocation its own stable GTrace ID.
func (r *engine) decorateEmbeddedTurn(turn *model.Turn) {
	source := turn.TraceID
	rootKey := source + "/" + turn.RootSpanID
	r.stateMu.Lock()
	root := r.seen[rootKey]
	top := rootKey
	cursor := root.Parent
	visited := map[string]bool{rootKey: true}
	for depth := 0; cursor != "" && depth < 128; depth++ {
		id := source + "/" + cursor
		if visited[id] {
			break
		}
		visited[id] = true
		parent, ok := r.seen[id]
		if !ok {
			break
		}
		if parent.Invocation {
			top = id
		}
		cursor = parent.Parent
	}
	if parent, ok := r.seen[source+"/"+root.Parent]; ok && parent.Tool {
		turn.ParentSpanID = root.Parent
		turn.ParentToolCallID = parent.CallID
	}
	r.stateMu.Unlock()
	sum := sha256.Sum256([]byte(r.cfg.Target + "/invocation/" + top))
	turn.TraceID = hex.EncodeToString(sum[:16])
	turn.ExtraAttributes["copilot.native.trace_id"] = source
}

func suppressDisabledCategories(attrs map[string]any, c privacy.Collector) {
	for key, category := range map[string]privacy.Category{"gen_ai.input.messages": privacy.UserInput, "gen_ai.output.messages": privacy.AssistantOutput, "gen_ai.tool.call.arguments": privacy.ToolArguments, "gen_ai.tool.call.result": privacy.ToolResults, "gen_ai.system_instructions": privacy.SystemInstructions, "gen_ai.tool.definitions": privacy.ToolArguments, "gen_ai.request.stop_sequences": privacy.SystemInstructions} {
		if !c.Policy.Allows(c.Mode, category) {
			delete(attrs, key)
		}
	}
}

func protectExtraContent(turn *model.Turn, c privacy.Collector) {
	protect := func(attrs map[string]any, annotate *func(*model.Span)) {
		var findings []privacy.Finding
		for key, category := range map[string]privacy.Category{"gen_ai.system_instructions": privacy.SystemInstructions, "gen_ai.tool.definitions": privacy.ToolArguments, "gen_ai.request.stop_sequences": privacy.SystemInstructions} {
			value, exists := attrs[key]
			if !exists {
				continue
			}
			safe, found := c.Policy.Apply(c.Mode, category, key, value, c.MaxChars)
			if safe == nil {
				delete(attrs, key)
			} else {
				attrs[key] = safe
			}
			findings = append(findings, found...)
		}
		if len(findings) > 0 {
			previous := *annotate
			*annotate = func(s *model.Span) {
				if previous != nil {
					previous(s)
				}
				privacy.AttachFindings(s, findings)
			}
		}
	}
	protect(turn.ExtraAttributes, &turn.AnnotateSpan)
	for i := range turn.LLMCalls {
		protect(turn.LLMCalls[i].ExtraAttributes, &turn.LLMCalls[i].AnnotateSpan)
	}
}
