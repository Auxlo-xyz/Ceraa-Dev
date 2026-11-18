package tool

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"ceraa/internal/paths"
)

// This file owns getting a browser binary onto the host and starting it: find
// one already installed, else one previously downloaded, else download it. The
// browser process is started the same way either way, with the environment the
// tool computes, and announces its debugger endpoint on stderr.

// browserSharedLibDirs is a test seam for extra candidates. Production paths
// come from browserConventionalLibDirs, derived from the process environment,
// because this list used to name one absolute path from one machine: every
// other host still failed with the loader error the list existed to prevent.
var browserSharedLibDirs []string

// browserConventionalLibDirs are the places the browser's shared libraries are
// documented to live when the host does not install them system-wide: a
// managed directory beside the downloaded browser, and the home-local unpack
// the runbook uses (apt-get download + dpkg-deb -x, no root).
//
// Both are derived from CERAA_HOME and HOME rather than written out as one
// absolute path, so a fresh install anywhere can use the same convention. A
// directory that is not there is skipped by browserLibraryPath.
func browserConventionalLibDirs() []string {
	dirs := []string{filepath.Join(browserDownloadDir(), "libs")}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return dirs
	}
	for _, arch := range []string{"x86_64-linux-gnu", "aarch64-linux-gnu"} {
		dirs = append(dirs, filepath.Join(home, ".local", "chrome-libs", "root", "usr", "lib", arch))
	}
	return dirs
}

// browserLaunchEnv is the environment the browser is launched with: this
// process's, plus the library directories below. Passing it explicitly rather
// than inheriting is what makes the browser's dependencies a property of the
// code instead of a property of whoever typed the start command.
//
// Any inherited LD_LIBRARY_PATH is dropped rather than kept alongside. The
// loader takes the first entry matching a name, so appending a second one puts
// ours second and it is ignored, silently, which is the same invisible failure
// this whole change exists to remove.
func browserLaunchEnv() []string {
	libs := browserLibraryPath()
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "LD_LIBRARY_PATH=") || strings.HasPrefix(entry, "GODEBUG=") {
			// GODEBUG too: a bot running under gctrace diagnostics must not
			// pass that into browser helpers or any go child this layer spawns.
			continue
		}
		env = append(env, entry)
	}
	if libs != "" {
		env = append(env, "LD_LIBRARY_PATH="+libs)
	}
	return env
}

