package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func bestEffortTestOptions(t *testing.T) (Options, *bestEffortState) {
	t.Helper()
	o := Options{Config: collectorTestConfig(t), SettleDelay: -1, RetryDelay: -1}
	s, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	return o, s
}

func appendBestEffortTurn(t *testing.T, path, root, child, output string) {
	t.Helper()
	appendTest(t, path, nativeTestLine(child, root, "chat", output))
	appendTest(t, path, nativeTestLine(root, "", "invoke_agent", output))
}

func TestBestEffortUploadsAndCheckpointContainsNoPayload(t *testing.T) {
	o, state := bestEffortTestOptions(t)
	appendBestEffortTurn(t, o.Config.NativeFiles[0], "bbbbbbbbbbbbbbbb", "cccccccccccccccc", "synthetic-private-output")
	traces, points := 0, 0
	o.HTTPClient = localClient(t, &traces, &points)
	if _, err := state.process(o); err != nil {
		t.Fatal(err)
	}
	if traces != 1 || points != 1 {
		t.Fatalf("uploads = %d/%d", traces, points)
	}
	body, err := os.ReadFile(filepath.Join(o.Config.StateDir, bestEffortCheckpointName))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"synthetic-private-output", "synthetic-session", "outbox", "records", "spans", "metrics", "uploaded"} {
		if bytes.Contains(body, []byte(forbidden)) {
			t.Fatalf("checkpoint retained %q", forbidden)
		}
	}
	if _, err := os.Stat(filepath.Join(o.Config.StateDir, "collector.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("best-effort worker wrote the legacy durable outbox")
	}
	restarted, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.process(o); err != nil || traces != 1 || points != 1 {
		t.Fatalf("restart replayed consumed telemetry: %d/%d, %v", traces, points, err)
	}
}

