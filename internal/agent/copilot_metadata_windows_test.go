package agent

import (
	"encoding/binary"
	"os"
	"testing"
	"time"
	"unsafe"
)

func TestCopilotWindowsPEMetadataOfficialFixture(t *testing.T) {
	path := os.Getenv("OBS_COPILOT_PE_FIXTURE")
	if path == "" {
		t.Skip("set OBS_COPILOT_PE_FIXTURE to an official native Copilot executable for read-only integration")
	}
	version, ok := copilotExecutableVersion(path)
	if !ok || !validCopilotProductVersion(version) {
		t.Fatal("official native Copilot ProductVersion not recognized", version, ok)
	}
	// This policy invocation uses the real PE reader and a probe that fails if
	// called. It proves metadata acceptance cannot execute or unpack this EXE.
	got, err := copilotCLICommandVersion(path, "windows", copilotExecutableVersion, func(string, time.Duration) (string, error) {
		t.Fatal("valid official PE metadata attempted to execute the executable")
		return "", nil
	})
	if err != nil || got != version {
		t.Fatal("metadata fast path changed the official ProductVersion", got, err)
	}
	t.Logf("Read-only official GitHub Copilot CLI ProductVersion: %s", version)
}

func TestCopilotWindowsPEMetadataUnavailable(t *testing.T) {
	if version, ok := copilotExecutableVersion(t.TempDir() + `\missing.exe`); ok || version != "" {
		t.Fatal("missing PE file produced a version", version)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if version, ok := copilotExecutableVersion(self); ok || version != "" {
		t.Fatal("generic Go test executable was identified as Copilot", version)
	}
}

func TestCopilotWindowsPEResourcePointerAndLengthBounds(t *testing.T) {
	block, other := make([]byte, 128), make([]byte, 16)
	for _, tc := range []struct {
		name    string
		block   []byte
		pointer unsafe.Pointer
		size    uint64
	}{
		{"empty", nil, nil, 1},
		{"nil", block, nil, 1},
		{"zero", block, unsafe.Pointer(&block[0]), 0},
		{"other allocation", block, unsafe.Pointer(&other[0]), 1},
		{"extends past allocation", block, unsafe.Pointer(&block[127]), 2},
		{"overflow size", block, unsafe.Pointer(&block[0]), ^uint64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := copilotVersionResourceBytes(tc.block, tc.pointer, tc.size); ok {
				t.Fatal("invalid native version pointer/length was accepted")
			}
		})
	}
	if value, ok := copilotVersionResourceBytes(block, unsafe.Pointer(&block[127]), 1); !ok || len(value) != 1 {
		t.Fatal("bounded final-byte view was rejected")
	}
	for index, char := range []uint16{'t', 'e', 's', 't', 0} {
		binary.LittleEndian.PutUint16(block[index*2:], char)
	}
	if value, ok := copilotVersionResourceUTF16(block, unsafe.Pointer(&block[0]), 5); !ok || value != "test" {
		t.Fatal("bounded UTF16 string failed", value, ok)
	}
	for _, tc := range []struct {
		pointer unsafe.Pointer
		length  uint32
	}{
		{unsafe.Pointer(&block[1]), 5},
		{unsafe.Pointer(&block[0]), ^uint32(0)},
		{unsafe.Pointer(&block[126]), 2},
		{unsafe.Pointer(&block[0]), 4}, // no NUL within the declared length
	} {
		if _, ok := copilotVersionResourceUTF16(block, tc.pointer, tc.length); ok {
			t.Fatal("invalid UTF16 resource pointer/length/termination was accepted")
		}
	}
}
