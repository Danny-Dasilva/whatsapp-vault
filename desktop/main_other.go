//go:build !windows

package main

import (
	"fmt"
	"os/exec"
	"runtime"
)

func main() {
	CleanupOldBinary()
	installDir := resolveInstallDir()
	fmt.Printf("WhatsApp Vault %s (install dir: %s)\n", AppVersion, installDir)
	if !isVaultHealthy() {
		_ = runComposeUp(installDir, false)
	}
	info := CheckForUpdate()
	if info.UpdateAvailable {
		fmt.Printf("Update available: %s -> %s (%s)\n", info.CurrentVersion, info.LatestVersion, info.ReleaseURL)
	}
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", vaultLocalURL).Start()
	} else {
		_ = exec.Command("xdg-open", vaultLocalURL).Start()
	}
}
