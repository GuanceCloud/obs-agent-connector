package hook

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func installedAppVersion() string {
	appDirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil {
		appDirs = append(appDirs, filepath.Join(home, "Applications"))
	}
	return macAppVersion(appDirs)
}

func macAppVersion(appDirs []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, dir := range appDirs {
		plist := filepath.Join(dir, "QwenWorkCN.app", "Contents", "Info.plist")
		if info, err := os.Lstat(plist); err != nil || !info.Mode().IsRegular() || info.Size() > 64*1024 {
			continue
		}
		data, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-convert", "json", "-o", "-", "--", plist).Output()
		if err != nil {
			continue
		}
		var bundle struct {
			Identifier string `json:"CFBundleIdentifier"`
			Version    string `json:"CFBundleShortVersionString"`
		}
		if json.Unmarshal(data, &bundle) == nil && bundle.Identifier == "cn.qwenwork.desktop.mac" {
			if version := strings.TrimSpace(bundle.Version); version != "" {
				return version
			}
		}
	}
	return ""
}
