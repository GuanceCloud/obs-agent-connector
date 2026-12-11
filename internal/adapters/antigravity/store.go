package antigravity

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxJournalBytes = 512 << 10
	maxRecordBytes  = 32 << 10
	maxMetricBytes  = 4 << 20
	maxStateFiles   = 128
	storeTTL        = 48 * time.Hour
	ingestWait      = 150 * time.Millisecond
	stateTempPrefix = ".tmp-"
)

var (
	errBusy  = errors.New("Antigravity state is busy")
	errSize  = errors.New("Antigravity file exceeds its size limit")
	errFile  = errors.New("Antigravity file is not regular")
	errQueue = errors.New("Antigravity queue entry is invalid")
)

type queuedEvent struct {
	SessionID      string       `json:"session_id"`
	TranscriptPath string       `json:"transcript_path"`
	Event          journalEvent `json:"event"`
	TurnID         string       `json:"turn_id,omitempty"`
	LastAttempt    int64        `json:"last_attempt,omitempty"`
}

type localStore struct {
	root string
}

func (s localStore) ingest(in hookInput, event journalEvent, enqueue bool) (string, error) {
	unlock, err := s.ingestLock()
	if err != nil {
		return "", err
	}
	defer unlock()
	journal := s.journalPath(in.ConversationID)
	body, err := encodeEvent(event)
	if err == nil {
		err = appendJournal(journal, body)
	}
	if !enqueue {
		return "", err
	}
	// The path is needed for detached replay. Keep it in the private queue,
	// never in the journal, process arguments, or diagnostic logs.
	entry := queuedEvent{SessionID: in.ConversationID, TranscriptPath: in.TranscriptPath, Event: event}
	var nonce [16]byte
	if _, randomErr := rand.Read(nonce[:]); randomErr != nil {
		return "", errors.Join(err, randomErr)
	}
	id := "event-" + hex.EncodeToString(nonce[:]) + ".json"
	path := filepath.Join(s.root, "queue", id)
	if queueErr := writeBounded(path, marshalJob(entry)); queueErr != nil {
		return "", errors.Join(err, queueErr)
	}
	return id, err
}

func encodeEvent(event journalEvent) ([]byte, error) {
	body, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	if len(body)+1 > maxRecordBytes {
		event.Content.Fields = nil
		body, err = json.Marshal(event)
	}
	return append(body, '\n'), err
}

func (s localStore) journalPath(sessionID string) string {
	return filepath.Join(s.root, "journal", digest(sessionID)+".jsonl")
}

func appendJournal(path string, body []byte) error {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return writeBounded(path, body)
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return errFile
	case info.Size()+int64(len(body))+1 > maxJournalBytes:
		previous, err := readRegularFile(path, maxJournalBytes)
		if err != nil && !errors.Is(err, errSize) {
			return err
		}
		var tail []byte
		if len(previous) > maxJournalBytes/2 {
			tail = previous[len(previous)-maxJournalBytes/2:]
			if index := bytes.IndexByte(tail, '\n'); index >= 0 {
				tail = tail[index+1:]
			} else {
				tail = nil
			}
		}
		return atomicWrite(path, append(tail, body...))
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	// Separate the next record even if a previous writer was interrupted.
	_, writeErr := file.Write(append([]byte{'\n'}, body...))
	return errors.Join(writeErr, file.Close())
}

func (s localStore) events(sessionID, transcript string) ([]journalEvent, error) {
	body, err := readRegularFile(s.journalPath(sessionID), maxJournalBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	var events []journalEvent
	key := digest(transcript)
	for scanner.Scan() {
		var event journalEvent
		if json.Unmarshal(scanner.Bytes(), &event) == nil && event.At > 0 &&
			(event.Transcript == key || event.Transcript == "" && event.Event != stop) {
			events = append(events, event)
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].At < events[j].At })
	return events, scanner.Err()
}

func (s localStore) jobPath(id string) (string, error) {
	if !isJobFile(id) {
		return "", errQueue
	}
	return filepath.Join(s.root, "queue", id), nil
}

func isJobFile(name string) bool {
	stem, ok := strings.CutPrefix(name, "event-")
	return ok && hexFileName(stem, ".json", 32)
}

func hexFileName(name, suffix string, length int) bool {
	stem, ok := strings.CutSuffix(name, suffix)
	return ok && len(stem) == length && isHex(stem)
}

func isHex(value string) bool {
	return strings.Trim(value, "0123456789abcdef") == ""
}

func (s localStore) job(id string) (queuedEvent, error) {
	path, err := s.jobPath(id)
	if err != nil {
		return queuedEvent{}, err
	}
	body, err := readRegularFile(path, maxRecordBytes+8192)
	if err != nil {
		return queuedEvent{}, err
	}
	var entry queuedEvent
	if json.Unmarshal(body, &entry) != nil || safeIdentity(entry.SessionID) != entry.SessionID || entry.SessionID == "" ||
		!filepath.IsAbs(entry.TranscriptPath) || entry.Event.Transcript != digest(entry.TranscriptPath) ||
		(entry.Event.Event != stop && entry.Event.Event != preInvocation) || entry.Event.At <= 0 ||
		(entry.TurnID != "" && !validTurnID(entry.TurnID)) {
		return queuedEvent{}, errQueue
	}
	return entry, nil
}

