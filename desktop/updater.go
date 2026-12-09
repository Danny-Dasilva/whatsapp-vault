package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	githubRepo    = "Danny-Dasilva/whatsapp-vault"
	releaseAPIURL = "https://api.github.com/repos/" + githubRepo + "/releases/latest"
	zipAssetName  = "whatsapp-vault-windows.zip"
	sumsAssetName = "SHA256SUMS.txt"
)

// AppVersion is injected at build time via -ldflags="-X main.AppVersion=v1.1.0".
var AppVersion = "v1.1.0-dev"

type UpdateInfo struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	ReleaseURL      string `json:"release_url"`
	ReleaseNotes    string `json:"release_notes"`
	ZipURL          string `json:"zip_url"`
	SumsURL         string `json:"sums_url"`
	Error           string `json:"error,omitempty"`
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// CleanupOldBinary removes the renamed executable left over from a previous self-update.
func CleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = os.Remove(exe + ".old")
}

// CheckForUpdate queries GitHub Releases and compares semver against AppVersion.
func CheckForUpdate() UpdateInfo {
	info := UpdateInfo{
		CurrentVersion: AppVersion,
		LatestVersion:  AppVersion,
	}

	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodGet, releaseAPIURL, nil)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	req.Header.Set("User-Agent", "WhatsAppVault/"+AppVersion)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		info.Error = fmt.Sprintf("update check failed: %v", err)
		return info
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		info.Error = fmt.Sprintf("GitHub API returned HTTP %d", resp.StatusCode)
		return info
	}

	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		info.Error = fmt.Sprintf("parse release: %v", err)
		return info
	}

	info.LatestVersion = rel.TagName
	info.ReleaseURL = rel.HTMLURL
	info.ReleaseNotes = rel.Body
	for _, a := range rel.Assets {
		switch a.Name {
		case zipAssetName:
			info.ZipURL = a.BrowserDownloadURL
		case sumsAssetName:
			info.SumsURL = a.BrowserDownloadURL
		}
	}
	info.UpdateAvailable = isNewerSemver(rel.TagName, AppVersion) && info.ZipURL != ""
	return info
}

// ApplyUpdate downloads the latest release ZIP, verifies SHA256, updates compose/app files
// (preserving .env), refreshes Docker containers, atomically swaps WhatsAppVault.exe,
// and spawns the new version.
func ApplyUpdate(installDir string, info UpdateInfo, onProgress func(string)) error {
	if info.ZipURL == "" {
		return fmt.Errorf("release %s has no %s asset", info.LatestVersion, zipAssetName)
	}

	tmpDir, err := os.MkdirTemp("", "wa-vault-update-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	zipPath := filepath.Join(tmpDir, zipAssetName)
	onProgress(fmt.Sprintf("Downloading WhatsApp Vault %s...", info.LatestVersion))
	if err := downloadFile(info.ZipURL, zipPath); err != nil {
		return fmt.Errorf("download zip: %w", err)
	}

	if info.SumsURL != "" {
		onProgress("Verifying SHA-256 checksum...")
		sumsPath := filepath.Join(tmpDir, sumsAssetName)
		if err := downloadFile(info.SumsURL, sumsPath); err == nil {
			if err := verifyChecksum(zipPath, sumsPath, zipAssetName); err != nil {
				return fmt.Errorf("checksum verification failed: %w", err)
			}
		}
	}

	extractDir := filepath.Join(tmpDir, "extracted")
	onProgress("Extracting update bundle...")
	if err := unzipDir(zipPath, extractDir); err != nil {
		return fmt.Errorf("extract zip: %w", err)
	}

	srcRoot := unwrapSingleDir(extractDir)
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	exePath, _ = filepath.Abs(exePath)
	exeBase := filepath.Base(exePath)

	// Copy updated project files (preserving .env and staging new .exe separately)
	onProgress("Installing updated files...")
	var stagedNewExe string
	err = filepath.Walk(srcRoot, func(src string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, src)
		if err != nil || rel == "." {
			return nil
		}
		// Never overwrite user's local .env or data folder
		top := strings.Split(filepath.ToSlash(rel), "/")[0]
		if top == ".env" || top == "data" {
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		dst := filepath.Join(installDir, rel)
		if fi.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if strings.EqualFold(rel, exeBase) || strings.EqualFold(rel, "WhatsAppVault.exe") {
			stagedNewExe = filepath.Join(tmpDir, "WhatsAppVault.new.exe")
			return copyFile(src, stagedNewExe)
		}
		return copyFile(src, dst)
	})
	if err != nil {
		return fmt.Errorf("copy updated files: %w", err)
	}

	// Snapshot database before applying update (safe rollback point)
	onProgress("Creating pre-update database backup...")
	triggerPreUpdateBackup()

	// Refresh Docker backend containers (pulling fresh images or rebuilding from updated source)
	onProgress("Updating Docker backend containers...")
	if err := runComposeUp(installDir, true); err != nil {
		return fmt.Errorf("update containers: %w", err)
	}

	// Atomically swap running executable on Windows (.exe -> .exe.old, move new .exe into place)
	if stagedNewExe != "" {
		onProgress("Swapping desktop app binary and restarting...")
		oldPath := exePath + ".old"
		_ = os.Remove(oldPath)
		if err := os.Rename(exePath, oldPath); err != nil {
			return fmt.Errorf("rename running exe: %w", err)
		}
		if err := copyFile(stagedNewExe, exePath); err != nil {
			// Rollback if copy fails
			_ = os.Rename(oldPath, exePath)
			return fmt.Errorf("install new exe: %w", err)
		}
		cmd := exec.Command(exePath)
		cmd.Dir = installDir
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("relaunch updated app: %w", err)
		}
		// Give new process a moment to initialize, then exit current process
		go func() {
			time.Sleep(400 * time.Millisecond)
			os.Exit(0)
		}()
	}
	return nil
}

func isNewerSemver(latest, current string) bool {
	l := parseSemver(latest)
	c := parseSemver(current)
	for i := 0; i < 3; i++ {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	// Treat a release tag (v1.1.0) as newer than a -dev build of the same version
	return strings.Contains(current, "-dev") && !strings.Contains(latest, "-dev")
}

func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, _ := strconv.Atoi(parts[i])
		out[i] = n
	}
	return out
}

func downloadFile(url, dst string) error {
	client := &http.Client{Timeout: 5 * time.Minute}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "WhatsAppVault/"+AppVersion)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, url)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

func verifyChecksum(filePath, sumsPath, targetName string) error {
	rawSums, err := os.ReadFile(sumsPath)
	if err != nil {
		return err
	}
	var expected string
	for _, line := range strings.Split(string(rawSums), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == targetName {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return nil // asset not listed in sums
	}

	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("sha256 mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

func unzipDir(zipPath, dstDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()

	cleanRoot := filepath.Clean(dstDir) + string(os.PathSeparator)
	for _, f := range r.File {
		target := filepath.Join(dstDir, f.Name)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), cleanRoot) && filepath.Clean(target) != filepath.Clean(dstDir) {
			return fmt.Errorf("illegal zip path: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

func unwrapSingleDir(dir string) string {
	entries, err := os.ReadDir(dir)
	if err == nil && len(entries) == 1 && entries[0].IsDir() {
		return filepath.Join(dir, entries[0].Name())
	}
	return dir
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
