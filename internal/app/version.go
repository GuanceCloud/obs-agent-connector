package app

import (
	"encoding/json"
	"flag"
	"fmt"
	agent "github.com/GuanceCloud/obs-agent-connector/internal/agent"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func showVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	offline := fs.Bool("offline", false, "Skip remote release check")
	updateNow := fs.Bool("u", false, "Update obs-agent-connector to the latest release")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unrecognized version arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *offline && *updateNow {
		return fmt.Errorf("version -u cannot be combined with --offline")
	}

	rows := [][2]string{
		{"Version", version},
		{"Platform", runtime.GOOS + "/" + runtime.GOARCH},
	}

	cfg, cfgPath, cfgErr := loadConnectorConfig()
	if cfgErr == nil && cfgPath != "" && strings.TrimSpace(cfg.DownloadBaseURL) != "" {
		rows = append(rows, [2]string{"Download Base", cfg.DownloadBaseURL})
	}

	if *offline {
		if cfgErr != nil {
			rows = append(rows, [2]string{"Config", fmt.Sprintf("unavailable (%v)", cfgErr)})
		} else if cfgPath != "" {
			rows = append(rows, [2]string{"Config", agent.DisplayPath(cfgPath)})
		}
		printDetails(rows)
		return nil
	}

	release, err := fetchLatestRelease(cfg)
	if err != nil {
		if *updateNow {
			return fmt.Errorf("self-update failed to check latest release: %w", err)
		}
		rows = append(rows, [2]string{"Latest Release", fmt.Sprintf("unavailable (%v)", err)})
		printDetails(rows)
		return nil
	}

	rows = append(rows,
		[2]string{"Latest Release", release.TagName},
		[2]string{"Release Page", release.HTMLURL},
	)

	if version == release.TagName {
		rows = append(rows, [2]string{"Status", "up to date"})
		printDetails(rows)
		return nil
	}

	comparison, ok := compareReleaseVersions(version, release.TagName)
	if ok && comparison >= 0 {
		rows = append(rows, [2]string{"Status", "up to date"})
		printDetails(rows)
		return nil
	}

	rows = append(rows, [2]string{"Status", "update available"})
	command, note, err := buildSelfUpdateCommand(release.TagName, cfg)
	if err != nil {
		if *updateNow {
			return fmt.Errorf("self-update is unavailable: %w", err)
		}
		rows = append(rows, [2]string{"Update Command", fmt.Sprintf("unavailable (%v)", err)})
		printDetails(rows)
		return nil
	}

	if *updateNow {
		printDetails(rows)
		printSingleDetail("Action", "self-update")
		if err := runSelfUpdateCommand(command); err != nil {
			return fmt.Errorf("self-update failed: %w", err)
		}
		printSingleDetail("Result", "completed")
		return nil
	}

	rows = append(rows, [2]string{"Update Command", command})
	if note != "" {
		rows = append(rows, [2]string{"Note", note})
	}
	printDetails(rows, "Update Command")

	return nil
}

