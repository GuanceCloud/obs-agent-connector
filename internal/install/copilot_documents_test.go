package install

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestCopilotWindowsDocumentsRedirectRequiresMatchingAccountProfile(t *testing.T) {
	home := t.TempDir()
	redirected := filepath.Join(home, "OneDrive", "Documents")
	if got := copilotDocumentsForProfile(home, home, redirected); got != redirected {
		t.Fatal("matching Windows account did not use its redirected Documents", got)
	}
	for _, tc := range []struct{ profile, documents string }{
		{t.TempDir(), redirected},
		{"", redirected},
		{home, "relative-documents"},
		{home, ""},
	} {
		if got := copilotDocumentsForProfile(home, tc.profile, tc.documents); got != filepath.Join(home, "Documents") {
			t.Fatal("isolated profile escaped into another account or relative folder", got)
		}
	}
	if runtime.GOOS != "windows" {
		want := []string{filepath.Join(home, "Documents", "PowerShell", "profile.ps1"), filepath.Join(home, "Documents", "WindowsPowerShell", "profile.ps1")}
		if got := defaultCopilotProfiles(home, "windows"); !reflect.DeepEqual(got, want) {
			t.Fatal("simulated Windows planning consulted the host's real folders", got)
		}
	}
}

func TestCopilotVSCodeSettingsIgnoreRelativeConfigRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	other := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, other)
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, filepath.Join(other, "Code", "User", "settings.json"), []byte("{}"))
	for _, tc := range []struct{ goos, variable, base string }{
		{"linux", "XDG_CONFIG_HOME", filepath.Join(home, ".config")},
		{"windows", "APPDATA", filepath.Join(home, "AppData", "Roaming")},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			t.Setenv(tc.variable, relative)
			want := filepath.Join(tc.base, "Code", "User", "settings.json")
			writeCopilotTestFile(t, want, []byte("{}"))
			if got := CopilotVSCodeSettingsFiles(home, tc.goos); len(got) != 1 || got[0] != want {
				t.Fatal("relative environment redirected settings outside the selected home", got)
			}
		})
	}
}
