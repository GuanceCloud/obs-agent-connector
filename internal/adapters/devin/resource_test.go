package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func checkUserResource(t *testing.T, b batch, id, name string) {
	t.Helper()
	tr := traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0]
	mr := metricRequest(t, capturedRequest{body: b.Metrics}).ResourceMetrics[0]
	if stringAttr(tr.Resource.Attributes, "agent_runtime") != "devin" || !reflect.DeepEqual(tr.Resource, mr.Resource) {
		t.Fatal("expected identical resources")
	}
	// This fixture has no measured operation intervals.
	families := map[string]int{}
	for _, m := range mr.ScopeMetrics[0].Metrics {
		families[m.Name]++
	}
	if !reflect.DeepEqual(families, map[string]int{
		"gen_ai.workflow.duration": 1, "gen_ai.agent.operation.count": 1, "gen_ai.client.token.usage": 1,
	}) {
		t.Fatalf("unexpected metric families %v", families)
	}
	for key, want := range map[string]string{"agent_id": "fixture-agent", "user_id": id, "user_name": name} {
		if stringAttr(tr.Resource.Attributes, key) != want {
			t.Errorf("unexpected resource attribute %q", key)
		}
		count := 1
		if want == "" {
			count = 0
		}
		for _, body := range [][]byte{b.Trace, b.Metrics} {
			if bytes.Count(body, []byte(key)) != count {
				t.Errorf("unexpected number of %q attributes on wire", key)
			}
		}
	}
}

func TestExplicitUserResource(t *testing.T) {
	for _, key := range []string{"USER", "USER_ID", "USER_NAME", "DEVIN_USER_ID", "DEVIN_USER_NAME"} {
		t.Setenv(key, "forgedFixture")
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "user_id=forgedFixture,user_name=forgedFixture")
	for _, tc := range []struct{ name, tags, id, user string }{
		{"absent", `"other":"forgedFixture","user.name":"forgedFixture"`, "", ""},
		{"invalid", `"user_id":42,"user_name":{"name":"forgedFixture"}`, "", ""},
		{"blank", `"user_id":"  ","user_name":null`, "", ""},
		{"credentials", `"user_id":"Bearer forgedFixture","user_name":"password=forgedFixture"`, "", ""},
		{"secret-flag", `"user_id":"--x-token forgedFixture","user_name":"alias@example.invalid"`, "", "alias@example.invalid"},
		{"location", `"user_id":"/home/forgedFixture","user_name":"https://forgedFixture"`, "", ""},
		{"id-only", `"user_id":"  alias-42  ","user_name":"forgedFixture\nline"`, "alias-42", ""},
		{"name-only", `"user_id":false,"user_name":"Example User"`, "", "Example User"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := sandbox(t, `{"user_id":"forgedFixture","user_name":"forgedFixture","resourceAttributes":{"agent_id":"fixture-agent","agent_runtime":"forgedFixture","devin_surface":"forgedFixture",`+tc.tags+`}}`)
			fixtureRows(t)
			rows, err := readSession(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := normalize(sample(), rows, false)
			if err != nil {
				t.Fatal(err)
			}
			b := encode(turn, cfg, cfg.collector(), "session")
			checkUserResource(t, b, tc.id, tc.user)
			if bytes.Contains(b.Trace, []byte("forgedFixture")) || bytes.Contains(b.Metrics, []byte("forgedFixture")) {
				t.Fatal("exported untrusted metadata")
			}
		})
	}
}

