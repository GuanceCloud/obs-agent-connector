package agent

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	maxCopilotVersionResourceBytes = 1 << 20
	maxCopilotVersionTranslations  = 32
	maxCopilotVersionStringChars   = 4096
)

func copilotExecutableVersion(command string) (string, bool) {
	var zero windows.Handle
	size, err := windows.GetFileVersionInfoSize(command, &zero)
	if err != nil || size == 0 || size > maxCopilotVersionResourceBytes {
		return "", false
	}
	block := make([]byte, size)
	if windows.GetFileVersionInfo(command, 0, size, unsafe.Pointer(&block[0])) != nil {
		return "", false
	}
	pointer, length, ok := copilotVersionQuery(block, `\VarFileInfo\Translation`)
	if !ok || length == 0 || length%4 != 0 || length > maxCopilotVersionTranslations*4 {
		return "", false
	}
	translations, ok := copilotVersionResourceBytes(block, pointer, uint64(length))
	if !ok {
		return "", false
	}
	entries := make([]copilotVersionResource, 0, length/4)
	for offset := 0; offset < len(translations); offset += 4 {
		language := binary.LittleEndian.Uint16(translations[offset:])
		codepage := binary.LittleEndian.Uint16(translations[offset+2:])
		prefix := fmt.Sprintf(`\StringFileInfo\%04x%04x\`, language, codepage)
		name, nameOK := copilotVersionResourceString(block, prefix+"ProductName")
		version, versionOK := copilotVersionResourceString(block, prefix+"ProductVersion")
		if nameOK && name == "GitHub Copilot CLI" && !versionOK {
			return "", false
		}
		if nameOK && versionOK {
			entries = append(entries, copilotVersionResource{ProductName: name, ProductVersion: version})
		}
	}
	runtime.KeepAlive(block)
	return copilotVersionFromResources(entries)
}

func copilotVersionQuery(block []byte, key string) (unsafe.Pointer, uint32, bool) {
	if len(block) == 0 || len(block) > maxCopilotVersionResourceBytes {
		return nil, 0, false
	}
	var pointer unsafe.Pointer
	var length uint32
	err := windows.VerQueryValue(unsafe.Pointer(&block[0]), key, unsafe.Pointer(&pointer), &length)
	runtime.KeepAlive(block)
	return pointer, length, err == nil && pointer != nil
}

func copilotVersionResourceBytes(block []byte, pointer unsafe.Pointer, size uint64) ([]byte, bool) {
	if len(block) == 0 || pointer == nil || size == 0 || size > uint64(len(block)) {
		return nil, false
	}
	base := uintptr(unsafe.Pointer(&block[0]))
	address := uintptr(pointer)
	if address < base || uint64(address-base) > uint64(len(block))-size {
		return nil, false
	}
	// Convert only after bounding the native pointer and length to this Go
	// allocation. Never follow an unbounded UTF16 pointer from a PE resource.
	return unsafe.Slice((*byte)(pointer), int(size)), true
}

func copilotVersionResourceString(block []byte, key string) (string, bool) {
	pointer, length, ok := copilotVersionQuery(block, key)
	if !ok {
		return "", false
	}
	return copilotVersionResourceUTF16(block, pointer, length)
}

func copilotVersionResourceUTF16(block []byte, pointer unsafe.Pointer, length uint32) (string, bool) {
	if length == 0 || length > maxCopilotVersionStringChars || uintptr(pointer)%unsafe.Alignof(uint16(0)) != 0 {
		return "", false
	}
	if _, ok := copilotVersionResourceBytes(block, pointer, uint64(length)*2); !ok {
		return "", false
	}
	value := unsafe.Slice((*uint16)(pointer), int(length))
	terminated := false
	for _, unit := range value {
		if unit == 0 {
			terminated = true
			break
		}
	}
	if !terminated {
		return "", false
	}
	text := windows.UTF16ToString(value)
	runtime.KeepAlive(block)
	return text, true
}
