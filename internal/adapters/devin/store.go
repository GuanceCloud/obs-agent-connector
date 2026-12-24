package devin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// This private DB is never placed in the native session directory. The
// immutable snapshot and the two receipts belong to one row. A transaction
// is held only while changing local state, never over replay or HTTP.
const schema = `
CREATE TABLE IF NOT EXISTS turns (
 key TEXT PRIMARY KEY CHECK(length(key)=64), session TEXT NOT NULL, store TEXT NOT NULL,
 updated INTEGER NOT NULL, ready INTEGER DEFAULT 0, lease INTEGER DEFAULT 0,
 journal BLOB, canonical TEXT UNIQUE, snapshot BLOB,
 traces INTEGER DEFAULT 0, metrics INTEGER DEFAULT 0, attempts INTEGER DEFAULT 0,
 done INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS queue ON turns(store,done,ready);`

const (
	hookBudget   = 2 * time.Second
	workerBudget = 5 * time.Second
)

func queueBusy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_BUSY
}

// Only retry local operations, never a call that can send a request. Leave
// room for one more per-connection busy timeout within the original budget.
func retryBusy(until time.Time, op func() error) error {
	for {
		err := op()
		if !queueBusy(err) {
			return err
		}
		delay := 5*time.Millisecond + rand.N(20*time.Millisecond)
		if time.Until(until) < delay+250*time.Millisecond {
			return err
		}
		time.Sleep(delay)
	}
}

func openQueue(cfg Config) (*sql.DB, error) {
	return openQueueUntil(cfg, time.Now().Add(workerBudget))
}