func TestBestEffortSignalRetryIsFiniteAndNeverResendsAcceptedTrace(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		t.Run(fmt.Sprint(recovers), func(t *testing.T) {
			o, state := bestEffortTestOptions(t)
			appendBestEffortTurn(t, o.Config.NativeFiles[0], "bbbbbbbbbbbbbbbb", "cccccccccccccccc", "done")
			traces, points := 0, 0
			o.HTTPClient = &http.Client{Transport: localReceiver(func(r *http.Request) (*http.Response, error) {
				code := 200
				if strings.HasSuffix(r.URL.Path, "/traces") {
					traces++
				} else {
					points++
					if !recovers || points == 1 {
						code = 503
					}
				}
				return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			for pass := 0; pass < 5; pass++ {
				_, _ = state.process(o)
			}
			wantMetrics := bestEffortAttempts
			if recovers {
				wantMetrics = 2
			}
			if traces != 1 || points != wantMetrics || len(state.store.Outbox) != 0 {
				t.Fatalf("retries traces=%d metrics=%d pending=%d", traces, points, len(state.store.Outbox))
			}
			if !recovers && state.dropped == 0 {
				t.Fatal("exhausted telemetry was not counted as dropped")
			}
		})
	}
}

func TestBestEffortExitDoesNotReplayFailedUpload(t *testing.T) {
	o, state := bestEffortTestOptions(t)
	appendBestEffortTurn(t, o.Config.NativeFiles[0], "bbbbbbbbbbbbbbbb", "cccccccccccccccc", "private-pending-output")
	attempts := 0
	o.HTTPClient = &http.Client{Transport: localReceiver(func(r *http.Request) (*http.Response, error) {
		attempts++
		return nil, errors.New("simulated offline")
	})}
	if _, err := state.process(o); err == nil || len(state.store.Outbox) != 1 {
		t.Fatal("failure did not remain in worker memory")
	}
	restarted, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	if len(restarted.store.Outbox) != 0 || len(restarted.store.Records) != 0 {
		t.Fatal("restart restored pending payload")
	}
	if _, err := restarted.process(o); err != nil || attempts != 1 {
		t.Fatalf("failed payload was replayed: attempts=%d err=%v", attempts, err)
	}
}

func TestBestEffortLegacyMigrationReadsOnlyCursors(t *testing.T) {
	o, _ := bestEffortTestOptions(t)
	legacy := reviewStore(nil, o.now())
	legacy.Cursors["source-id"] = &cursor{Path: o.Config.NativeFiles[0], Offset: 128}
	legacy.Outbox["old-turn"] = &batch{}
	if err := saveStore(filepath.Join(o.Config.StateDir, "collector.json"), legacy); err != nil {
		t.Fatal(err)
	}
	state, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.store.Cursors) != 1 || len(state.store.Outbox) != 0 || len(state.store.Records) != 0 {
		t.Fatal("legacy migration restored more than cursors")
	}
	if err := os.WriteFile(filepath.Join(o.Config.StateDir, "collector.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err = loadBestEffort(o.Config.StateDir, o.now())
	if err != nil || !state.reset || state.store.Cursors == nil {
		t.Fatalf("corrupt legacy state did not prepare a safe reset: %v", err)
	}
}

func TestBestEffortCorruptCheckpointResumesFutureDataWithoutReplay(t *testing.T) {
	o, _ := bestEffortTestOptions(t)
	appendBestEffortTurn(t, o.Config.NativeFiles[0], "bbbbbbbbbbbbbbbb", "cccccccccccccccc", "old data")
	if err := os.MkdirAll(o.Config.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.Config.StateDir, bestEffortCheckpointName), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	traces, points := 0, 0
	o.HTTPClient = localClient(t, &traces, &points)
	if _, err := state.process(o); err != nil || traces != 0 || points != 0 {
		t.Fatalf("corrupt checkpoint replayed old data: %d/%d, %v", traces, points, err)
	}
	appendBestEffortTurn(t, o.Config.NativeFiles[0], "eeeeeeeeeeeeeeee", "ffffffffffffffff", "new data")
	if _, err := state.process(o); err != nil || traces != 1 || points != 1 {
		t.Fatalf("corrupt checkpoint permanently blocked collection: %d/%d, %v", traces, points, err)
	}
}

func TestBestEffortBoundsMemoryAndDedupWindow(t *testing.T) {
	o, state := bestEffortTestOptions(t)
	now := o.now()
	for index := 1; index <= bestEffortMaxIDs+200; index++ {
		record := reviewRecord(fmt.Sprintf("%016x", index), "", "chat", 1, 2)
		key := recordKey(record)
		state.store.Records[key] = storedRecord{Record: record, SeenAt: now.UnixNano()}
		state.store.Seen[key] = true
		state.noteSeen(key, now)
		state.trackPayload("r:"+key, state.store.Records[key])
		state.trimPayload()
	}
	if len(state.seenUntil) > bestEffortMaxIDs || len(state.store.Seen) > bestEffortMaxIDs || len(state.store.Records) > bestEffortMaxPending || state.dropped == 0 {
		t.Fatal("count budget was not enforced")
	}
	for index := 1; index <= 12; index++ {
		record := reviewRecord(fmt.Sprintf("%016x", index+100_000), "", "chat", 1, 2)
		record.Attributes["gen_ai.input.messages"] = strings.Repeat("x", 1<<20)
		key := recordKey(record)
		state.store.Records[key] = storedRecord{Record: record, SeenAt: now.UnixNano()}
		state.trackPayload("r:"+key, state.store.Records[key])
		state.trimPayload()
		if state.payloadBytes > bestEffortMaxBytes {
			t.Fatal("payload byte budget was not enforced")
		}
	}
	state.expire(now.Add(bestEffortTTL + time.Nanosecond))
	if len(state.seenUntil) != 0 || len(state.store.Seen) != 0 || len(state.store.Records) != 0 || state.payloadBytes != 0 {
		t.Fatal("expired payload or identity state remains")
	}
}

func TestBestEffortSkipsOversizedRecordAndRetainsPartialSkipAcrossRestart(t *testing.T) {
	o, state := bestEffortTestOptions(t)
	appendTest(t, o.Config.NativeFiles[0], bytes.Repeat([]byte("x"), maxLineBytes+1024))
	traces, points := 0, 0
	o.HTTPClient = localClient(t, &traces, &points)
	if _, err := state.process(o); err != nil || state.dropped == 0 {
		t.Fatalf("oversized record was not skipped: %v", err)
	}
	restarted, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	appendTest(t, o.Config.NativeFiles[0], []byte("remaining discarded bytes\n"))
	appendBestEffortTurn(t, o.Config.NativeFiles[0], "bbbbbbbbbbbbbbbb", "cccccccccccccccc", "done")
	if _, err := restarted.process(o); err != nil || traces != 1 || points != 1 {
		t.Fatalf("oversized record blocked the following turn: %d/%d, %v", traces, points, err)
	}
}

func TestBestEffortTruncatesConsumedManagedFileAndKeepsWriterInode(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(home, ".obs-agent-connector", "copilot")
	nativeDir := filepath.Join(managed, "native")
	if err := os.MkdirAll(nativeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	o, _ := bestEffortTestOptions(t)
	o.Config.StateDir = filepath.Join(managed, "state")
	o.Config.LogFile = filepath.Join(managed, "gtrace-hooks.json")
	path, external, unrelated := filepath.Join(nativeDir, "copilot.jsonl"), filepath.Join(home, "external.jsonl"), filepath.Join(nativeDir, "keep.txt")
	o.Config.NativeFiles = []string{path, external}
	for _, file := range []string{path, external} {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(bestEffortTruncateBytes); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	if err := os.WriteFile(unrelated, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	before, _ := writer.Stat()
	state, err := loadBestEffort(o.Config.StateDir, o.now())
	if err != nil {
		t.Fatal(err)
	}
	traces, points := 0, 0
	o.HTTPClient = localClient(t, &traces, &points)
	if _, err := state.process(o); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	outside, _ := os.Stat(external)
	if after.Size() != 0 || !os.SameFile(before, after) || outside.Size() != bestEffortTruncateBytes {
		t.Fatal("cleanup changed the inode or an external file")
	}
	if body, _ := os.ReadFile(unrelated); string(body) != "unrelated" {
		t.Fatal("cleanup touched an unrelated sibling")
	}
	for _, line := range [][]byte{nativeTestLine("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", "CLI producer"), nativeTestLine("bbbbbbbbbbbbbbbb", "", "invoke_agent", "CLI producer")} {
		if _, err := writer.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	// A second producer appends to the same configured export file.
	appendBestEffortTurn(t, path, "eeeeeeeeeeeeeeee", "ffffffffffffffff", "Harness producer")
	if _, err := state.process(o); err != nil || traces != 2 || points != 2 {
		t.Fatalf("shared writers failed after truncation: %d/%d, %v", traces, points, err)
	}
}

func TestBestEffortWorkerLockAndIdleCheckpoint(t *testing.T) {
	o, state := bestEffortTestOptions(t)
	lock, err := acquire(o.Config.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunBestEffort(context.Background(), o); !errors.Is(err, ErrBusy) {
		t.Fatalf("second worker accepted: %v", err)
	}
	_ = lock.Close()
	appendTest(t, o.Config.NativeFiles[0], nil)
	if _, err := state.process(o); err != nil {
		t.Fatal(err)
	}
	checkpoint := filepath.Join(o.Config.StateDir, bestEffortCheckpointName)
	before, _ := os.Stat(checkpoint)
	time.Sleep(10 * time.Millisecond)
	if _, err := state.process(o); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(checkpoint)
	if !before.ModTime().Equal(after.ModTime()) || !os.SameFile(before, after) {
		t.Fatal("idle polling rewrote the checkpoint")
	}
	o.PollInterval, o.IdleTimeout = time.Millisecond, 5*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := RunBestEffort(ctx, o); err != nil {
		t.Fatalf("idle worker did not exit: %v", err)
	}
}
