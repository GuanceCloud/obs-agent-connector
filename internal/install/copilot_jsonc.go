package install

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// Copilot's VS Code settings are JSONC. Keep comments, unknown properties and
// formatting intact by changing individual top-level value ranges.
type copilotJSONField struct {
	key                  string
	keyStart, start, end int
	comma                int
}

func copilotJSONC(body []byte) ([]byte, map[string]json.RawMessage, []copilotJSONField, int, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}\n")
	}
	clean := append([]byte(nil), body...)
	quoted, escaped := false, false
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c != '/' || i+1 == len(clean) {
			continue
		}
		if clean[i+1] == '/' {
			for ; i < len(clean) && clean[i] != '\n'; i++ {
				clean[i] = ' '
			}
		} else if clean[i+1] == '*' {
			start := i
			i += 2
			for ; i+1 < len(clean) && !(clean[i] == '*' && clean[i+1] == '/'); i++ {
			}
			if i+1 >= len(clean) {
				return nil, nil, nil, 0, fmt.Errorf("unterminated JSONC comment")
			}
			i++
			for j := start; j <= i; j++ {
				if clean[j] != '\n' && clean[j] != '\r' {
					clean[j] = ' '
				}
			}
		}
	}
	commentsClean := append([]byte(nil), clean...)
	quoted, escaped = false, false
	for i, c := range clean {
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
		} else if c == ',' {
			j := copilotSkipSpace(clean, i+1)
			if j < len(clean) && (clean[j] == '}' || clean[j] == ']') {
				clean[i] = ' '
			}
		}
	}
	values := map[string]json.RawMessage{}
	if err := json.Unmarshal(clean, &values); err != nil {
		return nil, nil, nil, 0, err
	}
	i := copilotSkipSpace(clean, 0)
	if i >= len(clean) || clean[i] != '{' || values == nil {
		return nil, nil, nil, 0, fmt.Errorf("settings must be a JSON object")
	}
	i++
	var fields []copilotJSONField
	seen := map[string]bool{}
	for {
		i = copilotSkipSpace(clean, i)
		if clean[i] == '}' {
			return body, values, fields, i, nil
		}
		field := copilotJSONField{keyStart: i, comma: -1}
		decoder := json.NewDecoder(bytes.NewReader(clean[i:]))
		if err := decoder.Decode(&field.key); err != nil {
			return nil, nil, nil, 0, err
		}
		if seen[field.key] {
			return nil, nil, nil, 0, fmt.Errorf("duplicate settings key %q", field.key)
		}
		seen[field.key] = true
		i = copilotSkipSpace(clean, i+int(decoder.InputOffset())) + 1 // colon
		field.start = copilotSkipSpace(clean, i)
		decoder = json.NewDecoder(bytes.NewReader(clean[field.start:]))
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, nil, nil, 0, err
		}
		field.end = field.start + int(decoder.InputOffset())
		i = copilotSkipSpace(clean, field.end)
		commaAt := copilotSkipSpace(commentsClean, field.end)
		if commentsClean[commaAt] == ',' {
			field.comma = commaAt
		}
		fields = append(fields, field)
		if clean[i] == ',' {
			i++
		} else if clean[i] != '}' { // a removed trailing comma
			i = copilotSkipSpace(clean, i+1)
		}
	}
}

func copilotSkipSpace(body []byte, i int) int {
	for i < len(body) && (body[i] == ' ' || body[i] == '\t' || body[i] == '\r' || body[i] == '\n') {
		i++
	}
	return i
}

// A nil replacement deletes the property; other values are compact JSON.
func patchCopilotJSONC(body []byte, replacements map[string]*json.RawMessage) ([]byte, error) {
	keys := make([]string, 0, len(replacements))
	for key := range replacements {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		original, _, fields, closeAt, err := copilotJSONC(body)
		if err != nil {
			return nil, err
		}
		body = original
		found := false
		for index, field := range fields {
			if field.key != key {
				continue
			}
			found = true
			if replacements[key] != nil {
				body = copilotReplace(body, field.start, field.end, []byte(*replacements[key]))
			} else if field.comma >= 0 {
				body = copilotReplace(body, field.keyStart, field.comma+1, nil)
			} else {
				body = copilotReplace(body, field.keyStart, field.end, nil)
				if index > 0 {
					commaAt := fields[index-1].comma
					body = copilotReplace(body, commaAt, commaAt+1, nil)
				}
			}
			break
		}
		if !found && replacements[key] != nil {
			prefix := ""
			if len(fields) > 0 && fields[len(fields)-1].comma < 0 {
				prefix = ","
			}
			name, _ := json.Marshal(key)
			addition := []byte(prefix + "\n  " + string(name) + ": " + string(*replacements[key]) + "\n")
			body = copilotReplace(body, closeAt, closeAt, addition)
		}
	}
	_, _, _, _, err := copilotJSONC(body)
	return body, err
}

func copilotReplace(body []byte, start, end int, value []byte) []byte {
	out := make([]byte, 0, len(body)-(end-start)+len(value))
	out = append(out, body[:start]...)
	out = append(out, value...)
	return append(out, body[end:]...)
}
