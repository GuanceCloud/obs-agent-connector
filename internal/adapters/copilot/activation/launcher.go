package activation

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
)

// ChildEnvironment never changes os.Environ or the calling Shell. Descendants
// of the launched runtime can still inherit these values.
func ChildEnvironment(inherited []string, managed map[string]string) ([]string, error) {
	if managed["COPILOT_OTEL_ENABLED"] == "false" {
		return append([]string(nil), inherited...), nil
	}
	values := map[string]string{}
	for _, entry := range inherited {
		separator := strings.IndexByte(entry, '=')
		// Windows stores per-drive working directories as =C:=C:\path.
		// Split these at the second equals sign so distinct drives survive.
		if strings.HasPrefix(entry, "=") {
			if next := strings.IndexByte(entry[1:], '='); next >= 0 {
				separator = next + 1
			}
		}
		if separator >= 0 {
			key, value := entry[:separator], entry[separator+1:]
			if runtime.GOOS == "windows" {
				key = strings.ToUpper(key)
			}
			values[key] = value
		}
	}
	for _, signal := range []string{"", "TRACES_", "METRICS_", "LOGS_"} {
		for _, field := range []string{"ENDPOINT", "PROTOCOL", "CERTIFICATE", "HEADERS"} {
			delete(values, "OTEL_EXPORTER_OTLP_"+signal+field)
		}
	}
	delete(values, "COPILOT_OTEL_ENDPOINT")
	delete(values, "COPILOT_OTEL_PROTOCOL")
	for key, value := range managed {
		if !allowedEnvironment[key] || strings.ContainsAny(value, "\x00\r\n") {
			return nil, errors.New("invalid Copilot child environment")
		}
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(values))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result, nil
}

type launchExec func(path string, args, env []string) int

func launch(path, surface string, args, inherited []string, stderr io.Writer, execute launchExec, fallback ...string) int {
	c, err := Load(path)
	if err != nil {
		original := ""
		if len(fallback) > 0 {
			original = fallback[0]
		}
		if original == "" {
			original = recordedFallback(path, surface)
		}
		if original != "" && filepath.IsAbs(original) && !strings.ContainsAny(original, "\x00\r\n") && !isSelfTarget(original) {
			fmt.Fprintln(stderr, "Copilot activation could not be loaded; starting the recorded executable without injected connector settings.")
			return execute(original, args, append([]string(nil), inherited...))
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	var target *Target
	switch surface {
	case "cli":
		if c.Target != copilottarget.CLI {
			fmt.Fprintln(stderr, "Copilot integration target does not match the CLI entry point")
			return 1
		}
		target = c.CLI
	case "harness":
		if c.Target != copilottarget.VSCode {
			fmt.Fprintln(stderr, "Copilot integration target does not match the VS Code entry point")
			return 1
		}
		target = c.Harness
	default:
		fmt.Fprintln(stderr, "invalid Copilot launch surface")
		return 1
	}
	if target == nil {
		fmt.Fprintln(stderr, "this Copilot entry point is not configured; reinstall", c.Target)
		return 1
	}
	if isSelfTarget(target.Path) {
		fmt.Fprintln(stderr, "Copilot activation cannot launch the connector recursively")
		return 1
	}
	env := append([]string(nil), inherited...)
	if c.Environment["COPILOT_OTEL_ENABLED"] == "true" {
		digest, err := targetDigest(target.Path)
		if err != nil || digest != target.SHA256 {
			fmt.Fprintln(stderr, "Copilot executable changed or could not be verified; starting without injected connector settings. Run update "+c.Target+" to refresh its activation.")
		} else {
			env, err = ChildEnvironment(inherited, c.Environment)
			if err != nil {
				fmt.Fprintln(stderr, "Copilot activation failed; starting with the original environment.")
				env = append([]string(nil), inherited...)
			}
		}
	}
	return execute(target.Path, args, env)
}

// RunCLI is an internal launcher, not a business Hook or collector.
func RunCLI(args []string) int {
	fs := flag.NewFlagSet("internal copilot-launch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	path := fs.String("activation", "", "Private Copilot activation file")
	surface := fs.String("surface", "cli", "Copilot entry point")
	fallback := fs.String("fallback", "", "Recorded CLI executable for activation failure")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *path == "" {
		fmt.Fprintln(os.Stderr, "a Copilot activation file is required")
		return 2
	}
	return launch(*path, *surface, fs.Args(), os.Environ(), os.Stderr, executeTarget, *fallback)
}

// RuntimeShim uses the same compiled connector copied to a managed filename.
// Only the sibling private activation file selects the actual native runtime.
func RuntimeShim(args []string) int {
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot locate Copilot runtime activation")
		return 1
	}
	return launch(filepath.Join(filepath.Dir(executable), "activation.json"), "harness", args, os.Environ(), os.Stderr, executeTarget)
}
func IsRuntimeShim(path string) bool {
	name := filepath.Base(path)
	return name == RuntimeShimName || name == RuntimeShimName+".exe"
}

func isSelfTarget(path string) bool {
	self, _ := os.Executable()
	resolvedSelf, _ := filepath.EvalSymlinks(self)
	resolvedTarget, _ := filepath.EvalSymlinks(path)
	return resolvedSelf != "" && resolvedSelf == resolvedTarget
}

// The ownership receipt holds non-secret fallback paths independently from the
// private exporter document. No arbitrary PATH lookup is used after failure.
func recordedFallback(activationPath, surface string) string {
	if surface != "cli" && surface != "harness" {
		return ""
	}
	path := filepath.Join(filepath.Dir(activationPath), "registration.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxConfigBytes {
		return ""
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil || len(body) > MaxConfigBytes {
		return ""
	}
	var receipt struct {
		Version           int
		Target            string
		ActivationVersion int
		ActivationFile    string
		CLICommand        string
		HarnessCommand    string
	}
	if json.Unmarshal(body, &receipt) != nil || receipt.Version != 2 || receipt.ActivationVersion != SchemaVersion || filepath.Clean(receipt.ActivationFile) != filepath.Clean(activationPath) {
		return ""
	}
	if surface == "cli" {
		if receipt.Target != copilottarget.CLI {
			return ""
		}
		return receipt.CLICommand
	}
	if receipt.Target != copilottarget.VSCode {
		return ""
	}
	return receipt.HarnessCommand
}