func runSelfUpdateCommand(command string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", command)
	} else {
		cmd = exec.Command("sh", "-c", command)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func fetchLatestRelease(cfg connectorConfig) (githubRelease, error) {
	if repo, ok := githubReleaseRepo(cfg.DownloadBaseURL); ok {
		return fetchLatestGitHubRelease(repo)
	}

	metadataURL := latestMetadataURL(cfg)
	if metadataURL == "" {
		return githubRelease{}, fmt.Errorf("download_base_url is not configured")
	}

	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodGet, metadataURL, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("User-Agent", appName)

	resp, err := client.Do(req)
	if err != nil {
		return githubRelease{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return githubRelease{}, fmt.Errorf("latest metadata is not reachable: %s", metadataURL)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return githubRelease{}, err
	}
	tag := strings.TrimSpace(string(body))
	release := githubRelease{TagName: tag}
	if release.TagName == "" {
		return githubRelease{}, fmt.Errorf("latest metadata is empty")
	}
	if release.HTMLURL == "" {
		release.HTMLURL = strings.TrimRight(cfg.DownloadBaseURL, "/") + "/"
	}
	return release, nil
}

func fetchLatestGitHubRelease(repo string) (githubRelease, error) {
	apiURL := "https://api.github.com/repos/" + repo + "/releases/latest"
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("User-Agent", appName)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		return githubRelease{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return githubRelease{}, fmt.Errorf("latest GitHub release is not reachable: %s", apiURL)
	}

	var payload struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return githubRelease{}, err
	}
	if strings.TrimSpace(payload.TagName) == "" {
		return githubRelease{}, fmt.Errorf("latest GitHub release is empty")
	}
	return githubRelease{
		TagName: strings.TrimSpace(payload.TagName),
		HTMLURL: strings.TrimSpace(payload.HTMLURL),
	}, nil
}

func githubReleaseRepo(downloadBase string) (string, bool) {
	downloadBase = strings.TrimSpace(downloadBase)
	if downloadBase == "" {
		return "", false
	}
	parsed, err := url.Parse(downloadBase)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Host, "github.com") {
		return "", false
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 5 {
		return "", false
	}
	if parts[2] != "releases" || parts[3] != "download" {
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

func compareReleaseVersions(current string, latest string) (int, bool) {
	currentParts, ok := parseVersionParts(current)
	if !ok {
		return 0, false
	}
	latestParts, ok := parseVersionParts(latest)
	if !ok {
		return 0, false
	}

	maxLen := len(currentParts)
	if len(latestParts) > maxLen {
		maxLen = len(latestParts)
	}

	for i := 0; i < maxLen; i++ {
		currentValue := 0
		latestValue := 0
		if i < len(currentParts) {
			currentValue = currentParts[i]
		}
		if i < len(latestParts) {
			latestValue = latestParts[i]
		}
		switch {
		case currentValue < latestValue:
			return -1, true
		case currentValue > latestValue:
			return 1, true
		}
	}

	return 0, true
}

func parseVersionParts(value string) ([]int, bool) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(value, "v"))
	if trimmed == "" || trimmed == "dev" {
		return nil, false
	}

	segments := strings.Split(trimmed, ".")
	parts := make([]int, 0, len(segments))
	for _, segment := range segments {
		if segment == "" {
			return nil, false
		}
		digits := takeLeadingDigits(segment)
		if digits == "" {
			return nil, false
		}
		number, err := strconv.Atoi(digits)
		if err != nil {
			return nil, false
		}
		parts = append(parts, number)
	}
	return parts, true
}

func takeLeadingDigits(value string) string {
	var builder strings.Builder
	for _, r := range value {
		if r < '0' || r > '9' {
			break
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

func buildSelfUpdateCommand(tag string, cfg connectorConfig) (string, string, error) {
	if strings.TrimSpace(cfg.DownloadBaseURL) == "" {
		return "", "", fmt.Errorf("download_base_url is not configured")
	}

	executablePath, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	executablePath, err = filepath.EvalSymlinks(executablePath)
	if err != nil {
		return "", "", err
	}

	installDir := filepath.Dir(executablePath)
	configPath, err := connectorConfigPath()
	if err != nil {
		return "", "", err
	}
	configDir := filepath.Dir(configPath)
	downloadBase := strings.TrimRight(cfg.DownloadBaseURL, "/")
	if repo, ok := githubReleaseRepo(cfg.DownloadBaseURL); ok {
		downloadBase = "https://github.com/" + repo + "/releases/download/" + tag
	}

	if runtime.GOOS == "windows" {
		command := fmt.Sprintf(
			"powershell -ExecutionPolicy Bypass -Command \"$installer = Join-Path $env:TEMP 'obs-agent-connector-install.ps1'; Invoke-WebRequest -Uri %s -OutFile $installer; & $installer -BinaryOnly -Version %s -InstallDir %s -DownloadBaseUrl %s -ConfigDir %s\"",
			powershellSingleQuote(downloadBase+"/install.ps1?v="+url.QueryEscape(tag)),
			powershellSingleQuote(tag),
			powershellSingleQuote(installDir),
			powershellSingleQuote(downloadBase),
			powershellSingleQuote(configDir),
		)
		return command, "", nil
	}

	installerPath := "/tmp/obs-agent-connector-install.sh"
	command := fmt.Sprintf(
		"curl -fsSL -o %s %s && sh %s --binary-only --version %s --install-dir %s --download-base-url %s --config-dir %s",
		shellQuote(installerPath),
		shellQuote(downloadBase+"/install.sh?v="+url.QueryEscape(tag)),
		shellQuote(installerPath),
		shellQuote(tag),
		shellQuote(installDir),
		shellQuote(downloadBase),
		shellQuote(configDir),
	)
	return command, "If the current install directory requires elevated permissions, run the command with suitable privileges.", nil
}

func releaseAssetNames() (packageName string, binaryName string, extension string, err error) {
	switch runtime.GOOS {
	case "darwin", "linux":
		binaryName = fmt.Sprintf("%s-%s-%s", appName, runtime.GOOS, runtime.GOARCH)
		extension = ".tar.gz"
		return binaryName + extension, binaryName, extension, nil
	case "windows":
		binaryName = fmt.Sprintf("%s-%s-%s.exe", appName, runtime.GOOS, runtime.GOARCH)
		extension = ".zip"
		return strings.TrimSuffix(binaryName, ".exe") + extension, binaryName, extension, nil
	default:
		return "", "", "", fmt.Errorf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
}
