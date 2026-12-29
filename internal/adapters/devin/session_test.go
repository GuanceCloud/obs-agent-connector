package devin

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fixtureDB(t *testing.T) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sessionPath()), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", databaseURI(sessionPath(), false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`PRAGMA journal_mode=WAL;
 CREATE TABLE sessions(id TEXT PRIMARY KEY,backend_type TEXT,metadata TEXT);
 INSERT INTO sessions VALUES ('s','windsurf','{"model":"wrong","total_credit_cost":95000}');
 CREATE TABLE message_nodes(row_id INTEGER PRIMARY KEY, session_id TEXT,node_id INTEGER,parent_node_id INTEGER,chat_message TEXT,created_at INTEGER,metadata TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

type writer interface {
	Exec(string, ...any) (sql.Result, error)
}

func row(t *testing.T, db writer, n int, body string) {
	t.Helper()
	if _, err := db.Exec("INSERT INTO message_nodes VALUES(?, 's', ?, ?, ?, ?, NULL)", n, n, n-1, body, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
}

const userRow = `{"message_id":"u","role":"user","content":"question","metadata":{"is_user_input":true}}`
const answerRow = `{"message_id":"answer","role":"assistant","content":"answer","metadata":{"request_id":"final","finish_reason":"stop","generation_model":"gpt-5","metrics":{"input_tokens":10,"output_tokens":2}}}`

func TestReadCommittedAndSchema(t *testing.T) {
	sandbox(t, `{}`)
	ctx := context.Background()
	if _, err := readSession(ctx, "s"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	db := fixtureDB(t)
	row(t, db, 1, userRow)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	row(t, tx, 2, answerRow)
	got, err := readSession(ctx, "s")
	if err != nil || len(got) != 1 {
		t.Fatal(err, len(got))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got, err = readSession(ctx, "s")
	if err != nil || len(got) != 2 {
		t.Fatal(err, len(got))
	}
	if _, err = db.Exec("ALTER TABLE message_nodes RENAME COLUMN chat_message TO changed"); err != nil {
		t.Fatal(err)
	}
	if _, err = readSession(ctx, "s"); err == nil {
		t.Fatal("schema drift accepted")
	}
	t.Setenv("DEVIN_SESSION_STORE", "files")
	if sessionPath() != "" {
		t.Fatal("files store consulted sqlite")
	}
}
func TestPaths(t *testing.T) {
	c := sandbox(t, `{}`)
	t.Setenv("DEVIN_SESSIONS_DIR", "")
	t.Setenv("XDG_DATA_HOME", c.home)
	t.Setenv("APPDATA", c.home)
	if sessionPath() != filepath.Join(c.home, "devin", "cli", "sessions.db") {
		t.Fatal("wrong data directory")
	}
}
func TestUsageSnapshots(t *testing.T) {
	var m message
	if err := json.Unmarshal([]byte(answerRow), &m); err != nil {
		t.Fatal(err)
	}
	merge := func(raw string) {
		t.Helper()
		var update usageSnapshot
		if err := json.Unmarshal([]byte(raw), &update); err != nil {
			t.Fatal(err)
		}
		m.Meta.Metrics.merge(update)
	}
	merge(`{"output_tokens":4,"input_tokens":-1.5}`)
	if u := m.Meta.Metrics.usage(); u.InputTokens != 10 || u.OutputTokens != 4 {
		t.Fatal(u)
	}
	merge(`{"cache_read_tokens":3}`)
	if u := m.Meta.Metrics.usage(); u.InputTokens != 0 || u.CacheReadTokens != 3 {
		t.Fatal(u)
	}
}
