package devin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func queueForTest(t *testing.T, cfg Config) *sql.DB {
	t.Helper()
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestParallelHookProcesses(t *testing.T) {
	if event := os.Getenv("TEST_DEVIN_PARALLEL_HOOK"); event != "" {
		os.Exit(RunCLI([]string{event}))
	}
	for _, n := range []int{12, 16} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			r := newReceiver(t)
			cfg := sandbox(t, fmt.Sprintf(`{"endpoint":%q}`, r.URL))
			t.Setenv("DEVIN_SESSION_STORE", "files")
			parallel := func(event string, count int) {
				t.Helper()
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range count {
					wg.Add(1)
					go func() {
						defer wg.Done()
						sid := "s0"
						if event == submit {
							sid = fmt.Sprintf("s%d", i)
						}
						cmd := exec.Command(os.Args[0], "-test.run=^TestParallelHookProcesses$")
						cmd.Env = append(os.Environ(), "TEST_DEVIN_PARALLEL_HOOK="+event)
						cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"hook_event_name":%q,"session_id":%q,"prompt_id":"p","prompt":"question","tool_name":"read","tool_use_id":"id%d","tool_input":{"path":"test%d"},"tool_response":{"success":true,"output":"ok"}}`, event, sid, i, i))
						<-start
						if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
							t.Errorf("hook status %v, output bytes %d", err, len(out))
						}
					}()
				}
				close(start)
				wg.Wait()
			}
			parallel(submit, n)
			db := queueForTest(t, cfg)
			var rows int
			if err := db.QueryRow("SELECT count(*) FROM turns").Scan(&rows); err != nil || rows != n {
				t.Fatal(rows, err)
			}
			tools := n - 4
			parallel(pre, tools)
			parallel(post, tools)
			key := digest("s0\x00p")
			var raw []byte
			var j journal
			if err := db.QueryRow("SELECT journal FROM turns WHERE key=?", key).Scan(&raw); err != nil || json.Unmarshal(raw, &j) != nil || len(j.Events) != 2*tools+1 {
				t.Fatal("missing hook event", len(j.Events), err)
			}
			c := cfg.collector()
			if _, err := record(cfg, c, input{Session: "s0", PromptID: "p"}, sample().Events[1]); err != nil {
				t.Fatal(err)
			}
			w, err := claim(db, key)
			if err != nil {
				t.Fatal(err)
			}
			w.attempt(db, cfg, c, 0)
			got := r.snapshot()
			if len(got) != 2 {
				t.Fatal("request count", len(got))
			}
			ids := map[string]bool{}
			for _, s := range traceRequest(t, got[0]).ResourceSpans[0].ScopeSpans[0].Spans {
				if s.Name == "tool:read" {
					ids[stringAttr(s.Attributes, "gen_ai.tool.call.id")] = true
				}
			}
			points := 0
			for _, m := range metricRequest(t, got[1]).ResourceMetrics[0].ScopeMetrics[0].Metrics {
				if m.Name == "gen_ai.agent.operation.count" {
					points = len(m.Sum.DataPoints)
				}
			}
			if len(ids) != tools || points != tools {
				t.Fatal(len(ids), points)
			}
			t.Logf("cold=%d tools=%d distinct=%d operation points=%d", rows, tools, len(ids), points)
		})
	}
}

func TestQueueMigrationAndBusyBudget(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.StateDir, "devin.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err = legacy.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err = legacy.Exec("INSERT INTO turns(key,session,store,updated,traces,snapshot) VALUES(?,?,?,1,1,?)", digest("legacy"), "s", "store", []byte("frozen")); err != nil {
		t.Fatal(err)
	}
	if err = legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db := queueForTest(t, cfg)
	var mode, snapshot string
	var trace int
	if err = db.QueryRow("SELECT traces,snapshot FROM turns").Scan(&trace, &snapshot); err != nil || trace != 1 || snapshot != "frozen" {
		t.Fatal("migration lost receipt", err)
	}
	if err = db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatal(mode, err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// A warm reader can still open and inspect schema behind a WAL writer.
	reader := queueForTest(t, cfg)
	var ms int
	if err = reader.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil || ms != 250 {
		t.Fatal(ms, err)
	}
	start := time.Now()
	if run([]string{submit}, strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"s","prompt_id":"p","prompt":"fixture"}`)) != 0 {
		t.Fatal("blocked client")
	}
	elapsed := time.Since(start)
	data, err := os.ReadFile(cfg.LogFile)
	if err != nil || !bytes.Contains(data, []byte("hook journal unavailable")) || !bytes.Contains(data, []byte(`"sqlite_busy":true`)) || bytes.Contains(data, []byte("fixture")) || elapsed > 4*time.Second {
		t.Fatal("missing or late diagnostic", elapsed, err)
	}
	t.Log("bounded busy path", elapsed)
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err = record(cfg, cfg.collector(), input{Session: "s", PromptID: "p"}, sample().Events[0]); err != nil {
		t.Fatal(err)
	}
	reader.Close()
	db.Close()
	for _, suffix := range []string{"-shm", "-wal", "-journal"} {
		if _, err = os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatal("sidecar after close", suffix, err)
		}
	}
}

