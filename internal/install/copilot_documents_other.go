//go:build !windows

package install

import "path/filepath"

// Simulated Windows plans on another OS never consult its real user folders.
func copilotWindowsDocuments(home string) string {
	return filepath.Join(home, "Documents")
}
