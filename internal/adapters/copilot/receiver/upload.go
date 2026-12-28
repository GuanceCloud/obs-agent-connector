package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

type uploadError struct {
	status  int
	retry   bool
	after   time.Duration
	message string
	partial bool
}

func (e *uploadError) Error() string { return e.message }

func (r *engine) uploadOne() (bool, error) {
	now := r.now()
	r.stateMu.Lock()
	var current *batch
	for _, b := range r.batches {
		if !b.Deadline.After(now) || !b.Next.After(now) {
			current = b
			break
		}
	}
	if current == nil {
		r.stateMu.Unlock()
		return false, nil
	}
	b := *current
	r.stateMu.Unlock()
	cfg := r.config()
	if !cfg.Enabled {
		return false, nil
	}
	if b.Privacy != privacyKey(cfg) {
		r.stateMu.Lock()
		for i := 0; i < 2; i++ {
			if !current.Done[i] {
				current.Failed[i] = true
			}
		}
		r.finishBatchLocked(current, "privacy settings changed; batch dropped")
		r.stateMu.Unlock()
		return true, nil
	}
	if !b.Deadline.After(now) {
		r.stateMu.Lock()
		for i := 0; i < 2; i++ {
			if !current.Done[i] {
				current.Failed[i] = true
			}
		}
		r.finishBatchLocked(current, "short upload deadline expired; batch dropped")
		r.stateMu.Unlock()
		return true, nil
	}
	next := now
	workflowDeferred := false
	for i, kind := range []string{"traces", "metrics"} {
		if b.Done[i] || b.Failed[i] {
			continue
		}
		cfg = r.config()
		if !cfg.Enabled {
			return false, nil
		}
		if privacyKey(cfg) != b.Privacy {
			r.stateMu.Lock()
			for j := 0; j < 2; j++ {
				if !current.Done[j] {
					current.Failed[j] = true
				}
			}
			r.finishBatchLocked(current, "privacy settings changed; batch dropped")
			r.stateMu.Unlock()
			return true, nil
		}
		remaining := b.Deadline.Sub(r.now())
		if remaining <= 0 {
			break
		}
		payload := b.TracePayload
		if i == 1 {
			ready, err := r.sampleWorkflowMetrics(current)
			if err != nil {
				r.stateMu.Lock()
				current.Failed[i], b.Failed[i] = true, true
				r.lastError = "workflow metric preparation failed; metrics batch dropped"
				r.stateMu.Unlock()
				continue
			}
			if !ready.IsZero() {
				workflowDeferred = true
				if ready.After(next) {
					next = ready
				}
				continue
			}
			payload = current.MetricsPayload
		}
		remaining = b.Deadline.Sub(r.now())
		if remaining <= 0 {
			break
		}
		ctx, cancel := context.WithTimeout(r.ctx, remaining)
		r.stats.UploadAttempts.Add(1)
		err := r.send(ctx, kind, b.ID, payload)
		cancel()
		r.stateMu.Lock()
		current.Attempts[i]++
		b.Attempts[i] = current.Attempts[i]
		if err == nil {
			current.Done[i] = true
			b.Done[i] = true
		} else {
			r.stats.UploadFailures.Add(1)
			var e *uploadError
			retry := !errors.As(err, &e) || e.retry
			if !retry || current.Attempts[i] >= r.o.MaxAttempts {
				current.Failed[i] = true
				b.Failed[i] = true
			} else {
				delay := r.o.RetryDelay * time.Duration(current.Attempts[i])
				if e != nil && e.after > delay {
					delay = e.after
				}
				if at := r.now().Add(delay); at.After(next) {
					next = at
				}
			}
			r.lastError = "upstream upload failed; retry budget is bounded"
		}
		r.stateMu.Unlock()
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if !b.Deadline.After(r.now()) {
		for i := 0; i < 2; i++ {
			if !current.Done[i] {
				current.Failed[i] = true
			}
		}
	}
	if (current.Done[0] || current.Failed[0]) && (current.Done[1] || current.Failed[1]) {
		r.finishBatchLocked(current, "upload retry budget exhausted; batch dropped")
	} else {
		current.Next = next
		if !workflowDeferred && !current.Next.After(r.now()) {
			current.Next = r.now().Add(r.o.RetryDelay)
		}
	}
	return true, nil
}
func (r *engine) finishBatchLocked(b *batch, reason string) {
	if _, ok := r.batches[b.ID]; !ok {
		return
	}
	delete(r.batches, b.ID)
	r.used -= b.Bytes
	if b.Done[0] && b.Done[1] {
		r.stats.CompletedBatches.Add(1)
		r.lastError = ""
		return
	}
	r.stats.DroppedBatches.Add(1)
	if !b.Done[0] {
		r.stats.DroppedTraceBatches.Add(1)
		r.stats.DroppedSpans.Add(uint64(b.SourceCount))
	}
	if !b.Done[1] {
		r.stats.DroppedMetricBatches.Add(1)
	}
	r.lastError = reason
}

func (r *engine) send(ctx context.Context, kind, id string, payload []byte) error {
	cfg := r.config().Transport
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}
	url := cfg.TraceURL
	if kind == "metrics" {
		url = cfg.MetricsURL
	}
	if url == "" {
		path := cfg.TracePath
		if kind == "metrics" {
			path = cfg.MetricsPath
		}
		url = transport.JoinEndpoint(cfg.Endpoint, path)
	}
	if url == "" {
		return &uploadError{status: 400, message: "upload endpoint is empty"}
	}
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	if _, err := w.Write(payload); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(compressed.Bytes()))
	if err != nil {
		return &uploadError{status: 400, message: "invalid upload endpoint"}
	}
	for key, value := range cfg.Headers {
		if strings.TrimSpace(key) != "" && strings.TrimSpace(value) != "" {
			req.Header.Set(key, value)
		}
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("X-Obs-Copilot-Batch", digest([]byte(kind+"/"+id)))
	if req.Header.Get("Authorization") == "" && (cfg.PublicKey != "" || cfg.SecretKey != "") {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey+":"+cfg.SecretKey)))
	}
	response, err := r.client.Do(req)
	if err != nil {
		return &uploadError{retry: true, message: "upload connection failed"}
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
	if readErr != nil || len(body) > 64<<10 {
		return &uploadError{retry: true, message: "upload confirmation could not be read"}
	}
	if response.StatusCode != http.StatusOK {
		retry := response.StatusCode == 429 || response.StatusCode == 502 || response.StatusCode == 503 || response.StatusCode == 504
		return &uploadError{status: response.StatusCode, retry: retry, after: retryAfter(response.Header.Get("Retry-After"), r.now()), message: fmt.Sprintf("upload returned HTTP %d", response.StatusCode)}
	}
	rejected, err := rejectedCount(body, response.Header.Get("Content-Type"))
	if err != nil {
		return &uploadError{status: 200, message: "unrecognized OTLP confirmation; signal dropped"}
	}
	if rejected > 0 {
		return &uploadError{status: 200, partial: true, message: "OTLP partial success rejected data; signal will not be replayed"}
	}
	return nil
}

func retryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, e := strconv.ParseInt(value, 10, 64); e == nil && seconds > 0 && seconds < 86400*30 {
		return time.Duration(seconds) * time.Second
	}
	if at, e := http.ParseTime(value); e == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

func rejectedCount(body []byte, contentType string) (uint64, error) {
	if len(body) == 0 {
		return 0, nil
	}
	if strings.Contains(contentType, "json") || body[0] == '{' {
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil {
			return 0, errors.New("invalid OTLP JSON response")
		}
		if len(fields) == 0 {
			return 0, nil
		}
		var partial json.RawMessage
		for key, value := range fields {
			if key != "partialSuccess" && key != "partial_success" {
				return 0, errors.New("unexpected OTLP JSON response")
			}
			partial = value
		}
		var values map[string]json.RawMessage
		if json.Unmarshal(partial, &values) != nil {
			return 0, errors.New("invalid partial success")
		}
		var rejected uint64
		for key, value := range values {
			if strings.HasPrefix(key, "rejected") {
				n, e := strconv.ParseUint(strings.Trim(string(value), `"`), 10, 64)
				if e != nil {
					return 0, e
				}
				rejected += n
			}
		}
		return rejected, nil
	}
	// Export*ServiceResponse field 1 is a length-delimited partial-success
	// message; its field 1 is the rejected item count for either signal.
	var rejected uint64
	for len(body) > 0 {
		tag, n := binary.Uvarint(body)
		if n <= 0 {
			return 0, errors.New("invalid response tag")
		}
		body = body[n:]
		if tag != 10 {
			return 0, errors.New("unknown OTLP response field")
		}
		size, n := binary.Uvarint(body)
		if n <= 0 || size > uint64(len(body)-n) {
			return 0, errors.New("invalid partial success size")
		}
		part := body[n : n+int(size)]
		body = body[n+int(size):]
		for len(part) > 0 {
			tag, n := binary.Uvarint(part)
			if n <= 0 {
				return 0, errors.New("invalid partial success")
			}
			part = part[n:]
			switch tag {
			case 8:
				v, n := binary.Uvarint(part)
				if n <= 0 {
					return 0, errors.New("invalid rejected count")
				}
				rejected += v
				part = part[n:]
			case 18:
				size, n := binary.Uvarint(part)
				if n <= 0 || size > uint64(len(part)-n) {
					return 0, errors.New("invalid response message")
				}
				part = part[n+int(size):]
			default:
				return 0, errors.New("unknown partial success field")
			}
		}
	}
	return rejected, nil
}
