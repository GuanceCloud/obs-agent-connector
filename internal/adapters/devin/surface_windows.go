package devin

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func processInfo(pid int) process {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return process{}
	}
	defer windows.CloseHandle(h)
	var info windows.PROCESS_BASIC_INFORMATION
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil) != nil {
		return process{}
	}
	buffer := make([]uint16, 32768)
	length := uint32(len(buffer))
	if windows.QueryFullProcessImageName(h, 0, &buffer[0], &length) != nil {
		return process{}
	}
	return process{windows.UTF16ToString(buffer[:length]), int(info.InheritedFromUniqueProcessId)}
}

// Image identity alone cannot distinguish a client from a shared daemon.
func acpPipes(int, int) bool { return false }