func TestReceiptLockRecovery(t *testing.T) {
	if os.Getenv("TEST_DEVIN_RECEIPT_WORKER") == "1" {
		os.Exit(RunCLI([]string{"worker"}))
	}
	for _, sig := range []string{"traces", "metrics"} {
		for _, tc := range []struct {
			name string
			hold time.Duration
		}{{"180ms", 180 * time.Millisecond}, {"350ms", 350 * time.Millisecond}, {"crash", 0}, {"timeout", 0}} {
			t.Run(sig+"-"+tc.name, func(t *testing.T) {
				cfg := sandbox(t, `{"enabled":true}`)
				t.Setenv("DEVIN_SESSION_STORE", "files")
				writer := queueForTest(t, cfg)
				release := make(chan *sql.Tx, 1)
				var once sync.Once
				r := newReceiverBeforeReply(t, func(path string) {
					if path != "/v1/"+sig {
						return
					}
					once.Do(func() {
						tx, err := writer.Begin()
						if err != nil {
							t.Error(err)
							return
						}
						if tc.hold > 0 {
							time.AfterFunc(tc.hold, func() { tx.Rollback() })
						} else {
							release <- tx
						}
					})
				})
				cfg.Transport.Endpoint = r.URL
				c := cfg.collector()
				for _, e := range sample().Events {
					if _, err := record(cfg, c, input{Session: "s", PromptID: "p"}, e); err != nil {
						t.Fatal(err)
					}
				}
				db := queueForTest(t, cfg)
				key := digest("s\x00p")
				if tc.hold > 0 {
					w, err := claim(db, key)
					if err != nil {
						t.Fatal(err)
					}
					w.attempt(db, cfg, c, 0)
				} else {
					// Hold the writer across a process exit or the entire
					// receipt budget, then restart before and after expiry.
					if err := os.WriteFile(filepath.Join(cfg.root, "gtrace.json"), []byte(fmt.Sprintf(`{"endpoint":%q}`, r.URL)), 0600); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReceiptLockRecovery$")
					cmd.Env = append(os.Environ(), "TEST_DEVIN_RECEIPT_WORKER=1")
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					defer cmd.Process.Kill()
					var tx *sql.Tx
					select {
					case tx = <-release:
					case <-time.After(8 * time.Second):
						t.Fatal("no attempted delivery")
					}
					defer tx.Rollback()
					got := r.snapshot()
					marker := receiptPath(cfg.StateDir, key, sig, got[len(got)-1].body)
					deadline := time.Now().Add(3 * time.Second)
					for {
						info, err := os.Lstat(marker)
						if err == nil && info.Mode().IsRegular() && info.Size() == 0 {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("missing receipt marker")
						}
						time.Sleep(5 * time.Millisecond)
					}
					if tc.name == "crash" {
						if err := cmd.Process.Kill(); err != nil {
							t.Fatal(err)
						}
						_ = cmd.Wait()
					} else {
						if err := cmd.Wait(); err != nil {
							t.Fatal(err)
						}
						log, err := os.ReadFile(cfg.LogFile)
						if err != nil || !bytes.Contains(log, []byte("receipt pending")) || !bytes.Contains(log, []byte(`"sqlite_busy":true`)) || bytes.Contains(log, []byte("job retry pending")) {
							t.Fatal("wrong retry state", err)
						}
					}
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
					if _, err := claim(db, key); !errors.Is(err, sql.ErrNoRows) {
						t.Fatal("premature claim", err)
					}
					if _, err := db.Exec("UPDATE turns SET lease=1"); err != nil {
						t.Fatal(err)
					}
					w, err := claim(db, key)
					if err != nil {
						t.Fatal(err)
					}
					w.attempt(db, cfg, c, 0)
					if _, err = os.Lstat(marker); !os.IsNotExist(err) {
						t.Fatal("marker not consumed")
					}
				}
				var complete bool
				if err := db.QueryRow("SELECT traces=1 AND metrics=1 AND lease=0 AND done=1 AND attempts=0 AND snapshot IS NULL FROM turns").Scan(&complete); err != nil || !complete {
					t.Fatal("incomplete receipt", err)
				}
				drain(cfg, c)
				got := r.snapshot()
				if len(got) != 2 || got[0].path != "/v1/traces" || got[1].path != "/v1/metrics" {
					t.Fatal("unexpected requests", len(got))
				}
				traceRequest(t, got[0])
				metricRequest(t, got[1])
			})
		}
	}
}

func TestColdJournalWriters(t *testing.T) {
	for _, n := range []int{8, 16} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			cfg := sandbox(t, `{"enabled":true}`)
			c := cfg.collector()
			in := input{Session: "s", PromptID: "p"}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if _, err := record(cfg, c, in, event{Name: pre, Tool: "read", ID: fmt.Sprint(i)}); err != nil {
						t.Error(err)
					}
				}()
			}
			close(start)
			wg.Wait()
			db := queueForTest(t, cfg)
			var raw []byte
			var j journal
			if err := db.QueryRow("SELECT journal FROM turns").Scan(&raw); err != nil || json.Unmarshal(raw, &j) != nil || len(j.Events) != n {
				t.Fatal("cold append lost events", len(j.Events), err)
			}
		})
	}
}
