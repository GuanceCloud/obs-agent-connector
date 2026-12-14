package antigravity

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
)

func TestSharedStateRetention(t *testing.T) {
	for _, mode := range []string{"age", "capacity", "replay"} {
		t.Run(mode, func(t *testing.T) {
			r := newReceiver(t)
			shared := t.TempDir()
			h := newHarness(t, r.URL, map[string]any{"state_dir": shared})
			path := useFixture(t, "single-turn", "antigravity")
			foreign := map[string][]byte{}
			add := func(name string, body []byte, age time.Duration) {
				file := filepath.Join(shared, name)
				writeFixture(t, file, body)
				stamp := time.Now().Add(-age)
				if err := os.Chtimes(file, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				foreign[file] = body
			}
			hash := digest("foreign")
			switch mode {
			case "age":
				for _, f := range []string{"queue/other.json", "journal/other.jsonl", "metrics/other.pb", "queue/event-" + hash[:32] + ".json", "journal/" + hash + ".jsonl", "metrics/" + hash + ".pb"} {
					add(f, []byte("unrelated"), 49*time.Hour)
				}
				for _, d := range []string{"queue", "journal", "metrics"} {
					add(d+"/.tmp-unrelated", []byte("busy"), 0)
					add(d+"/.tmp-12345", []byte("busy"), 0)
				}
			case "capacity":
				for i := range maxStateFiles + 1 {
					add(fmt.Sprintf("queue/other-%03d.json", i), []byte("{}"), time.Minute)
				}
			case "replay":
				// Even a valid legacy job and matching generic lock names are ambiguous here.
				event := journalEvent{Event: stop, At: fixtureTime.Add(time.Second).UnixNano(), Termination: "NO_TOOL_CALL", Transcript: digest(path)}
				add("queue/event-"+hash[:32]+".json", marshalJob(queuedEvent{SessionID: "other", TranscriptPath: path, Event: event}), time.Minute)
				// Large enough to trigger rotation if the writer uses the shared path.
				add("journal/"+digest(fixtureSession)+".jsonl", bytes.Repeat([]byte{'\n'}, maxJournalBytes), 0)
				add("metrics/"+digest(fixtureSession+"\x00turn:0")+".pb", []byte("another batch"), 0)
				add("ingest.lock", nil, 0)
				add("locks/"+digest(fixtureSession)[:2]+".lock", nil, 0)
			}
			check := func(phase string) {
				t.Helper()
				for file, body := range foreign {
					got, err := os.ReadFile(file)
					if err != nil || !bytes.Equal(got, body) {
						t.Errorf("%s changed foreign %s", phase, filepath.Base(file))
					}
				}
			}
			id := h.stop(t, path, 1000, "NO_TOOL_CALL")
			check("ingest")
			if err := runWorker(h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			check("worker")
			assertTraceSessions(t, r.snapshot(), fixtureSession)
			if err := PurgeState(h.options); err != nil {
				t.Fatal(err)
			}
			check("purge")
		})
	}
}

func TestSharedLocksDoNotBlockWorker(t *testing.T) {
	r := newReceiver(t)
	shared := t.TempDir()
	h := newHarness(t, r.URL, map[string]any{"stateDir": shared})
	locks := []string{"ingest.lock", "locks/" + digest(fixtureSession)[:2] + ".lock"}
	for _, file := range locks {
		path := filepath.Join(shared, file)
		release, err := takeLock(path, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	id := h.stop(t, useFixture(t, "single-turn", "antigravity"), 1000, "NO_TOOL_CALL")
	if err := runWorker(h.config, id, RunOptions{SkipWait: true}); err != nil || len(r.snapshot()) != 2 {
		t.Fatalf("shared locks interfered with upload: %v", err)
	}
	if err := PurgeState(h.options); err != nil {
		t.Fatal(err)
	}
	for _, file := range locks {
		if _, err := os.Stat(filepath.Join(shared, file)); err != nil {
			t.Error("shared lock removed")
		}
	}
}

func TestSharedClaimIsolation(t *testing.T) {
	r := newReceiver(t)
	shared := t.TempDir()
	h := newHarness(t, r.URL, map[string]any{"stateDir": shared})
	sibling := state.Manager{Root: filepath.Join(shared, "uploads")}
	claim, err := sibling.Claim(fixtureSession, "turn:0", "sibling")
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	dir := filepath.Join(sibling.Root, digest(fixtureSession+"\x00turn:0"))
	lock := filepath.Join(dir, "claim.json")
	before, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"traces.json.tmp", "metrics.json.tmp", "completed.json.tmp"} {
		writeFixture(t, filepath.Join(dir, name), []byte("pending sibling"))
	}
	id := h.stop(t, useFixture(t, "single-turn", "antigravity"), 1000, "NO_TOOL_CALL")
	if err := runWorker(h.config, id, RunOptions{SkipWait: true}); err != nil || len(r.snapshot()) != 2 {
		t.Fatalf("own upload: %v", err)
	}
	if done, err := sibling.Completed(fixtureSession, "turn:0"); err != nil || done {
		t.Errorf("worker completed sibling turn: %v", err)
	}
	if err := PurgeState(h.options); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(lock); err != nil || !bytes.Equal(before, after) {
		t.Error("sibling claim changed")
	}
	for _, name := range []string{"traces.json.tmp", "metrics.json.tmp", "completed.json.tmp"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != "pending sibling" {
			t.Errorf("changed sibling %s", name)
		}
	}
	if _, err := os.Stat(h.store.root); !errors.Is(err, os.ErrNotExist) {
		t.Error("owned state left behind")
	}
}

func TestOwnedRetention(t *testing.T) {
	h := newHarness(t, "", map[string]any{"stateDir": t.TempDir()})
	for _, kind := range []struct{ dir, pattern string }{
		{"queue", "event-%032x.json"}, {"journal", "%064x.jsonl"}, {"metrics", "%064x.pb"},
	} {
		dir := filepath.Join(h.store.root, kind.dir)
		name := func(i int) string { return filepath.Join(dir, fmt.Sprintf(kind.pattern, i)) }
		for i := range maxStateFiles + 1 {
			writeFixture(t, name(i), nil)
		}
		old := time.Now().Add(-storeTTL - time.Minute)
		if err := os.Chtimes(name(0), old, old); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(dir, "other"+filepath.Ext(name(0)))
		writeFixture(t, other, nil)
		tmp := filepath.Join(dir, ".tmp-unrelated")
		writeFixture(t, tmp, nil)
		if err := writeBounded(name(maxStateFiles+1), nil); err != nil {
			t.Fatal(err)
		}
		if err := h.store.prune(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(name(0)); !errors.Is(err, os.ErrNotExist) {
			t.Error("expired entry remains")
		}
		for _, keep := range []string{other, tmp, name(maxStateFiles + 1)} {
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("removed %s", filepath.Base(keep))
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != maxStateFiles+2 {
			t.Errorf("%s retained %d files, want 128 owned plus two unrelated", kind.dir, len(entries))
		}
	}
}

func TestDefaultStateUpgrade(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	root := filepath.Join(h.config.root, "state")
	legacy := state.Manager{Root: filepath.Join(root, "uploads")}
	const turn = "turn:0"
	for _, session := range []string{"completed", "partial"} {
		claim, err := legacy.Claim(session, turn, digest(session+"\x00"+turn))
		if err != nil || claim == nil {
			t.Fatal("could not seed legacy ledger")
		}
		if err := claim.MarkSignalUploaded("traces", nil); err != nil {
			t.Fatal(err)
		}
		if session == "completed" {
			if err := claim.MarkSignalUploaded("metrics", nil); err != nil {
				t.Fatal(err)
			}
			if err := claim.Complete("traces", "metrics"); err != nil {
				t.Fatal(err)
			}
		} else if err := claim.Release(); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	writeJSONFixture(t, filepath.Join(root, "queue", "event-"+strings.Repeat("a", 32)+".json"), map[string]any{
		"session_id": "partial", "turn_id": turn, "transcript_path": path, "last_attempt": time.Now().UnixNano(),
		"event": map[string]any{"event": "Stop", "at": fixtureTime.UnixNano(), "transcript_digest": digest(path)},
	})
	snapshot := []byte("synthetic staged metrics")
	writeFixture(t, filepath.Join(root, "metrics", digest("partial\x00"+turn)+".pb"), snapshot)
	id := queueStop(t, h, "completed", useFixture(t, "single-turn", "antigravity"), 1000)
	if err := runWorker(h.config, id, RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 1 || wire[0].path != "/v1/metrics" || !bytes.Equal(snapshot, wire[0].body) {
		t.Fatal("legacy completion or snapshot lost")
	}
	if done, err := legacy.Completed("partial", turn); err != nil || !done {
		t.Fatal("legacy partial turn not completed")
	}
}

func TestNestedStatePurge(t *testing.T) {
	h := newHarness(t, "", map[string]any{"stateDir": "state/queue"})
	root := filepath.Join(h.config.root, "state")
	foreign := filepath.Join(root, "queue", "event-"+strings.Repeat("e", 32)+".json")
	legacy := filepath.Join(root, "journal", digest("old")+".jsonl")
	writeFixture(t, foreign, []byte("keep"))
	writeFixture(t, legacy, nil)
	writeFixture(t, h.store.journalPath("new"), nil)
	for range 2 {
		if err := PurgeState(h.options); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{legacy, h.store.root} {
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Error("private state remains")
			}
		}
		if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep" {
			t.Error("touched nested shared file")
		}
	}
}

func TestRuntimeStateSymlinks(t *testing.T) {
	key := digest(fixtureSession + "\x00turn:0")
	for _, test := range []struct {
		link string
		file bool
	}{
		{".", false}, {"journal", false}, {"queue", false}, {"metrics", false}, {"uploads/" + key, false},
		{"journal/" + digest(fixtureSession) + ".jsonl", true}, {"uploads/" + key + "/traces.json.tmp", true},
		{"ingest.lock", true}, {"locks/" + digest(fixtureSession)[:2] + ".lock", true},
	} {
		t.Run(test.link, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, map[string]any{"state_dir": "nested/shared"})
			outside := t.TempDir()
			target := outside
			if test.file {
				target = filepath.Join(outside, "file")
			}
			sentinel := filepath.Join(outside, "file")
			writeFixture(t, sentinel, []byte("untouched"))
			link := filepath.Join(h.store.root, test.link)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				if runtime.GOOS == "windows" {
					t.Skip("symlink unavailable")
				}
				t.Fatal(err)
			}
			id := queueStop(t, h, fixtureSession, useFixture(t, "single-turn", "antigravity"), 1000)
			if id != "" {
				_ = runWorker(h.config, id, RunOptions{SkipWait: true})
			}
			_ = h.store.prune()
			_ = PurgeState(h.options)
			if got, err := os.ReadFile(sentinel); err != nil || string(got) != "untouched" {
				t.Error("altered link target")
			}
			if files, err := os.ReadDir(outside); err != nil || len(files) != 1 {
				t.Error("created state through link")
			}
			if _, err := os.Readlink(link); err != nil {
				t.Error("replaced or removed link")
			}
		})
	}
}
