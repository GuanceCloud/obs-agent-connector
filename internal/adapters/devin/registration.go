package devin

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

var hookEvents = []string{submit, pre, permission, post, stop, end}

const managedFlag = "--obs-managed"

func HooksPath(home string) string {
	root := os.Getenv("XDG_CONFIG_HOME")
	if runtime.GOOS == "windows" {
		root = os.Getenv("APPDATA")
		if !filepath.IsAbs(root) {
			root = filepath.Join(home, "AppData", "Roaming")
		}
	}
	if !filepath.IsAbs(root) {
		root = filepath.Join(home, ".config")
	}
	return filepath.Join(root, "devin", "config.json")
}

// ReadSettings rejects links, non-regular files and oversized documents.
// A nil result denotes a missing file, distinct from a malformed empty one.
func ReadSettings(path string) ([]byte, error) {
	body, err := readRegularFile(path, 4<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || len(body) == 0 {
		return nil, errConfig
	}
	return body, nil
}

// Quote only the executable. The fixed marker separates our registrations
// from user commands, even after the connector has moved.
func HookExecutable(path, goos string) (string, error) {
	if path == "" || strings.ContainsAny(path, "\r\n\x00") || !utf8.ValidString(path) {
		return "", errors.New("invalid Devin hook executable path")
	}
	if goos == "windows" {
		if strings.ContainsAny(path, "\"%!") {
			return "", errors.New("Devin hook paths cannot contain quotes or cmd expansion characters on Windows")
		}
		return "\"" + path + "\"", nil
	}
	return "'" + strings.ReplaceAll(path, "'", `'"'"'`) + "'", nil
}

func suffix(name string) string { return " hook devin " + name + " " + managedFlag }

func managedHandler(body []byte, event string) bool {
	var h struct{ Type, Command string }
	if json.Unmarshal(body, &h) != nil || h.Type != "command" {
		return false
	}
	exe, ok := strings.CutSuffix(h.Command, suffix(event))
	if !ok || len(exe) < 3 {
		return false
	}
	if exe[0] == '"' {
		path := exe[1 : len(exe)-1]
		quoted, err := HookExecutable(path, "windows")
		return err == nil && quoted == exe && (strings.HasPrefix(path, `\\`) || len(path) > 2 && path[1] == ':' && (path[2] == '\\' || path[2] == '/'))
	}
	path := strings.ReplaceAll(exe[1:len(exe)-1], `'"'"'`, "'")
	quoted, err := HookExecutable(path, "unix")
	return err == nil && quoted == exe && strings.HasPrefix(path, "/")
}

func newGroup(executable, event string) []byte {
	b, _ := json.Marshal(object{"hooks": []object{{"type": "command", "command": executable + suffix(event), "timeout": 5}}})
	return b
}

// Reconcile edits only managed command handlers. An empty executable
// unregisters. The count describes the registrations before the edit.
func Reconcile(body []byte, executable string) ([]byte, int, error) {
	const (
		configObject = iota
		hooksObject
		groupsArray
		groupObject
		handlersArray
	)
	if body == nil {
		if executable == "" {
			return nil, 0, nil
		}
		body = []byte("{}\n")
	}
	data, trailing, err := scanJSONC(body)
	if err != nil {
		return nil, 0, err
	}
	root := jsonPart{start: bytes.IndexByte(data, '{'), end: bytes.LastIndexByte(data, '}') + 1}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return nil, 0, errConfig
	}
	var count int
	var edit func(jsonPart, int, string) ([]byte, error)
	edit = func(node jsonPart, level int, event string) ([]byte, error) {
		// config -> hooks -> event groups -> group -> handlers
		array := level == groupsArray || level == handlersArray
		items, err := node.children(data, array)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		var out bytes.Buffer
		cursor, kept := node.start+1, 0
		out.WriteByte(body[node.start])
		for _, item := range items {
			key := item.key
			if !array && seen[key] {
				return nil, errConfig
			}
			seen[key] = true
			value := body[item.start:item.end]
			switch {
			case level == configObject && key == "hooks", level == groupObject && key == "hooks":
				value, err = edit(item, level+1, event)
			case level == hooksObject && slices.Contains(hookEvents, key):
				value, err = edit(item, groupsArray, key)
			case level == groupsArray:
				value, err = edit(item, groupObject, event)
			case level == handlersArray && managedHandler(data[item.start:item.end], event):
				count++
				value = nil
			}
			if err != nil {
				return nil, err
			}
			// Preserve trivia around the separator, including adjacent user comments.
			for i := cursor; i < item.member; i++ {
				if data[i] != ',' || kept != 0 && value != nil {
					out.WriteByte(body[i])
				}
			}
			if value != nil {
				out.Write(body[item.member:item.start])
				out.Write(value)
				kept++
			} else if level == groupObject {
				// A group containing only managed handlers has no work left.
				return nil, nil
			} else {
				keepComments(&out, body[item.member:item.end], data[item.member:item.end])
			}
			cursor = item.end
		}
		appendValue := func(key string, value []byte) {
			if kept > 0 {
				out.WriteByte(',')
			}
			if key != "" {
				out.WriteString(`"` + key + `":`)
			}
			out.Write(value)
			kept++
		}
		if executable != "" {
			switch level {
			case configObject:
				if !seen["hooks"] {
					all := map[string][]json.RawMessage{}
					for _, name := range hookEvents {
						all[name] = []json.RawMessage{newGroup(executable, name)}
					}
					raw, _ := json.Marshal(all)
					appendValue("hooks", raw)
				}
			case hooksObject:
				for _, name := range hookEvents {
					if !seen[name] {
						raw, _ := json.Marshal([]json.RawMessage{newGroup(executable, name)})
						appendValue(name, raw)
					}
				}
			case groupsArray:
				appendValue("", newGroup(executable, event))
			}
		}
		if kept == 0 && len(items) > 0 && level != configObject {
			return nil, nil
		}
		if kept == 0 && level == configObject && trailing >= cursor {
			out.Write(body[cursor:trailing])
			cursor = trailing + 1
		}
		out.Write(body[cursor:node.end])
		return out.Bytes(), nil
	}
	updated, err := edit(root, configObject, "")
	if err != nil {
		return nil, 0, err
	}
	if count == 0 && executable == "" {
		return body, 0, nil
	}
	result := bytes.Join([][]byte{body[:root.start], updated, body[root.end:]}, nil)
	if _, err := maskJSONC(result); err != nil || len(result) > 4<<20 {
		return nil, 0, errConfig
	}
	return result, count, nil
}
