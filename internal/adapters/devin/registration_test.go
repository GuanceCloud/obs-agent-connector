package devin

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestJSONCRegistration(t *testing.T) {
	original := []byte(`// before
{
  "marketplace": { "url": "https://host///path/*value*/", "n":9007199254740993 },
  "hooks": { /* keep */
    "Stop": [{"matcher":"shell","hooks":[{"type":"command","command":"echo hook devin Stop --obs-managed"}]},],
    "Other": [ {"hooks":[{"type":"prompt","prompt":"user"}]} ],
  },
  "unrelated": true, // after
}
`)
	exe, err := HookExecutable("/a user's/path", "linux")
	if err != nil {
		t.Fatal(err)
	}
	added, n, err := Reconcile(original, exe)
	if err != nil || n != 0 || bytes.Count(added, []byte(" hook devin ")) != 7 {
		t.Fatal(err, n, string(added))
	}
	again, n, err := Reconcile(added, exe)
	if err != nil || n != 6 || !bytes.Equal(again, added) {
		t.Fatal("unstable install", err, n, string(again))
	}
	updated, n, err := Reconcile(again, "'/new name'")
	if err != nil || n != 6 || bytes.Contains(updated, []byte("user's/path")) || bytes.Count(updated, []byte("new name")) != 6 {
		t.Fatal(err, n)
	}
	restored, n, err := Reconcile(updated, "")
	if err != nil || n != 6 || !bytes.Equal(restored, original) {
		t.Fatal("lost JSONC", n, err, string(restored))
	}
}

func TestMixedAndDuplicateHandlers(t *testing.T) {
	group := newGroup("'/app'", stop)
	var v struct {
		Hooks []json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(group, &v); err != nil {
		t.Fatal(err)
	}
	managed := string(v.Hooks[0])
	user := `{"type":"command","command":"'/app' hook devin Stop"}`
	body := []byte(`{"hooks":{"Stop":[{"hooks":[` + managed + "," + user + "," + managed + `]},` + string(group) + `]}}`)
	out, n, err := Reconcile(body, "")
	if err != nil || n != 3 || string(out) != `{"hooks":{"Stop":[{"hooks":[`+user+`]}]}}` {
		t.Fatal(n, err, string(out))
	}
	for _, invalid := range []string{`{,`, `{,}`, `{"hooks":42}`, `{"hooks":{},"hooks":{}}`, `{"hooks":{"Stop":[{"hooks":"wrong"}]}}`, `{"hooks":{"Stop":{}}}`, `{/*`, `null`, `[]`} {
		if _, _, err := Reconcile([]byte(invalid), "'/app'"); err == nil {
			t.Fatal("accepted", invalid)
		}
	}
}

func TestWindowsHookQuoting(t *testing.T) {
	path := `C:\Program Files\OBS & Tools\obs-agent-connector.exe`
	exe, err := HookExecutable(path, "windows")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := Reconcile(nil, exe)
	if err != nil || !json.Valid(b) || bytes.HasPrefix(b, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for _, event := range hookEvents {
		cmd := doc.Hooks[event][0].Hooks[0].Command
		if cmd != `"`+path+`" hook devin `+event+" --obs-managed" || strings.Count(cmd, `"`) != 2 {
			t.Fatal(cmd)
		}
	}
	if _, n, err := Reconcile(b, ""); n != 6 || err != nil {
		t.Fatal(err, n)
	}
	for _, s := range []string{"%", "!", "\"", "\r", "\n", "\x00"} {
		if _, err := HookExecutable(path+s, "windows"); err == nil {
			t.Fatal(s)
		}
	}
}

func TestOnlyHooksTrailingComma(t *testing.T) {
	for _, ending := range []string{",", ", // keep ,\n", " /* , */ , /* keep, */", " // first,\n , // last,\n"} {
		before := []byte("{/* header, */\"hooks\":/* before */{ // inside\n}" + ending + "}")
		added, n, err := Reconcile(before, "'/app'")
		if err != nil || n != 0 {
			t.Fatal(err, n)
		}
		out, n, err := Reconcile(added, "")
		if err != nil || n != 6 {
			t.Errorf("remove %q: n=%d err=%v", ending, n, err)
			continue
		}
		if _, err := maskJSONC(out); err != nil || !bytes.Contains(out, []byte("header,")) || !bytes.Contains(out, []byte("/* before */")) || !bytes.Contains(out, []byte("// inside\n")) || bytes.Count(out, []byte(",")) != strings.Count(ending, ",") {
			t.Fatal(string(out))
		}
		if again, n, err := Reconcile(out, ""); err != nil || n != 0 || !bytes.Equal(again, out) {
			t.Fatal("second cleanup")
		}
	}
}