func openQueueUntil(cfg Config, until time.Time) (*sql.DB, error) {
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(cfg.StateDir, "devin.db")
	for _, p := range []string{cfg.StateDir, path, path + "-journal", path + "-shm", path + "-wal"} {
		info, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || p != cfg.StateDir && !info.Mode().IsRegular() {
			return nil, errConfig
		}
	}
	db, err := sql.Open("sqlite", databaseURI(path, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	err = retryBusy(until, func() error {
		// WAL persists across connections. Upgrade old rollback journals in
		// place, without asking for a schema or mode change on warm opens.
		var mode string
		if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" {
			if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
				return err
			}
			if mode != "wal" {
				return errConfig
			}
		}
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE
			(type='table' AND name='turns') OR (type='index' AND name='queue' AND tbl_name='turns')`).Scan(&count); err != nil {
			return err
		}
		if count == 2 {
			return nil
		}
		_, err := db.Exec(schema)
		return err
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

const maxJournal = 4 << 20

var errSuperseded = errors.New("claim superseded")
var errReceiptPending = errors.New("receipt pending")

func record(cfg Config, c privacy.Collector, in input, e event) (bool, error) {
	until := time.Now().Add(hookBudget)
	db, err := openQueueUntil(cfg, until)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var ready bool
	err = retryBusy(until, func() error {
		var err error
		ready, err = recordEvent(db, c, in, e)
		return err
	})
	return ready && err == nil, err
}

func recordEvent(db *sql.DB, c privacy.Collector, in input, e event) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := time.Now()
	stamp := now.UnixNano()
	key := digest(in.Session + "\x00" + in.PromptID)
	store := digest(sessionPath())
	session := digest(in.Session)
	if e.Name == submit || e.Name == end {
		// A later request can wake an abandoned turn, but cannot complete it.
		except := key
		if e.Name == end {
			except = ""
		}
		_, err = tx.Exec(`UPDATE turns SET ready=? WHERE store=? AND session=? AND key<>? AND done=0 AND ready=0`, stamp, store, session, except)
		if err != nil {
			return false, err
		}
		_, err = tx.Exec(`DELETE FROM turns WHERE lease<? AND ((done=0 AND updated<?) OR updated<?)`, stamp, now.Add(-24*time.Hour).UnixNano(), now.Add(-30*24*time.Hour).UnixNano())
		if err != nil {
			return false, err
		}
	}
	if e.Name != end {
		_, err = tx.Exec("INSERT OR IGNORE INTO turns(key,session,store,updated) VALUES(?,?,?,?)", key, session, store, stamp)
		if err != nil {
			return false, err
		}
		var raw []byte
		err = tx.QueryRow("SELECT journal FROM turns WHERE key=? AND done=0 AND snapshot IS NULL AND store=?", key, store).Scan(&raw)
		if err == nil {
			j := journal{Session: in.Session, Prompt: in.PromptID, Revision: c.Revision()}
			if len(raw) > 0 && json.Unmarshal(raw, &j) != nil {
				return false, errConfig
			}
			if j.Revision != c.Revision() {
				j.suppress(c)
			}
			j.Events = append(j.Events, e)
			raw, err = json.Marshal(j)
			if err != nil || len(raw) > maxJournal || len(j.Events) > 512 {
				return false, errConfig
			}
			// A late event invalidates a reader that has not frozen a snapshot.
			_, err = tx.Exec(`UPDATE turns SET journal=?,updated=?,lease=0,ready=CASE WHEN ? OR ready>0 THEN ? ELSE 0 END WHERE key=?`, raw, stamp, e.Name == stop, stamp, key)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	var ready bool
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM turns WHERE store=? AND ready>0 AND done=0 AND lease<?)", store, stamp).Scan(&ready)
	if err != nil {
		return false, err
	}
	return ready, tx.Commit()
}
func (j *journal) suppress(c privacy.Collector) {
	for i := range j.Events {
		e := &j.Events[i]
		e.Output = privacy.Prepared{Observed: e.Output.Observed}
		e.Args = privacy.Prepared{}
		e.Reason = privacy.Prepared{}
		e.Exact = false
	}
	j.Revision = c.Revision()
}

type job struct {
	key             string
	lease           int64
	j               journal
	batch           batch
	traces, metrics bool
	attempts        int
}

func claim(db *sql.DB, key string) (job, error) {
	var raw, frozen []byte
	w := job{key: key}
	err := retryBusy(time.Now().Add(workerBudget), func() error {
		now := time.Now()
		w.lease = now.Add(5 * time.Minute).UnixNano()
		return db.QueryRow(`UPDATE turns SET lease=? WHERE key=? AND store=? AND ready>0 AND done=0 AND lease<? RETURNING journal,snapshot,traces,metrics,attempts`, w.lease, key, digest(sessionPath()), now.UnixNano()).Scan(&raw, &frozen, &w.traces, &w.metrics, &w.attempts)
	})
	if err != nil {
		return w, err
	}
	if len(frozen) > 0 {
		err = json.Unmarshal(frozen, &w.batch)
	} else {
		err = json.Unmarshal(raw, &w.j)
	}
	return w, err
}
func (w job) update(db *sql.DB, query string, args ...any) error {
	args = append(args, w.key, w.lease)
	return retryBusy(time.Now().Add(workerBudget), func() error {
		res, err := db.Exec("UPDATE turns SET "+query+" WHERE key=? AND lease=?", args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errSuperseded
		}
		return nil
	})
}

func drain(cfg Config, c privacy.Collector) {
	db, err := openQueue(cfg)
	if err != nil {
		cfg.log("queue unavailable", object{"sqlite_busy": queueBusy(err)})
		return
	}
	defer db.Close()
	rows, err := db.Query("SELECT key FROM turns WHERE store=? AND done=0 AND ready>0 AND lease<? ORDER BY ready LIMIT 8", digest(sessionPath()), time.Now().UnixNano())
	if err != nil {
		cfg.log("queue unavailable", nil)
		return
	}
	var keys []string
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil && len(key) == 64 {
			keys = append(keys, key)
		}
	}
	rows.Close()
	for _, key := range keys {
		w, err := claim(db, key)
		if err == nil {
			if w.attempt(db, cfg, c, 250*time.Millisecond) {
				return
			}
		} else if queueBusy(err) {
			cfg.log("claim unavailable", object{"sqlite_busy": true})
			return
		} else if !errors.Is(err, sql.ErrNoRows) {
			cfg.log("claim unavailable", nil)
		}
	}
}

// Poll until two consecutive committed views agree, including the last
// message and its usage. A busy DB is not evidence for a hook-only turn.
func stable(j journal, interval time.Duration) (model.Turn, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	var prev []message
	var prevSource string
	for n := 0; n < 9; n++ {
		rows, err := readSession(ctx, j.Session)
		source := "session"
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, errSchema) {
			source = "hooks"
			err = nil
		}
		if errors.Is(err, errExcluded) {
			return model.Turn{}, "", err
		}
		// A just-created session may not have its database yet. Give the writer
		// the entire polling window before committing to a hook-only snapshot.
		waitForFile := source == "hooks" && sessionPath() != "" && n < 8 && interval > 0
		if !waitForFile && err == nil && (interval == 0 || prevSource == source && reflect.DeepEqual(prev, rows)) {
			if turn, err := normalize(j, rows, source == "hooks"); err == nil {
				return turn, source, nil
			}
		}
		if interval == 0 || n == 8 {
			break
		}
		prev, prevSource = rows, source
		select {
		case <-ctx.Done():
			return model.Turn{}, "", errPending
		case <-time.After(interval):
		}
	}
	return model.Turn{}, "", errPending
}

// A saturated writer affects the entire queue. Stop this drain after one
// exhausted lock budget instead of waiting again for each of eight jobs.
func (w *job) attempt(db *sql.DB, cfg Config, c privacy.Collector, interval time.Duration) (queueBlocked bool) {
	fields := object{"turn_id_hash": w.key[:12]}
	err := w.export(db, cfg, c, interval, fields)
	if err == nil {
		return false
	}
	if errors.Is(err, errSuperseded) {
		cfg.log("claim superseded", fields)
		return false
	}
	// Once HTTP has succeeded, a local write failure must not consume a
	// network attempt, discard the snapshot or let another worker resend it.
	if errors.Is(err, errReceiptPending) {
		fields["sqlite_busy"] = queueBusy(err)
		cfg.log("receipt pending", fields)
		return queueBusy(err)
	}
	if queueBusy(err) {
		cfg.log("queue busy", fields)
		return true
	}
	msg := "job retry pending"
	if errors.Is(err, errPending) {
		msg = "awaiting terminal evidence"
	} else {
		w.attempts++
	}
	fields["attempts"] = w.attempts
	if errors.Is(err, errExcluded) || w.attempts >= 3 {
		msg = "job discarded"
		err = w.update(db, "done=-1,journal=NULL,snapshot=NULL,lease=0")
	} else {
		err = w.update(db, "lease=0,ready=?,attempts=?", time.Now().UnixNano(), w.attempts)
	}
	if errors.Is(err, errSuperseded) {
		msg = "claim superseded"
	} else if err != nil {
		msg = "job cleanup failed"
	}
	cfg.log(msg, fields)
	return queueBusy(err)
}

// The empty file bridges a successful HTTP response and the SQLite receipt
// commit, even if another process holds the writer lock through our deadline.
// Bind it to the exact frozen signal. Never write the payload or user tags.
func receiptPath(dir, key, signal string, body []byte) string {
	sum := sha256.Sum256(body)
	return filepath.Join(dir, "devin-"+digest(key+signal+string(sum[:]))+".ack")
}

func (w *job) saveReceipt(db *sql.DB, signal string) error {
	if signal == "metrics" {
		// Trace delivery is committed before metrics are attempted.
		return w.update(db, "metrics=1,done=1,snapshot=NULL,lease=0")
	}
	remaining := w.batch
	remaining.Trace = nil
	snapshot, err := json.Marshal(remaining)
	if err != nil {
		return err
	}
	return w.update(db, "traces=1,snapshot=?", snapshot)
}

func (w *job) export(db *sql.DB, cfg Config, c privacy.Collector, interval time.Duration, fields object) error {
	fresh := w.batch.Revision == ""
	if fresh {
		if w.j.Revision != c.Revision() {
			w.j.suppress(c)
		}
		turn, source, err := stable(w.j, interval)
		if err != nil {
			return err
		}
		w.batch = encode(turn, cfg, c, source)
		if len(w.batch.Trace) == 0 || len(w.batch.Metrics) == 0 {
			return errPending
		}
		snapshot, err := json.Marshal(w.batch)
		if err != nil || len(snapshot) > 16<<20 {
			return errExcluded
		}
		// A resumed user row may acquire a new prompt ID. Canonical ownership
		// is unique even if two workers concurrently resolved different hooks.
		canonical := digest(turn.SessionID + "\x00" + turn.TurnID)
		err = w.update(db, "canonical=?,snapshot=?,journal=NULL", canonical, snapshot)
		if err != nil {
			var owner string
			if db.QueryRow("SELECT key FROM turns WHERE canonical=?", canonical).Scan(&owner) == nil && owner != w.key {
				return errExcluded
			}
			return err
		}
	}
	fields["session_id_hash"] = w.batch.SessionHash
	fields["spans"], fields["metrics"] = w.batch.SpanCount, w.batch.PointCount
	fields["source"], fields["final_status"] = w.batch.Source, w.batch.Status
	if w.batch.Surface != "" {
		fields["surface"] = w.batch.Surface
	}
	if fresh {
		cfg.log(hooklog.ParsedTranscript, fields)
	}
	client := transport.Client{Config: cfg.Transport, HTTPClient: &http.Client{
		Timeout:       cfg.Transport.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for _, signal := range []struct {
		name, msg string
		body      *[]byte
		sent      bool
	}{
		{"traces", hooklog.UploadedSpans, &w.batch.Trace, w.traces},
		{"metrics", hooklog.UploadedMetrics, &w.batch.Metrics, w.metrics},
	} {
		if signal.sent {
			continue
		}
		if err := w.deliver(db, cfg, c, fields, client, signal.name, signal.body, fresh); err != nil {
			return err
		}
		cfg.log(signal.msg, fields)
	}
	if w.metrics {
		// Older queues persisted the last receipt separately from completion.
		if err := w.update(db, "done=1,snapshot=NULL,lease=0"); err != nil {
			return errors.Join(errReceiptPending, err)
		}
	}
	cfg.log("turn uploaded", fields)
	return nil
}

// Recheck only pending data. A persisted success marker must be consulted
// before any policy migration can change the signal's fingerprint.
func (w *job) prepareReplay(db *sql.DB, c privacy.Collector, signal string, body *[]byte) error {
	changed := false
	if signal == "traces" {
		if w.batch.Revision != c.Revision() {
			return errExcluded
		}
		if !w.batch.FilteredLengths {
			if err := w.batch.repairLengths(); err != nil {
				return err
			}
			changed = true
		}
		// A failed trace can leave both signals queued. Remove disallowed
		// labels from both copies in the same snapshot update.
		metrics, err := filterQueuedTags("metrics", w.batch.Metrics, c.Policy)
		if err != nil {
			return err
		}
		if !bytes.Equal(metrics, w.batch.Metrics) {
			w.batch.Metrics = metrics
			changed = true
		}
	}
	filtered, err := filterQueuedTags(signal, *body, c.Policy)
	if err != nil {
		return err
	}
	if !changed && bytes.Equal(*body, filtered) {
		return nil
	}
	*body = filtered
	snapshot, err := json.Marshal(w.batch)
	if err != nil {
		return errExcluded
	}
	return w.update(db, "snapshot=?", snapshot)
}

func (w *job) deliver(db *sql.DB, cfg Config, c privacy.Collector, fields object, client transport.Client, name string, body *[]byte, fresh bool) error {
	fields["signal"], fields["bytes"] = name, len(*body)
	delete(fields, "status")
	path := receiptPath(cfg.StateDir, w.key, name, *body)
	info, err := os.Lstat(path)
	marked := err == nil
	if errors.Is(err, os.ErrNotExist) {
		if !fresh {
			if err := w.prepareReplay(db, c, name, body); err != nil {
				return err
			}
			fields["bytes"] = len(*body)
			path = receiptPath(cfg.StateDir, w.key, name, *body)
		}
		// A resumed worker may have lost ownership while suspended.
		var owned bool
		minLease := time.Now().Add(cfg.Transport.Timeout + workerBudget).UnixNano()
		if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM turns WHERE key=? AND lease=? AND lease>? AND done=0)", w.key, w.lease, minLease).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			return errSuperseded
		}
		res, err := client.Upload(name, *body)
		fields["status"] = res.StatusCode
		if err != nil {
			cfg.log("signal upload failed", fields)
			return err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		marked = err == nil
		if err != nil || file.Close() != nil {
			cfg.log("receipt marker unavailable", fields)
		}
	} else if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return errReceiptPending
	} else {
		cfg.log("recovering receipt", fields)
	}
	if err := w.saveReceipt(db, name); err != nil {
		if errors.Is(err, errSuperseded) {
			return err
		}
		return errors.Join(errReceiptPending, err)
	}
	if marked {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			cfg.log("receipt marker cleanup failed", fields)
		}
	}

	return nil
}
