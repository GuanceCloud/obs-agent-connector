package agent

import (
	"errors"
	"testing"
	"time"
)

func TestCopilotProductMetadataRequiresExplicitProductAndValidVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []copilotVersionResource
		want    string
	}{
		{"official", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127"}}, "1.0.127"},
		{"prerelease", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.128-unstable.r123+build.1"}}, "1.0.128-unstable.r123+build.1"},
		{"same translations", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127"}, {"GitHub Copilot CLI", "1.0.127"}}, "1.0.127"},
		{"runtime version is not CLI", []copilotVersionResource{{"Bun", "99.0.0"}}, ""},
		{"different product", []copilotVersionResource{{"Microsoft Copilot", "99.0.0"}}, ""},
		{"no metadata", nil, ""},
		{"missing product version", []copilotVersionResource{{ProductName: "GitHub Copilot CLI"}}, ""},
		{"four parts", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127.0"}}, ""},
		{"embedded version", []copilotVersionResource{{"GitHub Copilot CLI", "release 1.0.127"}}, ""},
		{"empty prerelease identifier", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127-a..b"}}, ""},
		{"zero-prefixed prerelease", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127-01"}}, ""},
		{"overflow", []copilotVersionResource{{"GitHub Copilot CLI", "99999999999999999999999.0.0"}}, ""},
		{"conflicting translations", []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127"}, {"GitHub Copilot CLI", "1.0.128"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := copilotVersionFromResources(tc.entries)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("unexpected metadata selection: %q, %t", got, ok)
			}
		})
	}
}

func TestCopilotCLIMetadataFastPathAndFallbackBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, goos, command string
		metadata            []copilotVersionResource
		wantBudget          time.Duration
		wantMetadataCalls   int
	}{
		{"native metadata avoids execution", "windows", `C:\tools\copilot.exe`, []copilotVersionResource{{"GitHub Copilot CLI", "1.0.127"}}, 0, 1},
		{"missing native metadata", "windows", `C:\tools\copilot.EXE`, nil, 120 * time.Second, 1},
		{"runtime metadata fallback", "windows", `C:\tools\copilot.exe`, []copilotVersionResource{{"Bun", "99.0.0"}}, 120 * time.Second, 1},
		{"VSCode batch stays short", "windows", `C:\tools\code.cmd`, nil, 5 * time.Second, 0},
		{"macOS unchanged", "darwin", "/tools/copilot", nil, 5 * time.Second, 0},
		{"Linux unchanged", "linux", "/tools/copilot", nil, 5 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadataCalls, probeCalls := 0, 0
			result, err := copilotCLICommandVersion(tc.command, tc.goos, func(command string) (string, bool) {
				metadataCalls++
				if command != tc.command {
					t.Fatal("metadata read a different command")
				}
				return copilotVersionFromResources(tc.metadata)
			}, func(command string, budget time.Duration) (string, error) {
				probeCalls++
				if tc.wantBudget == 0 || command != tc.command || budget != tc.wantBudget {
					t.Fatalf("unexpected execution or timeout budget: %s, %s", command, budget)
				}
				return "1.0.127", nil
			})
			wantProbes := 1
			if tc.wantBudget == 0 {
				wantProbes = 0
			}
			if err != nil || result != "1.0.127" || metadataCalls != tc.wantMetadataCalls || probeCalls != wantProbes {
				t.Fatalf("unexpected version path: version=%q err=%v metadata=%d probe=%d", result, err, metadataCalls, probeCalls)
			}
		})
	}
	failure := errors.New("synthetic bounded probe timeout")
	_, err := copilotCLICommandVersion(`C:\tools\copilot.exe`, "windows", func(string) (string, bool) {
		return "", false
	}, func(string, time.Duration) (string, error) { return "", failure })
	if !errors.Is(err, failure) {
		t.Fatal("native metadata miss hid the actual probe failure", err)
	}
}
