package install

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const copilotProfileBegin = "# >>> obs-agent-connector copilot >>>"
const copilotProfileEnd = "# <<< obs-agent-connector copilot <<<"

type copilotManagedProfile struct {
	Path           string `json:"path"`
	Original       []byte `json:"original,omitempty"`
	OriginalExists bool   `json:"originalExists"`
	Installed      []byte `json:"installed"`
	Block          []byte `json:"block"`
	BeforeBlock    []byte `json:"beforeBlock,omitempty"`
	Mode           uint32 `json:"mode,omitempty"`
}

var copilotProfileDefinition = regexp.MustCompile(`(?im)(?:^|[;\n])\s*(?:function\s+(?:global:)?copilot\b|copilot\s*\(\s*\)|alias\s+copilot(?:=|\s)|(?:Set-Alias|New-Alias)\s+(?:-Name\s+)?['"]?copilot\b)`)

func defaultCopilotProfiles(home, goos string) []string {
	if goos == "windows" {
		documents := copilotWindowsDocuments(home)
		return []string{filepath.Join(documents, "PowerShell", "profile.ps1"), filepath.Join(documents, "WindowsPowerShell", "profile.ps1")}
	}
	shell := filepath.Base(os.Getenv("SHELL"))
	if shell == "." || shell == "" {
		if goos == "darwin" {
			shell = "zsh"
		} else {
			shell = "bash"
		}
	}
	switch shell {
	case "zsh":
		profileHome := home
		currentHome, _ := os.UserHomeDir()
		if directory := os.Getenv("ZDOTDIR"); filepath.IsAbs(directory) && filepath.Clean(home) == filepath.Clean(currentHome) {
			profileHome = directory
		}
		return []string{filepath.Join(profileHome, ".zshrc")}
	case "bash":
		login := filepath.Join(home, ".bash_profile")
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			candidate := filepath.Join(home, name)
			if _, err := os.Stat(candidate); err == nil {
				login = candidate
				break
			}
		}
		return []string{filepath.Join(home, ".bashrc"), login}
	default:
		return nil
	}
}

// The OS account profile, rather than HOME/USERPROFILE, identifies whether a
// Known Folder belongs to this installation. Explicit isolated homes must never
// redirect their profile writes into the real user's Documents directory.
func copilotDocumentsForProfile(home, profile, documents string) string {
	if filepath.IsAbs(profile) && filepath.IsAbs(documents) && strings.EqualFold(filepath.Clean(home), filepath.Clean(profile)) {
		return documents
	}
	return filepath.Join(home, "Documents")
}

func prepareCopilotProfileBlocks(home, goos string, paths []string, previous []copilotManagedProfile, render func(string, []byte) (string, error)) ([]copilotManagedProfile, error) {
	if paths == nil {
		for _, entry := range previous {
			paths = append(paths, entry.Path)
		}
		if paths == nil {
			paths = defaultCopilotProfiles(home, goos)
		}
	}
	var entries []copilotManagedProfile
	seen := map[string]bool{}
	for _, path := range paths {
		if seen[filepath.Clean(path)] {
			continue
		}
		seen[filepath.Clean(path)] = true
		info, err := os.Lstat(path)
		exists := err == nil
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if exists && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			return nil, fmt.Errorf("Copilot shell profile must be a regular file: %s", path)
		}
		body, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		mode := uint32(0o600)
		if exists {
			mode = uint32(info.Mode().Perm())
		}
		baseline := body
		var beforeBlock []byte
		for _, old := range previous {
			if filepath.Clean(old.Path) != filepath.Clean(path) {
				continue
			}
			if len(old.Block) != 0 && bytes.Count(body, old.Block) == 1 {
				beforeBlock = old.Block
			} else if len(old.BeforeBlock) != 0 && bytes.Count(body, old.BeforeBlock) == 1 {
				beforeBlock = old.BeforeBlock
			}
			if bytes.Contains(body, []byte(copilotProfileBegin)) && len(beforeBlock) == 0 {
				return nil, fmt.Errorf("the managed Copilot telemetry block in %s was edited; remove its marked block before reinstalling", path)
			}
			var remove bool
			baseline, remove = restoreCopilotProfile(body, old)
			exists = exists && !remove
			break
		}
		if bytes.Contains(baseline, []byte(copilotProfileBegin)) || bytes.Contains(baseline, []byte(copilotProfileEnd)) {
			return nil, fmt.Errorf("unrecognized managed Copilot telemetry block in %s", path)
		}
		definition, err := render(path, baseline)
		if err != nil {
			return nil, err
		}
		block := []byte(copilotProfileBegin + "\n" + definition + copilotProfileEnd + "\n")
		if len(baseline) > 0 && baseline[len(baseline)-1] != '\n' {
			block = append([]byte("\n"), block...)
		}
		next := append(append([]byte(nil), baseline...), block...)
		entries = append(entries, copilotManagedProfile{Path: path, Original: baseline, OriginalExists: exists, Installed: next, Block: block, BeforeBlock: beforeBlock, Mode: mode})
	}
	return entries, nil
}

func restoreCopilotProfile(body []byte, entry copilotManagedProfile) ([]byte, bool) {
	if bytes.Equal(body, entry.Installed) {
		return entry.Original, !entry.OriginalExists
	}
	if len(entry.Block) != 0 && bytes.Count(body, entry.Block) == 1 {
		return bytes.Replace(body, entry.Block, nil, 1), false
	}
	if len(entry.BeforeBlock) != 0 && bytes.Count(body, entry.BeforeBlock) == 1 {
		next := bytes.Replace(body, entry.BeforeBlock, nil, 1)
		if bytes.Equal(next, entry.Original) {
			return entry.Original, !entry.OriginalExists
		}
		return next, false
	}
	return body, false // A subsequent edit to the managed block belongs to the user.
}

func removeCopilotProfiles(entries []copilotManagedProfile) error {
	for _, entry := range entries {
		body, err := os.ReadFile(entry.Path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		next, remove := restoreCopilotProfile(body, entry)
		if remove {
			err = os.Remove(entry.Path)
		} else if !bytes.Equal(body, next) {
			err = writeCopilotBytes(entry.Path, next, os.FileMode(entry.Mode))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
