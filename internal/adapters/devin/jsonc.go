package devin

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// Replace comments and trailing commas with spaces so encoding/json offsets
// still address the original document. Never re-encode user values.
func maskJSONC(body []byte) ([]byte, error) {
	data, _, err := scanJSONC(body)
	return data, err
}

// Retain the final container's trailing separator position. Removing the
// only root member must also remove its comma, including around comments.
func scanJSONC(body []byte) ([]byte, int, error) {
	trailing := -1
	if !utf8.Valid(body) {
		return nil, -1, errConfig
	}
	data := bytes.Clone(body)
	quoted := false
	last := -1
	for i := 0; i < len(data); i++ {
		b := data[i]
		if quoted {
			if b == '\\' {
				i++
			} else if b == '"' {
				quoted = false
			}
			continue
		}
		switch b {
		case ' ', '\r', '\n', '\t':
			continue
		case '"':
			quoted = true
		case '/':
			start := i
			if i+1 >= len(data) {
				return nil, -1, errConfig
			}
			switch data[i+1] {
			case '/':
				for i < len(data) && data[i] != '\r' && data[i] != '\n' {
					i++
				}
			case '*':
				n := bytes.Index(data[i+2:], []byte("*/"))
				if n < 0 {
					return nil, -1, errConfig
				}
				i += n + 4
			default:
				return nil, -1, errConfig
			}
			for j := start; j < i; j++ {
				data[j] = ' '
			}
			i--
			continue
		case '}', ']':
			trailing = -1
			if last >= 0 && data[last] == ',' {
				before := bytes.TrimSpace(data[:last])
				if len(before) == 0 || before[len(before)-1] == '{' || before[len(before)-1] == '[' {
					return nil, -1, errConfig
				}
				trailing = last
				data[last] = ' '
			}
		}
		last = i
	}
	if !json.Valid(data) {
		return nil, -1, errConfig
	}
	return data, trailing, nil
}

// member includes the object key. start and end delimit only the value.
type jsonPart struct {
	key                string
	member, start, end int
}

func (n jsonPart) children(data []byte, array bool) ([]jsonPart, error) {
	if array && data[n.start] != '[' || !array && data[n.start] != '{' {
		return nil, errConfig
	}
	d := json.NewDecoder(bytes.NewReader(data[n.start:n.end]))
	if _, err := d.Token(); err != nil {
		return nil, errConfig
	}
	var items []jsonPart
	for d.More() {
		member := n.start + int(d.InputOffset())
		if data[member] == ',' {
			member++
		}
		for data[member] == ' ' || data[member] == '\r' || data[member] == '\n' || data[member] == '\t' {
			member++
		}
		var key string
		if !array {
			token, err := d.Token()
			if err != nil {
				return nil, errConfig
			}
			key = token.(string)
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil, errConfig
		}
		end := n.start + int(d.InputOffset())
		items = append(items, jsonPart{key, member, end - len(raw), end})
	}
	return items, nil
}

// Preserve comments inside a removed member. A slash masked by scanJSONC
// identifies a comment, whereas slashes in command strings stay unchanged.
func keepComments(out *bytes.Buffer, body, masked []byte) {
	for i := 0; i+1 < len(body); i++ {
		if body[i] != '/' || masked[i] != ' ' {
			continue
		}
		start := i
		if body[i+1] == '/' {
			i += 2
			for i < len(body) && body[i] != '\n' && body[i] != '\r' {
				i++
			}
			out.Write(body[start:i])
			out.WriteByte('\n')
		} else {
			// The complete document has already passed comment validation.
			i += bytes.Index(body[i+2:], []byte("*/")) + 3
			out.Write(body[start : i+1])
		}
	}
}
