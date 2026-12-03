package hook

import (
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const qwenWorkUninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`

func installedAppVersion() string {
	return resolveQwenWorkWindowsVersion(runningQwenWorkImages(), registeredQwenWorkVersion)
}

func runningQwenWorkImages() []string {
	account, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil
	}
	var sessionID uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sessionID); err != nil {
		return nil
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)

	var images []string
	seen := make(map[string]struct{})
	process := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &process); err == nil; err = windows.Process32Next(snapshot, &process) {
		if !strings.EqualFold(windows.UTF16ToString(process.ExeFile[:]), qwenWorkWindowsExecutable) {
			continue
		}
		image := qwenWorkProcessImage(process.ProcessID, sessionID, account.User.Sid)
		if image == "" {
			continue
		}
		key := strings.ToLower(image)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			images = append(images, image)
		}
	}
	if err != windows.ERROR_NO_MORE_FILES {
		return nil
	}
	return images
}

func qwenWorkProcessImage(pid, sessionID uint32, account *windows.SID) string {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(process)

	var processSession uint32
	if err := windows.ProcessIdToSessionId(pid, &processSession); err != nil || processSession != sessionID {
		return ""
	}
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return ""
	}
	defer token.Close()
	owner, err := token.GetTokenUser()
	if err != nil || !owner.User.Sid.Equals(account) {
		return ""
	}
	image := make([]uint16, 32768)
	length := uint32(len(image))
	if err := windows.QueryFullProcessImageName(process, 0, &image[0], &length); err != nil {
		return ""
	}
	return windows.UTF16ToString(image[:length])
}

func registeredQwenWorkVersion() string {
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
			if version := windowsAppVersion(root, view); version != "" {
				return version
			}
		}
	}
	return ""
}

func windowsAppVersion(root registry.Key, view uint32) string {
	key, err := registry.OpenKey(root, qwenWorkUninstallKey, registry.ENUMERATE_SUB_KEYS|view)
	if err != nil {
		return ""
	}
	defer key.Close()
	names, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return ""
	}
	for _, name := range names {
		entry, err := registry.OpenKey(root, filepath.Join(qwenWorkUninstallKey, name), registry.QUERY_VALUE|view)
		if err != nil {
			continue
		}
		displayName, _, err := entry.GetStringValue("DisplayName")
		if err != nil || displayName != "\u5343\u95ee\u529e\u516c" {
			entry.Close()
			continue
		}
		version, _, err := entry.GetStringValue("DisplayVersion")
		entry.Close()
		if version = strings.TrimSpace(version); err == nil && version != "" {
			return version
		}
	}
	return ""
}
