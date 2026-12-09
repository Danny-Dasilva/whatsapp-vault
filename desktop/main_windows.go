//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"github.com/jchv/go-webview2"
)

const splashHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8" />
<title>WhatsApp Vault</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  html, body {
    -webkit-font-smoothing: antialiased;
    text-rendering: optimizeLegibility;
  }
  body {
    font-family: "Segoe UI Variable Text", "Segoe UI Variable", "Segoe UI", -apple-system, BlinkMacSystemFont, system-ui, sans-serif;
    background: #0b141a;
    color: #e9edef;
    height: 100vh;
    display: flex;
    align-items: center;
    justify-content: center;
    user-select: none;
  }
  .card {
    background: #111b21;
    border: 1px solid #222e35;
    border-radius: 16px;
    padding: 36px 40px;
    width: 440px;
    text-align: center;
    box-shadow: 0 20px 50px rgba(0,0,0,0.45);
  }
  .logo {
    width: 68px;
    height: 68px;
    display: inline-block;
    margin-bottom: 14px;
  }
  h1 { font-size: 22px; font-weight: 700; letter-spacing: -0.01em; margin-bottom: 6px; }
  .ver { font-size: 12px; color: #8696a0; margin-bottom: 22px; }
  .spinner {
    width: 28px;
    height: 28px;
    border: 3px solid #222e35;
    border-top-color: #00a884;
    border-radius: 50%;
    margin: 0 auto 14px;
    animation: spin 0.9s linear infinite;
  }
  @keyframes spin { to { transform: rotate(360deg); } }
  #status { font-size: 14px; color: #d1d7db; min-height: 20px; }
  #err { font-size: 13px; color: #f15c6d; margin-top: 12px; display: none; }
</style>
</head>
<body>
  <div class="card">
    <div class="logo">
      <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512" width="68" height="68">
        <defs><linearGradient id="bg" x1="0%" y1="0%" x2="100%" y2="100%"><stop offset="0%" stop-color="#00d2a0"/><stop offset="100%" stop-color="#006652"/></linearGradient></defs>
        <rect x="20" y="20" width="472" height="472" rx="112" fill="url(#bg)"/>
        <path d="M256 96 C158 96 84 166 84 252 C84 287 97 319 119 345 L96 416 L171 395 C197 406 226 412 256 412 C354 412 428 342 428 252 C428 166 354 96 256 96 Z" fill="#ffffff"/>
        <path d="M214 236 V206 C214 182 232 164 256 164 C280 164 298 182 298 206 V236" fill="none" stroke="#008069" stroke-width="22" stroke-linecap="round"/>
        <rect x="184" y="232" width="144" height="114" rx="24" fill="#008069"/>
        <circle cx="256" cy="278" r="17" fill="#ffffff"/><rect x="248" y="286" width="16" height="32" rx="8" fill="#ffffff"/>
      </svg>
    </div>
    <h1>WhatsApp Vault</h1>
    <div class="ver" id="ver">Starting...</div>
    <div class="spinner" id="spin"></div>
    <div id="status">Connecting to local vault backend...</div>
    <div id="err"></div>
  </div>
</body>
</html>`

// Injected into the loaded vault-api UI so desktop auto-update controls appear natively in the app.
const desktopBridgeInitJS = `
(function() {
  if (window.__waVaultDesktopInit) return;
  window.__waVaultDesktopInit = true;
  window.__waVaultIsDesktop = true;

  function ensureBanner() {
    var existing = document.getElementById("wv-desktop-update-bar");
    if (existing) return existing;
    var bar = document.createElement("div");
    bar.id = "wv-desktop-update-bar";
    bar.style.cssText = "display:none;background:#0d3b2e;border-bottom:1px solid #00a884;color:#e9edef;padding:8px 14px;font-size:13px;align-items:center;justify-content:space-between;gap:12px;";
    bar.innerHTML = '<span id="wv-update-msg"></span><span style="display:flex;gap:8px;align-items:center;"><button id="wv-update-now" style="background:#00a884;color:#0b141a;border:none;border-radius:14px;padding:5px 12px;font-weight:700;cursor:pointer;">Update & Restart</button><button id="wv-update-later" style="background:transparent;color:#8696a0;border:1px solid #2a3942;border-radius:14px;padding:5px 10px;cursor:pointer;">Later</button></span>';
    document.body.insertBefore(bar, document.body.firstChild);
    document.getElementById("wv-update-later").onclick = function() { bar.style.display = "none"; };
    document.getElementById("wv-update-now").onclick = async function() {
      var btn = document.getElementById("wv-update-now");
      btn.disabled = true;
      btn.textContent = "Updating...";
      try {
        var res = await window.vaultApplyUpdate();
        if (res && res.error) {
          document.getElementById("wv-update-msg").textContent = "Update failed: " + res.error;
          btn.disabled = false;
          btn.textContent = "Retry Update";
        }
      } catch (e) {
        document.getElementById("wv-update-msg").textContent = "Update failed: " + e;
        btn.disabled = false;
        btn.textContent = "Retry Update";
      }
    };
    return bar;
  }

  window.__waVaultUpdateProgress = function(msg) {
    var bar = ensureBanner();
    bar.style.display = "flex";
    var el = document.getElementById("wv-update-msg");
    if (el) el.textContent = msg;
  };

  window.__waVaultShowUpdate = function(info) {
    if (!info || !info.update_available) return;
    var bar = ensureBanner();
    bar.style.display = "flex";
    document.getElementById("wv-update-msg").textContent =
      "New version available: " + info.latest_version + " (current: " + info.current_version + ")";
  };

  window.addEventListener("DOMContentLoaded", function() {
    var header = document.querySelector("header");
    if (!header || document.getElementById("wv-check-updates-btn")) return;
    var btn = document.createElement("button");
    btn.id = "wv-check-updates-btn";
    btn.type = "button";
    btn.className = "secondary";
    btn.style.cssText = "font-size:12px;padding:6px 10px;";
    btn.textContent = "Updates";
    btn.onclick = async function() {
      btn.textContent = "Checking...";
      try {
        var info = await window.vaultCheckUpdate();
        if (info && info.update_available) {
          window.__waVaultShowUpdate(info);
          btn.textContent = "Update: " + info.latest_version;
        } else if (info && info.error) {
          btn.textContent = "Check failed";
          setTimeout(function() { btn.textContent = "Updates"; }, 3000);
        } else {
          btn.textContent = "Up to date (" + (info ? info.current_version : "") + ")";
          setTimeout(function() { btn.textContent = "Updates"; }, 3000);
        }
      } catch (e) {
        btn.textContent = "Updates";
      }
    };
    header.appendChild(btn);

    // Check automatically once UI finishes loading
    if (typeof window.vaultCheckUpdate === "function") {
      window.vaultCheckUpdate().then(function(info) {
        if (info && info.update_available) {
          window.__waVaultShowUpdate(info);
          btn.textContent = "Update: " + info.latest_version;
        }
      }).catch(function() {});
    }
  });
})();
`

func main() {
	enableHighDPI()
	CleanupOldBinary()
	installDir := resolveInstallDir()

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title:  "WhatsApp Vault (" + AppVersion + ")",
			Width:  1280,
			Height: 840,
			Center: true,
		},
	})
	if w == nil {
		// Fallback if WebView2 runtime is missing on an older Windows machine
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", vaultLocalURL).Start()
		return
	}
	defer w.Destroy()
	applyNativeWindowChrome(w.Window())

	var (
		mu             sync.Mutex
		latestUpdate   UpdateInfo
		updateInFlight bool
	)

	setSplashStatus := func(msg string) {
		b, _ := json.Marshal(msg)
		w.Dispatch(func() {
			w.Eval(fmt.Sprintf(`(function(){var e=document.getElementById("status");if(e)e.textContent=%s;})();`, string(b)))
		})
	}
	setSplashError := func(msg string) {
		b, _ := json.Marshal(msg)
		w.Dispatch(func() {
			w.Eval(fmt.Sprintf(`(function(){var s=document.getElementById("spin");if(s)s.style.display="none";var e=document.getElementById("err");if(e){e.style.display="block";e.textContent=%s;}})();`, string(b)))
		})
	}

	_ = w.Bind("vaultGetDesktopInfo", func() map[string]string {
		tsHTTPS, tsIP := readTailscaleURLs(installDir)
		return map[string]string{
			"version":         AppVersion,
			"install_dir":     installDir,
			"tailscale_https": tsHTTPS,
			"tailscale_ip":    tsIP,
		}
	})

	_ = w.Bind("vaultCheckUpdate", func() UpdateInfo {
		info := CheckForUpdate()
		mu.Lock()
		latestUpdate = info
		mu.Unlock()
		return info
	})

	_ = w.Bind("vaultApplyUpdate", func() map[string]string {
		mu.Lock()
		if updateInFlight {
			mu.Unlock()
			return map[string]string{"status": "already_updating"}
		}
		info := latestUpdate
		updateInFlight = true
		mu.Unlock()

		if !info.UpdateAvailable {
			info = CheckForUpdate()
		}
		if !info.UpdateAvailable {
			mu.Lock()
			updateInFlight = false
			mu.Unlock()
			return map[string]string{"status": "up_to_date"}
		}

		err := ApplyUpdate(installDir, info, func(step string) {
			b, _ := json.Marshal(step)
			w.Dispatch(func() {
				w.Eval(fmt.Sprintf(`if(window.__waVaultUpdateProgress)window.__waVaultUpdateProgress(%s);`, string(b)))
			})
		})
		mu.Lock()
		updateInFlight = false
		mu.Unlock()
		if err != nil {
			return map[string]string{"error": err.Error()}
		}
		return map[string]string{"status": "restarting"}
	})

	w.Init(desktopBridgeInitJS)
	w.SetHtml(splashHTML)
	w.Dispatch(func() {
		b, _ := json.Marshal(AppVersion)
		w.Eval(fmt.Sprintf(`(function(){var v=document.getElementById("ver");if(v)v.textContent=%s;})();`, string(b)))
	})

	// Background startup: ensure Docker + containers are running, then open Vault UI inside this desktop window
	go func() {
		if !isVaultHealthy() {
			setSplashStatus("Checking Docker Desktop...")
			if err := ensureDockerRunning(setSplashStatus); err != nil {
				setSplashError(err.Error())
				return
			}
			setSplashStatus("Starting WhatsApp Vault containers...")
			if err := runComposeUp(installDir, false); err != nil {
				setSplashError("Could not start containers: " + err.Error())
				return
			}
			setSplashStatus("Waiting for WhatsApp Vault backend...")
			ready := false
			for i := 0; i < 45; i++ {
				if isVaultHealthy() {
					ready = true
					break
				}
				time.Sleep(2 * time.Second)
			}
			if !ready {
				setSplashError("Backend did not respond on 127.0.0.1:8080. Run install.bat to check Docker logs.")
				return
			}
		}

		w.Dispatch(func() {
			w.Navigate(vaultLocalURL)
		})

		runUpdateCheck := func() {
			info := CheckForUpdate()
			mu.Lock()
			latestUpdate = info
			already := updateInFlight
			mu.Unlock()
			if !info.UpdateAvailable || already {
				return
			}
			raw, _ := json.Marshal(info)
			w.Dispatch(func() {
				w.Eval(fmt.Sprintf(`if(window.__waVaultShowUpdate)window.__waVaultShowUpdate(%s);`, string(raw)))
			})
			if isAutoUpdateEnabled(installDir) {
				mu.Lock()
				if updateInFlight {
					mu.Unlock()
					return
				}
				updateInFlight = true
				mu.Unlock()
				err := ApplyUpdate(installDir, info, func(step string) {
					b, _ := json.Marshal("Auto-update " + info.LatestVersion + ": " + step)
					w.Dispatch(func() {
						w.Eval(fmt.Sprintf(`if(window.__waVaultUpdateProgress)window.__waVaultUpdateProgress(%s);`, string(b)))
					})
				})
				mu.Lock()
				updateInFlight = false
				mu.Unlock()
				if err != nil {
					b, _ := json.Marshal("Auto-update error: " + err.Error())
					w.Dispatch(func() {
						w.Eval(fmt.Sprintf(`if(window.__waVaultUpdateProgress)window.__waVaultUpdateProgress(%s);`, string(b)))
					})
				}
			}
		}

		// Check automatically shortly after launch and every 30 minutes for remote push updates
		time.Sleep(15 * time.Second)
		runUpdateCheck()
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			runUpdateCheck()
		}
	}()

	w.Run()
}