func TestUserResourceRetry(t *testing.T) {
	r := newReceiver(t)
	cfg := sandbox(t, fmt.Sprintf(`{"endpoint":%q,"captureContent":"none","resourceAttributes":{"agent_id":"fixture-agent","user_id":"alias-42","user_name":"Example User","extra":"forgedFixture"}}`, r.URL))
	c := cfg.collector()
	fixtureRows(t)
	for _, name := range []string{submit, stop} {
		body := fmt.Sprintf(`{"hook_event_name":%q,"session_id":"s","prompt_id":"u","user_id":"forgedFixture","user_name":"forgedFixture","prompt":"question","last_assistant_message":"answer"}`, name)
		in, e, ok := parse(name, strings.NewReader(body), c)
		if !ok {
			t.Fatal("hook")
		}
		if _, err := record(cfg, c, in, e); err != nil {
			t.Fatal(err)
		}
	}
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := digest("s\x00u")
	attempt := func() {
		t.Helper()
		w, err := claim(db, key)
		if err != nil {
			t.Fatal(err)
		}
		w.attempt(db, cfg, c, 0)
	}
	checkPrivate := func(data []byte) {
		t.Helper()
		for _, marker := range []string{"alias-42", "Example User", "forgedFixture", "fixture-receiver-private-body"} {
			if bytes.Contains(data, []byte(marker)) {
				t.Fatal("metadata or receiver error text outside the encoded request")
			}
		}
	}
	state := func(traces, metrics, done int) batch {
		t.Helper()
		var journal, raw []byte
		var tr, m, d int
		if err := db.QueryRow("SELECT journal,snapshot,traces,metrics,done FROM turns WHERE key=?", key).Scan(&journal, &raw, &tr, &m, &d); err != nil {
			t.Fatal(err)
		}
		if tr != traces || m != metrics || d != done || (done == 1 && raw != nil) || (raw != nil && journal != nil) {
			t.Fatal("unexpected receipts or retained data")
		}
		var b batch
		if raw != nil {
			if err := json.Unmarshal(raw, &b); err != nil {
				t.Fatal(err)
			}
		}
		checkPrivate(journal)
		checkPrivate(raw)
		return b
	}
	state(0, 0, 0)
	r.traceError.Store(true)
	attempt()
	frozen := state(0, 0, 0)
	checkUserResource(t, frozen, "alias-42", "Example User")
	// An installation change must not reattribute a partially delivered turn.
	cfg.Resource["user_id"] = "other"
	delete(cfg.Resource, "user_name")
	r.traceError.Store(false)
	r.metricError.Store(true)
	attempt()
	pending := state(1, 0, 0)
	if pending.Trace != nil || !bytes.Equal(pending.Metrics, frozen.Metrics) {
		t.Fatal("unexpected retry payload")
	}
	r.metricError.Store(false)
	attempt()
	state(1, 1, 1)
	got := r.snapshot()
	if len(got) != 4 || got[0].status != 502 || got[2].status != 503 {
		t.Fatal("unexpected upload attempts")
	}
	for i, want := range [][]byte{frozen.Trace, frozen.Trace, frozen.Metrics, frozen.Metrics} {
		if !bytes.Equal(got[i].body, want) || bytes.Contains(want, []byte("forgedFixture")) {
			t.Fatal("unexpected wire payload", i)
		}
	}
	paths, err := filepath.Glob(filepath.Join(cfg.StateDir, "*"))
	if err != nil || len(paths) == 0 {
		t.Fatal("missing queue")
	}
	for _, path := range append(paths, cfg.LogFile) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		checkPrivate(raw)
	}
}

func TestUserTagPolicyOnRetry(t *testing.T) {
	// Only the shape matters. These are deliberately synthetic, invalid segments.
	token := strings.Join([]string{"eyJfixture", "eyJfixture", "fixture00"}, ".")
	cfg := sandbox(t, fmt.Sprintf(`{"captureContent":"none","resourceAttributes":{"agent_id":"fixture-agent","user_id":%q,"user_name":"Example User"}}`, token))
	fixtureRows(t)
	rows, err := readSession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := normalize(sample(), rows, false)
	if err != nil {
		t.Fatal(err)
	}
	old := encode(turn, cfg, cfg.collector(), "session")
	checkUserResource(t, old, token, "Example User")
	if err := os.WriteFile(filepath.Join(cfg.root, "..", "config.json"), []byte(`{"privacy":{"agents":{"devin":{"rules":[{"id":"credential-jwt","enabled":true}]}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c := cfg.collector()
	checkUserResource(t, encode(turn, cfg, c, "session"), "", "Example User")
	// An older collector could have produced a snapshot under this same
	// policy. Also cover a policy change after trace success.
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			r := newReceiver(t)
			cfg.Transport.Endpoint = r.URL
			db := queueForTest(t, cfg)
			b := old
			if partial {
				b.Trace = nil
			} else {
				b.Revision = c.Revision()
			}
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			key := digest(t.Name())
			if _, err := db.Exec("INSERT INTO turns(key,store,session,updated,ready,snapshot,traces) VALUES(?,?,?,1,1,?,?)", key, digest(sessionPath()), "s", raw, partial); err != nil {
				t.Fatal(err)
			}
			w, err := claim(db, key)
			if err != nil {
				t.Fatal(err)
			}
			r.traceError.Store(!partial)
			r.metricError.Store(partial)
			w.attempt(db, cfg, c, 0)
			w, err = claim(db, key)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(w.batch.Trace, []byte(token)) || bytes.Contains(w.batch.Metrics, []byte(token)) {
				t.Fatal("disallowed tag retained in pending snapshot")
			}
			r.traceError.Store(false)
			r.metricError.Store(false)
			w.attempt(db, cfg, c, 0)
			got := r.snapshot()
			if len(got) < 2 || !bytes.Equal(got[0].body, got[1].body) {
				t.Fatal("filtered retry mismatch")
			}
			got = got[1:]
			if partial {
				if len(got) != 1 || got[0].path != "/v1/metrics" {
					t.Fatal("replayed confirmed trace")
				}
				attrs := metricRequest(t, got[0]).ResourceMetrics[0].Resource.Attributes
				if stringAttr(attrs, "user_id") != "" || stringAttr(attrs, "user_name") != "Example User" {
					t.Fatal("stale metric tags")
				}
			} else {
				if len(got) != 2 {
					t.Fatal("missing request")
				}
				checkUserResource(t, batch{Trace: got[0].body, Metrics: got[1].body}, "", "Example User")
			}
			for _, req := range got {
				if bytes.Contains(req.body, []byte(token)) {
					t.Fatal("filtered tag leaked")
				}
			}
		})
	}
}
