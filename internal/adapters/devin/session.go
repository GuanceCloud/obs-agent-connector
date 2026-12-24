package devin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	_ "modernc.org/sqlite"
)

var errSchema = errors.New("unsupported session store")
var errPending = errors.New("awaiting committed terminal evidence")
var errExcluded = errors.New("out of scope")

func sessionPath() string {
	if os.Getenv("DEVIN_SESSION_STORE") == "files" {
		return ""
	}
	dir := os.Getenv("DEVIN_SESSIONS_DIR")
	if dir == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if runtime.GOOS == "windows" {
			data = os.Getenv("APPDATA")
		} else if data == "" {
			home, _ := os.UserHomeDir()
			data = filepath.Join(home, ".local", "share")
		}
		dir = filepath.Join(data, "devin")
	}
	if !filepath.IsAbs(dir) {
		return ""
	}
	// DEVIN_SESSIONS_DIR is the root above cli on 3000.18.2.
	return filepath.Join(dir, "cli", "sessions.db")
}

func databaseURI(path string, readOnly bool) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Add("_pragma", "trusted_schema(0)")
	if readOnly {
		q.Add("_pragma", "busy_timeout(150)")
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "busy_timeout(250)")
		q.Add("_pragma", "synchronous(FULL)")
		q.Set("_txlock", "immediate")
		q.Add("_pragma", "max_page_count(32768)")
		q.Add("_pragma", "secure_delete(1)")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

type message struct {
	Row, Node, At int64         `json:"-"`
	Parent        sql.NullInt64 `json:"-"`
	ID            string        `json:"message_id"`
	Role          string        `json:"role"`
	Content       any           `json:"content"`
	Calls         []request     `json:"tool_calls"`
	CallID        string        `json:"tool_call_id"`
	Meta          struct {
		User       bool   `json:"is_user_input"`
		Created    string `json:"created_at"`
		Model      string `json:"generation_model"`
		Finish     string `json:"finish_reason"`
		Request    string `json:"request_id"`
		Prompt     string `json:"prompt_id"`
		Metrics    object `json:"metrics"`
		Extensions object `json:"extensions"`
	} `json:"metadata"`
}
type request struct {
	ID       string `json:"id"`
	CallID   string `json:"tool_call_id"`
	Name     string `json:"name"`
	Args     any    `json:"arguments"`
	Function struct {
		Name string `json:"name"`
		Args any    `json:"arguments"`
	} `json:"function"`
}

// Take a short read-only watermark to exclude old rows on repeated prompts.
// The synchronous submission hook precedes insertion of the new user row.
// Do not persist even a hash of the prompt or of suppressed arguments.
func watermark() *int64 {
	path := sessionPath()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	db, err := sql.Open("sqlite", databaseURI(path, true))
	if err != nil {
		return nil
	}
	defer db.Close()
	var last int64
	err = db.QueryRowContext(ctx, "SELECT coalesce(max(row_id),0) FROM message_nodes").Scan(&last)
	if err != nil {
		return nil
	}
	return &last
}

// Keep one WAL snapshot for schema, session identity and the bounded tail.
// Do not read sessions.metadata. The ACP client environment can include
// authentication material. No immutable=1: it would hide committed WAL rows.
func readSession(ctx context.Context, session string) ([]message, error) {
	path := sessionPath()
	if path == "" {
		return nil, os.ErrNotExist
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errSchema
	}
	db, err := sql.Open("sqlite", databaseURI(path, true))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var tables int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('sessions','message_nodes') AND sql NOT LIKE 'CREATE VIRTUAL%'`).Scan(&tables); err != nil {
		return nil, err
	}
	if tables != 2 {
		return nil, errSchema
	}
	var cols int
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('message_nodes') WHERE name IN ('row_id','node_id','parent_node_id','chat_message','session_id','created_at')").Scan(&cols)
	if err != nil {
		return nil, err
	}
	if cols != 6 {
		return nil, errSchema
	}
	var backend string
	err = tx.QueryRowContext(ctx, "SELECT backend_type FROM sessions WHERE id=?", session).Scan(&backend)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errPending
	}
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(backend) {
	case "cloud", "devin-cloud", "cascade", "remote":
		return nil, errExcluded
	}
	// Validate required columns through the projection. Stream rows and bound
	// individual messages as well as total memory independently of DB size.
	rows, err := tx.QueryContext(ctx, `SELECT row_id,node_id,parent_node_id,created_at,
 CASE WHEN length(CAST(chat_message AS BLOB))<=2097152 THEN chat_message END
 FROM message_nodes WHERE session_id=? ORDER BY row_id DESC LIMIT 8192`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []message
	total := 0
	for rows.Next() {
		var m message
		var b []byte
		var seconds int64
		if err := rows.Scan(&m.Row, &m.Node, &m.Parent, &seconds, &b); err != nil {
			return nil, errSchema
		}
		total += len(b)
		if total > 32<<20 {
			break
		}
		if json.Unmarshal(b, &m) != nil {
			m.Role = "invalid"
		}
		m.At = time.Unix(seconds, 0).UnixNano()
		if at, err := time.Parse(time.RFC3339Nano, m.Meta.Created); err == nil {
			m.At = at.UnixNano()
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func count(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f < 0 || f > 1<<53-1 || math.Trunc(f) != f {
		return 0, false
	}
	return int64(f), true
}
func (m *message) mergeUsage(metrics object) {
	if m.Meta.Metrics == nil {
		m.Meta.Metrics = object{}
	}
	for k, v := range metrics {
		if _, ok := count(v); ok {
			m.Meta.Metrics[k] = v
		}
	}
}
func (m message) usage() model.Usage {
	var u model.Usage
	values := m.Meta.Metrics
	u.OutputTokens, _ = count(values["output_tokens"])
	u.CacheReadTokens, _ = count(values["cache_read_tokens"])
	u.CacheCreateTokens, _ = count(values["cache_creation_tokens"])
	// Cache inclusion in the native input count is not documented. Do not
	// silently add or double count a cache hit as complete model input.
	if u.CacheReadTokens == 0 && u.CacheCreateTokens == 0 {
		u.InputTokens, _ = count(values["input_tokens"])
	}
	return u
}
