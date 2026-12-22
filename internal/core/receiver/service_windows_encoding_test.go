package receiver

import (
	"encoding/binary"
	"encoding/xml"
	"strings"
	"testing"
	"unicode/utf16"
)

func decodedServiceDefinition(t *testing.T, platform string, body []byte) string {
	t.Helper()
	if platform != "windows" {
		return string(body)
	}
	if len(body) < 2 || body[0] != 0xff || body[1] != 0xfe || len(body)%2 != 0 {
		t.Fatal("Windows task definition is not BOM-prefixed UTF-16LE")
	}
	units := make([]uint16, (len(body)-2)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(body[2+i*2:])
	}
	return string(utf16.Decode(units))
}

func TestWindowsTaskDefinitionUTF16PreservesUnicode(t *testing.T) {
	s, _ := testUserService(t, "windows")
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	p.executable = "C:\\München & tools\\café 🚀\\obs-agent-connector.exe"
	p.config = "C:\\München\\réception 🚀\\config.json"
	p.connectorConfig = "C:\\München\\privé & settings\\connector.json"
	body, err := s.definition(p)
	if err != nil {
		t.Fatal(err)
	}
	decoded := decodedServiceDefinition(t, "windows", body)
	if !strings.HasPrefix(decoded, `<?xml version="1.0" encoding="UTF-16"?>`) {
		t.Fatal("Windows task declaration does not match its UTF-16 encoding")
	}
	var task struct {
		Actions struct {
			Exec struct {
				Command   string
				Arguments string
			}
		}
	}
	text := strings.Replace(decoded, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	if err := xml.Unmarshal([]byte(text), &task); err != nil {
		t.Fatal(err)
	}
	if task.Actions.Exec.Command != p.executable {
		t.Fatalf("Unicode executable path changed: %q", task.Actions.Exec.Command)
	}
	want := "receiver run --config " + quoteWindowsServiceArg(p.config) + " --connector-config " + quoteWindowsServiceArg(p.connectorConfig)
	if task.Actions.Exec.Arguments != want {
		t.Fatalf("Unicode task arguments changed: %q", task.Actions.Exec.Arguments)
	}
}