// browserLibraryPath builds LD_LIBRARY_PATH for the browser: whatever the
// operator configured, then any known local directory that exists, then what
// this process already had. Order matters, because the loader takes the first
// directory that satisfies a name, so the configured path has to lead.
func browserLibraryPath() string {
	var dirs []string
	seen := make(map[string]bool)
	add := func(dir string) {
		if dir == "" || seen[dir] {
			return
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	for _, dir := range filepath.SplitList(os.Getenv("CERAA_BROWSER_LD_LIBRARY_PATH")) {
		add(dir)
	}
	for _, dir := range browserSharedLibDirs {
		add(dir)
	}
	for _, dir := range browserConventionalLibDirs() {
		add(dir)
	}
	for _, dir := range filepath.SplitList(os.Getenv("LD_LIBRARY_PATH")) {
		add(dir)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// browserLibraryHint turns a loader failure into something actionable. The raw
// error names a missing library and stops there, so an operator reads it as the
// machine lacking the library rather than as the launch not being told where
// they are.
func browserLibraryHint(err error) string {
	msg := err.Error()
	if !strings.Contains(msg, "error while loading shared libraries") {
		return ""
	}
	return " (the browser needs shared libraries this host does not install system-wide; " +
		"set CERAA_BROWSER_LD_LIBRARY_PATH or unpack them into " +
		filepath.Join(browserDownloadDir(), "libs") + ")"
}

// resolveBrowserBinary returns a usable browser, preferring one already on the
// host over downloading a private copy.
func resolveBrowserBinary(ctx context.Context) (string, error) {
	for _, candidate := range systemBrowserCandidates {
		if path, ok := executableExists(candidate); ok {
			return path, nil
		}
	}
	if path, ok := downloadedBrowserPath(); ok {
		return path, nil
	}
	binary, err := downloadBrowser(ctx)
	if err != nil {
		return "", fmt.Errorf("no browser found on this host and downloading one failed: %w", err)
	}
	return binary, nil
}

// systemBrowserCandidates are checked in order. The packaged Google Chrome path
// comes first because it is the most common single-package install; the rest
// cover the usual names and locations.
var systemBrowserCandidates = []string{
	"/opt/google/chrome/chrome",
	"/usr/bin/google-chrome",
	"/usr/bin/google-chrome-stable",
	"/usr/bin/chromium",
	"/usr/bin/chromium-browser",
	"/snap/bin/chromium",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
}

// executableExists resolves a candidate only when it is a runnable file, so a
// dangling symlink or an unreadable path is skipped rather than launched.
func executableExists(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", false
	}
	if info.Mode().Perm()&0o111 == 0 {
		return "", false
	}
	return path, true
}

// browserDownloadDir keeps the browser binary with the rest of Ceraa's data.
func browserDownloadDir() string {
	return filepath.Join(paths.DataDir(), "browser")
}

// browserPlatform is the chrome-for-testing download platform for this host.
func browserPlatform() string {
	switch {
	case runtime.GOOS == "linux":
		return "linux64"
	case runtime.GOOS == "darwin" && runtime.GOARCH == "arm64":
		return "mac-arm64"
	case runtime.GOOS == "darwin":
		return "mac-x64"
	default:
		return "win64"
	}
}

// browserBinaryInDir is the main executable a downloaded archive unpacks to,
// per platform.
func browserBinaryInDir(root, platform string) string {
	switch platform {
	case "linux64":
		return filepath.Join(root, "chrome-linux64", "chrome")
	case "mac-arm64":
		return filepath.Join(root, "chrome-mac-arm64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing")
	case "mac-x64":
		return filepath.Join(root, "chrome-mac-x64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing")
	case "win64":
		return filepath.Join(root, "chrome-win64", "chrome.exe")
	}
	return ""
}

// downloadedBrowserPath reports a browser a previous download left behind,
// without starting a new download. It recognizes this fetcher's layout and the
// older layout the first downloader used, so an existing install keeps working
// across the swap.
func downloadedBrowserPath() (string, bool) {
	dir := browserDownloadDir()
	platform := browserPlatform()
	matches, _ := filepath.Glob(filepath.Join(dir, "cft-*"))
	for i := len(matches) - 1; i >= 0; i-- {
		if path, ok := executableExists(browserBinaryInDir(matches[i], platform)); ok {
			return path, true
		}
	}
	// Legacy layouts from the earlier fetchers, tried newest-guess first:
	// the nested chrome-linux/chrome layout, the cft-style nested layout,
	// and a flat chrome sitting at the top of the directory. The flat
	// layout previously fell through every candidate, so a host holding a
	// perfectly good downloaded browser was told "no browser found" and
	// pushed into a fresh download.
	var legacy []string
	switch {
	case runtime.GOOS == "linux":
		legacy = []string{
			filepath.Join("chrome-linux", "chrome"),
			filepath.Join("chrome-linux64", "chrome"),
			"chrome",
		}
	case runtime.GOOS == "darwin":
		legacy = []string{
			filepath.Join("chrome-mac", "Chromium.app", "Contents", "MacOS", "Chromium"),
			"Chromium",
		}
	}
	legacyDirs, _ := filepath.Glob(filepath.Join(dir, "chromium-*"))
	for i := len(legacyDirs) - 1; i >= 0; i-- {
		for _, rel := range legacy {
			if path, ok := executableExists(filepath.Join(legacyDirs[i], rel)); ok {
				return path, true
			}
		}
	}
	return "", false
}

// downloadBrowser fetches the stable chrome-for-testing build for this host
// and unpacks it under the download directory.
func downloadBrowser(ctx context.Context) (string, error) {
	platform := browserPlatform()
	known, err := latestChromeForTesting(ctx)
	if err != nil {
		return "", err
	}
	url := ""
	for _, entry := range known.downloads {
		if entry.Platform == platform {
			url = entry.URL
			break
		}
	}
	if url == "" {
		return "", fmt.Errorf("no chrome-for-testing download listed for %s", platform)
	}
	dir := browserDownloadDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create browser download dir: %w", err)
	}
	zipPath := filepath.Join(dir, "cft-"+known.version+".zip")
	if err := downloadToFile(ctx, url, zipPath); err != nil {
		return "", fmt.Errorf("download %s: %w", url, err)
	}
	root := filepath.Join(dir, "cft-"+known.version)
	if err := unzipArchive(zipPath, root); err != nil {
		return "", fmt.Errorf("unpack browser: %w", err)
	}
	// The archive has served its purpose once unpacked; it is a few hundred
	// megabytes of disk on a box that does not have that to spare.
	_ = os.Remove(zipPath)
	binary := browserBinaryInDir(root, platform)
	if binary == "" {
		return "", errors.New("downloaded archive has no browser binary for this platform")
	}
	if err := os.Chmod(binary, 0o755); err != nil {
		return "", fmt.Errorf("mark browser executable: %w", err)
	}
	return binary, nil
}

// cftDownload is one artifact entry from the chrome-for-testing index.
type cftDownload struct {
	Platform string
	URL      string
}

type cftVersion struct {
	version   string
	downloads []cftDownload
}

// latestChromeForTesting reads the stable channel's download list.
func latestChromeForTesting(ctx context.Context) (cftVersion, error) {
	metaURL := "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return cftVersion{}, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return cftVersion{}, fmt.Errorf("read the browser download index: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return cftVersion{}, fmt.Errorf("the browser download index answered %d", response.StatusCode)
	}
	var meta struct {
		Channels map[string]struct {
			Version   string          `json:"version"`
			Downloads json.RawMessage `json:"downloads"`
		} `json:"channels"`
	}
	if err := json.NewDecoder(response.Body).Decode(&meta); err != nil {
		return cftVersion{}, fmt.Errorf("parse the browser download index: %w", err)
	}
	stable, ok := meta.Channels["Stable"]
	if !ok {
		return cftVersion{}, errors.New("the browser download index has no stable channel")
	}
	entries, err := parseCFTDownloads(stable.Downloads)
	if err != nil {
		return cftVersion{}, fmt.Errorf("parse the browser download index: %w", err)
	}
	return cftVersion{version: stable.Version, downloads: entries}, nil
}

// parseCFTDownloads accepts both shapes the chrome-for-testing index has
// published: the original flat list of {platform,url} entries, and the object
// keyed by artifact name (chrome, chromedriver, ...) the index later moved to,
// which the flat-only reader rejected and so broke every fresh install. The
// browser's own entries lead the result, so the platform search that follows
// finds chrome even when the object also lists chromedriver and friends.
func parseCFTDownloads(raw json.RawMessage) ([]cftDownload, error) {
	var flat []cftDownload
	if err := json.Unmarshal(raw, &flat); err == nil {
		return flat, nil
	}
	var byArtifact map[string][]cftDownload
	if err := json.Unmarshal(raw, &byArtifact); err != nil {
		return nil, errors.New("unrecognised downloads shape")
	}
	out := append([]cftDownload{}, byArtifact["chrome"]...)
	names := make([]string, 0, len(byArtifact))
	for name := range byArtifact {
		if name != "chrome" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		out = append(out, byArtifact[name]...)
	}
	return out, nil
}

// downloadToFile streams a URL to a file without holding it in memory.
func downloadToFile(ctx context.Context, url, path string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %d", response.StatusCode)
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(file, response.Body)
	return err
}

// unzipArchive extracts a zip archive, refusing entries that would escape the
// destination.
func unzipArchive(archivePath, destDir string) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, entry := range reader.File {
		name := filepath.Clean(entry.Name)
		if strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
			continue
		}
		target := filepath.Join(destDir, name)
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		source, err := entry.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, entry.Mode())
		if err != nil {
			source.Close()
			return err
		}
		_, err = io.Copy(out, source)
		source.Close()
		out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// startBrowserProcess launches the browser headless with a throwaway profile