func (s localStore) saveJob(id string, entry queuedEvent) error {
	path, err := s.jobPath(id)
	if err != nil {
		return err
	}
	unlock, err := s.ingestLock()
	if err != nil {
		return err
	}
	defer unlock()
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	// Keep the original enqueue time for retention, even when binding a turn
	// or moving an attempted job back in the retry order.
	return atomicWriteAt(path, marshalJob(entry), info.ModTime())
}

func marshalJob(entry queuedEvent) []byte {
	body, _ := json.Marshal(entry)
	if len(body) > maxRecordBytes+8192 {
		entry.Event.Content.Fields = nil
		body, _ = json.Marshal(entry)
	}
	return body
}

func (s localStore) removeJob(id string) error {
	path, err := s.jobPath(id)
	if err != nil {
		return err
	}
	return removeFile(path)
}

type pendingJob struct {
	id string
	queuedEvent
	retryOrder int64
}

// pendingJobs returns valid retained entries in their original enqueue order.
func (s localStore) pendingJobs() []pendingJob {
	files, err := orderedFiles(filepath.Join(s.root, "queue"), ".json")
	if err != nil {
		return nil
	}
	jobs := make([]pendingJob, 0, len(files))
	for _, file := range files {
		if !isJobFile(file.name) || time.Since(file.modified) > storeTTL {
			continue
		}
		job, err := s.job(file.name)
		if err == nil {
			jobs = append(jobs, pendingJob{file.name, job, max(file.modified.UnixNano(), job.LastAttempt)})
		}
	}
	return jobs
}

func (s localStore) prune() error {
	unlock, err := s.ingestLock()
	if err != nil {
		return err
	}
	defer unlock()
	var result error
	for dir, suffix := range map[string]string{"journal": ".jsonl", "queue": ".json", "metrics": ".pb"} {
		result = errors.Join(result, pruneFiles(filepath.Join(s.root, dir), suffix, "", maxStateFiles))
	}
	return result
}

func (s localStore) ingestLock() (func(), error) {
	return takeLock(filepath.Join(s.root, "ingest.lock"), ingestWait)
}

func (s localStore) workLock(key string, wait time.Duration) (func(), error) {
	return takeLock(filepath.Join(s.root, "locks", key[:2]+".lock"), wait)
}

func (s localStore) metricPath(key string) string {
	return filepath.Join(s.root, "metrics", key+".pb")
}

func (s localStore) stageMetrics(key string, body []byte) error {
	if len(body) > maxMetricBytes {
		return errSize
	}
	unlock, err := s.ingestLock()
	if err != nil {
		return err
	}
	defer unlock()
	return writeBounded(s.metricPath(key), body)
}

func writeBounded(path string, body []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := pruneFiles(dir, filepath.Ext(path), filepath.Base(path), maxStateFiles-1); err != nil {
		return err
	}
	return atomicWrite(path, body)
}

type retainedFile struct {
	name     string
	modified time.Time
}

func orderedFiles(dir, suffix string) ([]retainedFile, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files := make([]retainedFile, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), suffix) && !strings.HasPrefix(entry.Name(), stateTempPrefix) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			files = append(files, retainedFile{name: entry.Name(), modified: info.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].modified.Equal(files[j].modified) {
			return files[i].name < files[j].name
		}
		return files[i].modified.Before(files[j].modified)
	})
	return files, nil
}

func pruneFiles(dir, suffix, keep string, limit int) error {
	files, err := orderedFiles(dir, suffix)
	if err != nil {
		return err
	}
	var live []retainedFile
	for _, file := range files {
		if file.name == keep {
			continue
		}
		if strings.HasPrefix(file.name, stateTempPrefix) || time.Since(file.modified) > storeTTL {
			if err := removeFile(filepath.Join(dir, file.name)); err != nil {
				return err
			}
			continue
		}
		live = append(live, file)
	}
	for _, file := range live[:max(0, len(live)-limit)] {
		if err := removeFile(filepath.Join(dir, file.name)); err != nil {
			return err
		}
	}
	return nil
}

func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func atomicWrite(path string, body []byte) error {
	return atomicWriteAt(path, body, time.Time{})
}

func atomicWriteAt(path string, body []byte, modified time.Time) error {
	file, err := os.CreateTemp(filepath.Dir(path), stateTempPrefix)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if !modified.IsZero() {
		if err := os.Chtimes(file.Name(), modified, modified); err != nil {
			return err
		}
	}
	return os.Rename(file.Name(), path)
}

func takeLock(path string, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := tryExclusive(file)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, errBusy) || !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, err
		}
		time.Sleep(min(5*time.Millisecond, time.Until(deadline)))
	}
}

func openRegular(path string, limit int64) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errFile
	}
	file, err := os.OpenFile(path, os.O_RDONLY|readFlags, 0)
	if err != nil {
		return nil, err
	}
	info, err = file.Stat()
	switch {
	case err != nil:
	case !info.Mode().IsRegular():
		err = errFile
	case info.Size() > limit:
		err = errSize
	default:
		return file, nil
	}
	_ = file.Close()
	return nil, err
}

func readRegularFile(path string, limit int64) ([]byte, error) {
	file, err := openRegular(path, limit)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(body)) > limit {
		return nil, errSize
	}
	return body, err
}
