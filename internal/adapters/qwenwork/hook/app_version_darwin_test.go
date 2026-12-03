package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestMacAppVersion(t *testing.T) {
	const bundleID = "cn.qwenwork.desktop.mac"
	systemApps, userApps := t.TempDir(), t.TempDir()
	dirs := []string{systemApps, userApps}
	writePlist := func(dir, identifier, version string) {
		t.Helper()
		contents := filepath.Join(dir, "QwenWorkCN.app", "Contents")
		if err := os.MkdirAll(contents, 0700); err != nil {
			t.Fatal(err)
		}
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>%s</string>
<key>CFBundleShortVersionString</key><string>%s</string>
</dict></plist>`, identifier, version)
		if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePlist(systemApps, "other.app", "9.9.9")
	writePlist(userApps, bundleID, " ")
	if got := macAppVersion(dirs); got != "" {
		t.Fatalf("invalid bundles returned %q", got)
	}
	writePlist(userApps, bundleID, "2.3.4")
	if got := macAppVersion(dirs); got != "2.3.4" {
		t.Fatalf("user app version = %q", got)
	}
	writePlist(systemApps, bundleID, "2.4.0")
	if got := macAppVersion(dirs); got != "2.4.0" {
		t.Fatalf("system app version = %q", got)
	}
}