// and returns the process plus the debugger endpoint it prints on stderr.
func startBrowserProcess(ctx context.Context, binary string) (*exec.Cmd, string, string, error) {
	profileDir, err := os.MkdirTemp("", "ceraa-chrome-")
	if err != nil {
		return nil, "", "", fmt.Errorf("create browser profile: %w", err)
	}
	args := []string{
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"about:blank",
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = browserLaunchEnv()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, "", "", err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, "", "", fmt.Errorf("start %s: %w%s", binary, err, browserLibraryHint(err))
	}
	wsURL, err := waitForDevToolsURL(ctx, stderr)
	if err != nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		_ = os.RemoveAll(profileDir)
		return nil, "", "", err
	}
	return cmd, wsURL, profileDir, nil
}

// waitForDevToolsURL reads the browser's stderr until it announces its
// debugger endpoint, which a successful headless start always does.
func waitForDevToolsURL(ctx context.Context, stderr io.Reader) (string, error) {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	found := make(chan string, 1)
	failed := make(chan error, 1)
	go func() {
		for scanner.Scan() {
			line := scanner.Text()
			if i := strings.Index(line, "DevTools listening on"); i >= 0 {
				fields := strings.Fields(line[i:])
				if len(fields) >= 2 {
					found <- fields[1]
					return
				}
			}
		}
		failed <- errors.New("the browser exited before announcing its debugger endpoint")
	}()
	select {
	case ws := <-found:
		return ws, nil
	case err := <-failed:
		return "", err
	case <-ctx.Done():
		return "", fmt.Errorf("timed out waiting for the browser's debugger endpoint: %w", ctx.Err())
	}
}
