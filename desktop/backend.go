package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const vaultLocalURL = "http://127.0.0.1:8080"

func resolveInstallDir() string {
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		if fileExists(filepath.Join(dir, "docker-compose.yml")) {
			return dir
		}
	}
	if cwd, err := os.Getwd(); err == nil && fileExists(filepath.Join(cwd, "docker-compose.yml")) {
		return cwd
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, "whatsapp-vault")
		if fileExists(filepath.Join(candidate, "docker-compose.yml")) {
			return candidate
		}
	}
	if exe != "" {
		return filepath.Dir(exe)
	}
	return "."
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isVaultHealthy() bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(vaultLocalURL + "/api/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func composeFilesForHost(installDir string) []string {
	files := []string{"-f", "docker-compose.yml"}
	if fileExists(filepath.Join(installDir, "docker-compose.gpu.yml")) && hasNvidiaGPU() {
		files = append(files, "-f", "docker-compose.gpu.yml")
	}
	return files
}

func hasNvidiaGPU() bool {
	cmd := hiddenCmd("nvidia-smi")
	return cmd.Run() == nil
}

func isDockerRunning() bool {
	cmd := hiddenCmd("docker", "info")
	return cmd.Run() == nil
}

func ensureDockerRunning(onStatus func(string)) error {
	if isDockerRunning() {
		return nil
	}
	if runtime.GOOS == "windows" {
		dockerExe := filepath.Join(os.Getenv("ProgramFiles"), "Docker", "Docker", "Docker Desktop.exe")
		if fileExists(dockerExe) {
			onStatus("Starting Docker Desktop...")
			_ = exec.Command(dockerExe).Start()
			for i := 0; i < 60; i++ {
				time.Sleep(2 * time.Second)
				if isDockerRunning() {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("Docker Desktop is not running. Start Docker Desktop and reopen WhatsApp Vault.")
}

func isAutoUpdateEnabled(installDir string) bool {
	raw, err := os.ReadFile(filepath.Join(installDir, ".env"))
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "AUTO_UPDATE=") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "AUTO_UPDATE="))
			return !strings.EqualFold(val, "false") && val != "0"
		}
	}
	return true
}

func triggerPreUpdateBackup() {
	client := &http.Client{Timeout: 45 * time.Second}
	resp, err := client.Post(vaultLocalURL+"/api/backups", "application/json", nil)
	if err == nil {
		resp.Body.Close()
	}
}

func runComposeUp(installDir string, forceUpdate bool) error {
	if !fileExists(filepath.Join(installDir, "docker-compose.yml")) {
		return fmt.Errorf("docker-compose.yml not found in %s", installDir)
	}
	composeFiles := composeFilesForHost(installDir)

	if forceUpdate {
		// On auto-updates: try pulling fresh GHCR images; if pull fails (e.g. private registry),
		// force a full local rebuild so new containers and updated code ALWAYS roll out.
		pullArgs := append(append([]string{"compose"}, composeFiles...), "pull")
		pullCmd := hiddenCmd("docker", pullArgs...)
		pullCmd.Dir = installDir
		if err := pullCmd.Run(); err == nil {
			upArgs := append(append([]string{"compose"}, composeFiles...), "up", "-d", "--no-build", "--remove-orphans", "--force-recreate")
			upCmd := hiddenCmd("docker", upArgs...)
			upCmd.Dir = installDir
			if err := upCmd.Run(); err == nil {
				ensureTailscaleServe(installDir)
				return nil
			}
		}

		buildArgs := append(append([]string{"compose"}, composeFiles...), "up", "-d", "--build", "--remove-orphans", "--force-recreate")
		buildCmd := hiddenCmd("docker", buildArgs...)
		buildCmd.Dir = installDir
		if err := buildCmd.Run(); err == nil {
			ensureTailscaleServe(installDir)
			return nil
		}

		if len(composeFiles) > 2 {
			cpuCmd := hiddenCmd("docker", "compose", "-f", "docker-compose.yml", "up", "-d", "--build", "--remove-orphans", "--force-recreate")
			cpuCmd.Dir = installDir
			if err := cpuCmd.Run(); err == nil {
				ensureTailscaleServe(installDir)
				return nil
			}
		}
		return fmt.Errorf("failed to update Docker containers")
	}

	// Normal startup: fast path first, fall back to build if images aren't present locally yet
	upArgs := append(append([]string{"compose"}, composeFiles...), "up", "-d", "--no-build", "--remove-orphans")
	upCmd := hiddenCmd("docker", upArgs...)
	upCmd.Dir = installDir
	if err := upCmd.Run(); err == nil {
		ensureTailscaleServe(installDir)
		return nil
	}

	buildArgs := append(append([]string{"compose"}, composeFiles...), "up", "-d", "--build", "--remove-orphans")
	buildCmd := hiddenCmd("docker", buildArgs...)
	buildCmd.Dir = installDir
	if err := buildCmd.Run(); err == nil {
		ensureTailscaleServe(installDir)
		return nil
	}

	if len(composeFiles) > 2 {
		cpuCmd := hiddenCmd("docker", "compose", "-f", "docker-compose.yml", "up", "-d", "--build", "--remove-orphans")
		cpuCmd.Dir = installDir
		if err := cpuCmd.Run(); err == nil {
			ensureTailscaleServe(installDir)
			return nil
		}
	}
	return fmt.Errorf("failed to start Docker containers")
}

// ensureTailscaleServe guarantees HTTP :80 (and HTTPS :443 when enabled in Tailscale Admin)
// are actively proxying to 127.0.0.1:8080 inside the shared vault-api network namespace.
func ensureTailscaleServe(installDir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	httpCmd := hiddenCmdContext(ctx, "docker", "exec", "wa-vault-tailscale", "tailscale", "serve", "--bg", "--http=80", "http://127.0.0.1:8080")
	httpCmd.Dir = installDir
	_ = httpCmd.Run()

	httpsCmd := hiddenCmdContext(ctx, "docker", "exec", "wa-vault-tailscale", "tailscale", "serve", "--bg", "--https=443", "http://127.0.0.1:8080")
	httpsCmd.Dir = installDir
	_ = httpsCmd.Run()
}

func readTailscaleURLs(installDir string) (httpsURL string, ipURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := hiddenCmdContext(ctx, "docker", "exec", "wa-vault-tailscale", "tailscale", "status", "--json")
	cmd.Dir = installDir
	out, err := cmd.Output()
	if err != nil {
		return "", ""
	}
	var parsed struct {
		Self struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return "", ""
	}
	if parsed.Self.DNSName != "" {
		httpsURL = "https://" + strings.TrimSuffix(parsed.Self.DNSName, ".")
	}
	if len(parsed.Self.TailscaleIPs) > 0 {
		ipURL = "http://" + parsed.Self.TailscaleIPs[0]
	}
	return httpsURL, ipURL
}
