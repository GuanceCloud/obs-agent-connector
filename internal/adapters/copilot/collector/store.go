package collector

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

const maxStateBytes = 64 << 20

type cursor struct {
	Source      string `json:"source,omitempty"`
	Path        string `json:"path"`
	Offset      int64  `json:"offset"`
	Anchor      string `json:"anchor,omitempty"`
	AnchorBytes int    `json:"anchor_bytes,omitempty"`
	Discarding  bool   `json:"discarding,omitempty"`
}

type storedRecord struct {
	Record native.Record `json:"record"`
	SeenAt int64         `json:"seen_at"`
}

type batch struct {
	Spans           []model.Span   `json:"spans"`
	Metrics         []model.Metric `json:"metrics"`
	TracesUploaded  bool           `json:"traces_uploaded,omitempty"`
	MetricsUploaded bool           `json:"metrics_uploaded,omitempty"`
	RetryAt         int64          `json:"retry_at,omitempty"`
}

// One atomic, synced snapshot commits both the durable outbox and file
// cursors. A crash can expose the previous snapshot or the next one, never a
// cursor pointing past records that are absent from the durable state.
type store struct {
	Version   int                     `json:"version"`
	Cursors   map[string]*cursor      `json:"cursors"`
	Records   map[string]storedRecord `json:"records"`
	Seen      map[string]bool         `json:"seen"`
	Completed map[string]bool         `json:"completed"`
	Outbox    map[string]*batch       `json:"outbox"`
	Hints     map[string]string       `json:"terminal_hints"`
}

func loadStore(path string) (*store, error) {
	s := &store{Version: 1, Cursors: map[string]*cursor{}, Records: map[string]storedRecord{}, Seen: map[string]bool{}, Completed: map[string]bool{}, Outbox: map[string]*batch{}, Hints: map[string]string{}}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxStateBytes {
		return nil, errors.New("Copilot collector state exceeds 64 MiB; cursors were not advanced")
	}
	if err := json.NewDecoder(io.LimitReader(f, maxStateBytes+1)).Decode(s); err != nil {
		return nil, fmt.Errorf("read Copilot collector state: %w", err)
	}
	if s.Version != 1 || s.Cursors == nil || s.Records == nil || s.Seen == nil || s.Completed == nil || s.Outbox == nil || s.Hints == nil {
		return nil, errors.New("invalid Copilot collector state")
	}
	return s, nil
}

func saveStore(path string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(body) > maxStateBytes {
		return errors.New("Copilot collector state exceeds 64 MiB; cursors were not advanced")
	}
	return atomicWrite(path, body)
}

func atomicWrite(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".copilot-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(body); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	// Directory syncing is supported on Unix; Windows may return an unsupported
	// operation. File contents have already been flushed on both platforms.
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

type Wake struct {
	Event      string `json:"event"`
	TraceID    string `json:"trace_id,omitempty"`
	SpanID     string `json:"span_id,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Timestamp  int64  `json:"timestamp"`
}

// Wake records deliberately exclude prompt, transcript contents and tokens.
func RecordWake(stateDir string, wake Wake) error {
	dir := filepath.Join(stateDir, "wake")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".wake-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if wake.Timestamp == 0 {
		wake.Timestamp = time.Now().UnixNano()
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if err := json.NewEncoder(f).Encode(wake); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, tmp+".json")
}
