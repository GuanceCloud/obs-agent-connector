package hook

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const qwenWorkUninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`

func installedAppVersion() string {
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
