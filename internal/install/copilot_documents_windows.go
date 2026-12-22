//go:build windows

package install

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func copilotWindowsDocuments(home string) string {
	profile, err := windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DONT_VERIFY)
	if err != nil || !strings.EqualFold(filepath.Clean(home), filepath.Clean(profile)) {
		return filepath.Join(home, "Documents")
	}
	// DONT_VERIFY only queries the configured location; it does not create or
	// repair a redirected directory during installation planning.
	documents, err := windows.KnownFolderPath(windows.FOLDERID_Documents, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return filepath.Join(home, "Documents")
	}
	return copilotDocumentsForProfile(home, profile, documents)
}
