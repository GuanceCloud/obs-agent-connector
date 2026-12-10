package collector

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

const (
	maxLineBytes = 8 << 20
	maxReadBytes = 32 << 20
	anchorSize   = 128
)

func ingest(s *store, cfg config.Config, now time.Time) (bool, error) {
	return ingestWithPolicy(s, cfg, now, nil)
}

type ingestPolicy struct {
	activeOnly bool
	onRecord   func(string)
	onDrop     func()
}

func ingestWithPolicy(s *store, cfg config.Config, now time.Time, policy *ingestPolicy) (bool, error) {
	paths := map[string]string{}
	for index, path := range cfg.NativeFiles {
		source := "cli"
		if policy != nil && policy.activeOnly {
			source = "copilot"
		}
		if index > 0 {
			source = "vscode"
		}
		paths[path] = source
		if policy != nil && policy.activeOnly {
			continue
		}
		// A renamed file can keep receiving writes. Scan siblings by file ID,
		// and prefix-named rotation copies, without ingesting unrelated files.
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		for _, entry := range entries {
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			candidate := filepath.Join(filepath.Dir(path), entry.Name())
			if _, classified := paths[candidate]; classified {
				continue
			}
			f, err := os.Open(candidate)
			if err != nil {
				continue
			}
			id, idErr := fileID(f)
			f.Close()
			if idErr != nil {
				continue
			}
			if c := s.Cursors[id]; c != nil {
				paths[candidate] = c.Source
			} else if strings.HasPrefix(entry.Name(), filepath.Base(path)+".") {
				paths[candidate] = source
			}
		}
	}
	progress := false
	var failures []error
	for path, source := range paths {
		changed, err := ingestFileWithPolicy(s, cfg, path, source, now, policy)
		progress = progress || changed
		if err != nil {
			failures = append(failures, fmt.Errorf("native file %s: %w", filepath.Base(path), err))
		}
	}
	return progress, errors.Join(failures...)
}

func ingestFile(s *store, cfg config.Config, path, source string, now time.Time) (bool, error) {
	return ingestFileWithPolicy(s, cfg, path, source, now, nil)
}

func ingestFileWithPolicy(s *store, cfg config.Config, path, source string, now time.Time, policy *ingestPolicy) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("export path is not a regular file")
	}
	id, err := fileID(f)
	if err != nil {
		return false, err
	}
	c := s.Cursors[id]
	if c == nil {
		c = &cursor{Path: path, Source: source}
		s.Cursors[id] = c
	}
	if c.Source == "" {
		c.Source = source
	}
	source = c.Source
	c.Path = path
	if info.Size() < c.Offset || !matchesAnchor(f, c) {
		c.Offset, c.Anchor, c.AnchorBytes = 0, "", 0
		c.Discarding = false
	}
	if _, err := f.Seek(c.Offset, io.SeekStart); err != nil {
		return false, err
	}
	reader := bufio.NewReaderSize(io.LimitReader(f, maxReadBytes), 64<<10)
	consumed, progress := int64(0), false
	for consumed < maxReadBytes {
		var line []byte
		var readErr error
		if policy == nil {
			line, readErr = readLine(reader)
		} else {
			var size int64
			var dropped, tail bool
			line, size, dropped, tail, readErr = readBestEffortLine(reader, c.Discarding)
			if dropped {
				c.Discarding = tail
				c.Offset += size
				consumed += size
				progress = progress || size > 0
				if policy.onDrop != nil && size > 0 {
					policy.onDrop()
				}
				if tail {
					break
				}
				continue
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		} // Partial trailing line is retried, including its prefix.
		if readErr != nil {
			return progress, readErr
		}
		consumed += int64(len(line))
		if len(bytes.TrimSpace(line)) == 0 {
			c.Offset += int64(len(line))
			continue
		}
		record, parseErr := native.DecodeLine(line)
		if parseErr != nil {
			// A complete malformed line is irrecoverable. Retain its identity and
			// offset in diagnostics, never its possibly sensitive body.
			_ = hooklog.Append(cfg.LogFile, "invalid Copilot native record", map[string]any{"file": filepath.Base(path), "offset": c.Offset})
		} else if record != nil {
			key := recordKey(*record)
			if !s.Seen[key] {
				sanitizeRecord(record, cfg)
				if record.Attributes == nil {
					record.Attributes = map[string]any{}
				}
				record.Attributes["copilot.entrypoint"] = source
				s.Records[key] = storedRecord{Record: *record, SeenAt: now.UnixNano()}
				s.Seen[key] = true
				if policy != nil && policy.onRecord != nil {
					policy.onRecord(key)
				}
				progress = true
			}
		}
		c.Offset += int64(len(line))
	}
	c.AnchorBytes = int(min(int64(anchorSize), c.Offset))
	if c.AnchorBytes > 0 {
		buf := make([]byte, c.AnchorBytes)
		if _, err := f.ReadAt(buf, c.Offset-int64(c.AnchorBytes)); err != nil {
			return progress, err
		}
		sum := sha256.Sum256(buf)
		c.Anchor = hex.EncodeToString(sum[:])
	}
	return progress, nil
}

func readLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(line)+len(part) > maxLineBytes {
			return nil, errors.New("native record exceeds 8 MiB; cursor was not advanced")
		}
		line = append(line, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

func matchesAnchor(f *os.File, c *cursor) bool {
	if c.Offset == 0 || c.AnchorBytes == 0 {
		return true
	}
	if c.AnchorBytes < 0 || int64(c.AnchorBytes) > c.Offset || c.AnchorBytes > anchorSize {
		return false
	}
	buf := make([]byte, c.AnchorBytes)
	if _, err := f.ReadAt(buf, c.Offset-int64(c.AnchorBytes)); err != nil {
		return false
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]) == c.Anchor
}

func recordKey(record native.Record) string { return record.TraceID + "/" + record.SpanID }

func sanitizeRecord(record *native.Record, cfg config.Config) {
	for key, value := range record.Attributes {
		if !recordAttribute(key) || contentAttribute(key) && cfg.CaptureContent == "none" {
			delete(record.Attributes, key)
			continue
		}
		// Attribute names containing `tokens` describe usage, not credentials.
		// Sanitize each value so numeric usage remains intact while nested
		// authorization/password keys in tool payloads are still redacted.
		record.Attributes[key] = sanitizeValue(value, cfg.MaxChars)
	}
	for key, value := range record.Resource {
		if key != "service.name" && key != "service.namespace" && key != "service.version" {
			delete(record.Resource, key)
			continue
		}
		record.Resource[key] = privacy.Sanitize(value, cfg.MaxChars)
	}
	record.Scope.Attributes = nil
	if cfg.CaptureContent == "none" {
		record.Status.Message = ""
	} else {
		record.Status.Message = privacy.Text(record.Status.Message, cfg.MaxChars)
	}
	for index := range record.Events {
		for key, value := range record.Events[index].Attributes {
			switch key {
			case "abort_reason", "github.copilot.abort_reason", "exception.type", "github.copilot.error_type", "github.copilot.skill.name", "github.copilot.skill.plugin_version", "github.copilot.skill.plugin_name":
			case "exception.message", "github.copilot.message", "github.copilot.skill.path":
				if cfg.CaptureContent == "none" {
					delete(record.Events[index].Attributes, key)
					continue
				}
			default:
				delete(record.Events[index].Attributes, key)
				continue
			}
			record.Events[index].Attributes[key] = sanitizeValue(value, cfg.MaxChars)
		}
	}
}

func sanitizeValue(value any, maxChars int) any {
	if text, ok := value.(string); ok {
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var parsed any
			if json.Unmarshal([]byte(trimmed), &parsed) == nil {
				value = parsed
			}
		}
	}
	return privacy.Sanitize(value, maxChars)
}

func sanitizeSpans(spans []model.Span, cfg config.Config) {
	for index := range spans {
		span := &spans[index]
		// A pending batch can have been created by an older connector. Apply
		// the current shared root policy on replay as well as on fresh builds.
		if span.Name == "invoke_agent" {
			semantic.RemoveRootUsageAttrs(span.Attributes)
		}
		for key, value := range span.Attributes {
			if key == "gtrace.usage" {
				continue
			}
			content := contentAttribute(key) || key == "input_preview" || key == "output_preview" || key == "tool_command" || key == "reason" || key == "skill.path" || key == "gen_ai.skill.path" || key == "skill.description" || key == "gen_ai.skill.description" || key == "gtrace.observation.input" || key == "gtrace.observation.output"
			if content && cfg.CaptureContent == "none" {
				delete(span.Attributes, key)
				continue
			}
			if content {
				span.Attributes[key] = sanitizeValue(value, cfg.MaxChars)
			} else {
				span.Attributes[key] = privacy.Sanitize(value, cfg.MaxChars)
			}
		}
		if cfg.CaptureContent == "none" {
			span.Status.Message = ""
		} else {
			span.Status.Message = privacy.Text(span.Status.Message, cfg.MaxChars)
		}
	}
}

func contentAttribute(key string) bool {
	switch key {
	case "gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.tool.call.arguments", "gen_ai.tool.call.result":
		return true
	}
	return false
}

func recordAttribute(key string) bool {
	if strings.HasPrefix(key, "gen_ai.usage.") {
		return true
	}
	if contentAttribute(key) {
		return true
	}
	switch key {
	case "gen_ai.operation.name", "gen_ai.conversation.id", "gen_ai.agent.id", "gen_ai.agent.name", "gen_ai.agent.version", "gen_ai.provider.name", "gen_ai.request.model", "gen_ai.response.model", "gen_ai.response.id", "gen_ai.response.finish_reasons", "gen_ai.response.time_to_first_chunk", "gen_ai.tool.name", "gen_ai.tool.call.id", "error.type", "github.copilot.agent.type", "github.copilot.turn_id", "github.copilot.turn_count", "github.copilot.interaction_id", "github.copilot.request.type", "copilot.request.type", "copilot.stop_reason", "copilot.entrypoint":
		return true
	}
	return false
}
