# ==============================================================================
# WhatsApp Vault - Bulletproof Windows Installer (Windows 10/11, PowerShell 5.1+)
# Double-click install.bat, or run:
#   powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\setup.ps1
# ==============================================================================

# Compatible with fresh Windows PowerShell 5.1 (avoid NativeCommandError on stderr)
$ErrorActionPreference = "Continue"
$ProgressPreference = "SilentlyContinue"
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
} catch {}

function Invoke-Quiet {
    param(
        [Parameter(Mandatory = $true)][string]$FilePath,
        [string[]]$ArgumentList = @()
    )
    $prev = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & $FilePath @ArgumentList 1>$null 2>$null
        return ($LASTEXITCODE -eq 0)
    } catch {
        return $false
    } finally {
        $ErrorActionPreference = $prev
    }
}

function Add-DockerToPath {
    $dockerBin = Join-Path $env:ProgramFiles "Docker\Docker\resources\bin"
    if ((Test-Path $dockerBin) -and ($env:PATH -notlike "*$dockerBin*")) {
        $env:PATH = "$dockerBin;$env:PATH"
    }
}

function Test-DockerReady {
    Add-DockerToPath
    if (-not (Get-Command "docker" -ErrorAction SilentlyContinue)) {
        return $false
    }
    return (Invoke-Quiet -FilePath "docker" -ArgumentList @("info"))
}

Write-Host "`n====================================================" -ForegroundColor Cyan
Write-Host "  WhatsApp Vault - Windows Installer" -ForegroundColor Cyan
Write-Host "====================================================`n" -ForegroundColor Cyan

# Ensure we are in the repo/bundle root directory
$scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$rootDir = Split-Path -Parent $scriptDir
Set-Location $rootDir

Add-DockerToPath

# 1. Check WSL 2 on fresh Windows machines (needed by Docker Desktop)
if (Get-Command "wsl" -ErrorAction SilentlyContinue) {
    $wslOk = Invoke-Quiet -FilePath "wsl" -ArgumentList @("--status")
    if (-not $wslOk) {
        Write-Host "[!] Windows Subsystem for Linux (WSL 2) does not appear to be enabled yet." -ForegroundColor Yellow
        $ansWsl = Read-Host "Enable WSL 2 now (required for Docker Desktop)? [Y/n]"
        if ([string]::IsNullOrWhiteSpace($ansWsl) -or $ansWsl -match "^[Yy]") {
            Write-Host "[i] Enabling WSL 2 (approve the Windows Administrator prompt if shown)..." -ForegroundColor Cyan
            try {
                Start-Process -FilePath "wsl.exe" -ArgumentList "--install", "--no-distribution" -Verb RunAs -Wait
                Write-Host "[i] WSL 2 setup ran. If Windows asks for a restart, reboot once and then double-click install.bat again." -ForegroundColor Yellow
            } catch {
                Write-Host "[!] Could not auto-enable WSL 2. You can enable it manually by running 'wsl --install' in an Administrator PowerShell." -ForegroundColor Yellow
            }
        }
    }
}

# 2. Check / auto-install / auto-start Docker Desktop
$dockerExe = Join-Path $env:ProgramFiles "Docker\Docker\Docker Desktop.exe"
$hasDockerCmd = [bool](Get-Command "docker" -ErrorAction SilentlyContinue)
$hasDockerApp = Test-Path $dockerExe

if (-not $hasDockerCmd -and -not $hasDockerApp) {
    Write-Host "[!] Docker Desktop is required and is not installed on this PC yet." -ForegroundColor Yellow
    if (Get-Command "winget" -ErrorAction SilentlyContinue) {
        $ans = Read-Host "Install Docker Desktop automatically now using winget? [Y/n]"
        if ([string]::IsNullOrWhiteSpace($ans) -or $ans -match "^[Yy]") {
            Write-Host "[i] Installing Docker Desktop (this usually takes 2-4 minutes)..." -ForegroundColor Cyan
            & winget install -e --id Docker.DockerDesktop --accept-package-agreements --accept-source-agreements
            Add-DockerToPath
            $hasDockerApp = Test-Path $dockerExe
            if (-not $hasDockerApp) {
                Write-Host "`n[i] Docker Desktop installation finished. Please reboot if Windows prompted you, open Docker Desktop once, then double-click install.bat again." -ForegroundColor Yellow
                exit 0
            }
        } else {
            Write-Host "Install Docker Desktop from: https://www.docker.com/products/docker-desktop/" -ForegroundColor Yellow
            Write-Host "Then open Docker Desktop and double-click install.bat again." -ForegroundColor Yellow
            exit 1
        }
    } else {
        Write-Host "Please install Docker Desktop from: https://www.docker.com/products/docker-desktop/" -ForegroundColor Yellow
        Write-Host "Then open Docker Desktop and double-click install.bat again." -ForegroundColor Yellow
        exit 1
    }
}

if (-not (Test-DockerReady)) {
    if (Test-Path $dockerExe) {
        Write-Host "[i] Docker Desktop is not running yet - starting it automatically..." -ForegroundColor Cyan
        Write-Host "    (If a Docker Desktop welcome/terms window pops up, click 'Accept' and 'Skip' sign-in.)" -ForegroundColor Yellow
        Start-Process -FilePath $dockerExe
        $ready = $false
        for ($i = 1; $i -le 90; $i++) {
            Start-Sleep -Seconds 2
            if (Test-DockerReady) {
                $ready = $true
                break
            }
            if ($i % 5 -eq 0) {
                $elapsed = $i * 2
                Write-Host "    Waiting for Docker engine... (${elapsed}s elapsed)" -ForegroundColor Gray
            }
        }
        if (-not $ready) {
            Write-Host "`n[ERROR] Docker Desktop did not finish starting within 3 minutes." -ForegroundColor Red
            Write-Host "Wait until the Docker Desktop window says 'Engine running' (bottom-left green icon), then double-click install.bat again." -ForegroundColor Yellow
            exit 1
        }
    } else {
        Write-Host "`n[ERROR] Docker CLI was found, but the Docker daemon is not running." -ForegroundColor Red
        Write-Host "Please open Docker Desktop, wait until it says 'Engine running', then double-click install.bat again." -ForegroundColor Yellow
        exit 1
    }
}
Write-Host "[ok] Docker Desktop is running." -ForegroundColor Green

# 3. Auto-detect NVIDIA GPU for containerized Ollama acceleration
$composeFiles = @("-f", "docker-compose.yml")
if ((Get-Command "nvidia-smi" -ErrorAction SilentlyContinue) -and (Invoke-Quiet -FilePath "nvidia-smi")) {
    $composeFiles += @("-f", "docker-compose.gpu.yml")
    Write-Host "[ok] NVIDIA GPU detected - enabling GPU acceleration for EmbeddingGemma 2 & Granite 4 Micro." -ForegroundColor Green
} else {
    Write-Host "[i] Running Ollama on CPU (EmbeddingGemma 2 runs smoothly on CPU too)." -ForegroundColor Yellow
}

# 4. First-time configuration (.env + Windows storage directories)
if (-not (Test-Path ".env")) {
    Copy-Item ".env.example" ".env"

    # Default outside Downloads/ so cleaning Downloads never deletes your WhatsApp archive
    $defaultData = "C:/WhatsAppVault"
    Write-Host ""
    $userData = Read-Host "1) Storage folder for WhatsApp messages & media (e.g. D:\WhatsAppVault) [Enter for C:\WhatsAppVault]"
    if ([string]::IsNullOrWhiteSpace($userData)) {
        $userData = $defaultData
    } else {
        $userData = $userData.Trim().Trim('"').TrimEnd("\", "/") -replace "\\", "/"
        if ($userData -match "^[A-Za-z]:$") {
            $userData = "$userData/WhatsAppVault"
        }
    }

    $winPath = $userData -replace "/", "\"
    foreach ($sub in @("postgres", "media", "backups", "ollama", "tailscale", "qr", "import")) {
        New-Item -ItemType Directory -Force -Path (Join-Path $winPath $sub) | Out-Null
    }

    Write-Host ""
    Write-Host "2) Tailscale Auth Key (optional - lets your phone browse & stream media privately over Tailscale HTTPS):" -ForegroundColor Cyan
    Write-Host "   Create a key at: https://login.tailscale.com/admin/settings/keys" -ForegroundColor Gray
    Write-Host "   (Tip: turn ON 'Pre-approved', keep 'Ephemeral' OFF. Press Enter to skip for local-only.)" -ForegroundColor Gray
    $tsKey = Read-Host "   Paste TS_AUTHKEY (tskey-auth-...) or press Enter to skip"

    $envContent = Get-Content ".env" -Raw
    $envContent = $envContent -replace "(?m)^VAULT_DATA_DIR=.*$", "VAULT_DATA_DIR=$userData"

    $randPass = -join ((48..57) + (65..90) + (97..122) | Get-Random -Count 24 | ForEach-Object { [char]$_ })
    $envContent = $envContent -replace "(?m)^POSTGRES_PASSWORD=.*$", "POSTGRES_PASSWORD=$randPass"

    if (-not [string]::IsNullOrWhiteSpace($tsKey)) {
        $cleanKey = $tsKey.Trim()
        $envContent = $envContent -replace "(?m)^TS_AUTHKEY=.*$", "TS_AUTHKEY=$cleanKey"
        $envContent = $envContent -replace "(?m)^COMPOSE_PROFILES=.*$", "COMPOSE_PROFILES=tailscale"
        Write-Host "[ok] Tailscale Serve container enabled." -ForegroundColor Green
    } else {
        Write-Host "[i] Skipping Tailscale for now (you can add TS_AUTHKEY & COMPOSE_PROFILES=tailscale to .env anytime)." -ForegroundColor Yellow
    }

    Set-Content -Path ".env" -Value $envContent -NoNewline
    Write-Host "[ok] Saved .env (all WhatsApp data stored at: $winPath)" -ForegroundColor Green
} else {
    Write-Host "[ok] Using existing .env configuration." -ForegroundColor Green
    $existingEnv = Get-Content ".env" -Raw
    if ($existingEnv -match "(?m)^VAULT_DATA_DIR=(.+)$") {
        $winPath = $Matches[1].Trim().Trim('"') -replace "/", "\"
        foreach ($sub in @("postgres", "media", "backups", "ollama", "tailscale", "qr", "import")) {
            New-Item -ItemType Directory -Force -Path (Join-Path $winPath $sub) | Out-Null
        }
    }
}

# 5. Pull images with LIVE progress bars; if GHCR is private, build fresh from bundled source
Write-Host "`n[i] Downloading Docker images (first run pulls ~4 GB for Ollama + Postgres; progress shown below)..." -ForegroundColor Cyan
& docker compose @composeFiles pull
$pullOk = ($LASTEXITCODE -eq 0)

Write-Host "`n[i] Starting WhatsApp Vault containers..." -ForegroundColor Cyan
if ($pullOk) {
    & docker compose @composeFiles up -d --no-build --remove-orphans
    $upOk = ($LASTEXITCODE -eq 0)
} else {
    $upOk = $false
}

if (-not $upOk) {
    Write-Host "`n[i] Building latest app containers from bundled source (~1-2 min)..." -ForegroundColor Yellow
    & docker compose @composeFiles up -d --build --remove-orphans
    if ($LASTEXITCODE -ne 0 -and $composeFiles.Count -gt 2) {
        Write-Host "`n[!] NVIDIA GPU passthrough failed in Docker - retrying in CPU mode..." -ForegroundColor Yellow
        $composeFiles = @("-f", "docker-compose.yml")
        & docker compose @composeFiles up -d --build --remove-orphans
    }
    if ($LASTEXITCODE -ne 0) {
        Write-Host "`n[ERROR] Docker Compose failed to start (exit code $LASTEXITCODE)." -ForegroundColor Red
        Write-Host "Container status:" -ForegroundColor Yellow
        & docker compose @composeFiles ps -a
        exit 1
    }
}

# 6. Auto-discover containerized Tailscale URLs, configure HTTP + HTTPS Serve, and wire deep-links
$tsUrl = ""
$tsIpUrl = ""
$tsHttpsOk = $false
$envNow = Get-Content ".env" -Raw
if ($envNow -match "(?m)^COMPOSE_PROFILES=.*tailscale") {
    Write-Host "`n[i] Waiting for Tailscale container to join your tailnet..." -ForegroundColor Cyan
    for ($i = 0; $i -lt 30; $i++) {
        Start-Sleep -Seconds 2
        try {
            $rawStatus = & docker exec wa-vault-tailscale tailscale status --json 2>$null
            if ($LASTEXITCODE -eq 0 -and $rawStatus) {
                $statusJson = ($rawStatus -join "`n") | ConvertFrom-Json
                if ($statusJson.Self.TailscaleIPs -and $statusJson.Self.TailscaleIPs.Count -gt 0) {
                    $tsIpUrl = "http://$($statusJson.Self.TailscaleIPs[0])"
                }
                if ($statusJson.Self.DNSName) {
                    $dns = $statusJson.Self.DNSName.TrimEnd(".")
                    $tsUrl = "https://$dns"
                    break
                }
            }
        } catch {
            # still booting
        }
    }

    if ($tsUrl -or $tsIpUrl) {
        # Ensure HTTP :80 works even when HTTPS Certificates are disabled in Tailscale Admin,
        # and also enable HTTPS :443 when Tailscale HTTPS Certificates are turned on.
        Write-Host "[i] Configuring Tailscale Serve routing..." -ForegroundColor Cyan
        $null = Invoke-Quiet -FilePath "docker" -ArgumentList @("exec", "wa-vault-tailscale", "tailscale", "serve", "--bg", "--http=80", "http://127.0.0.1:8080")
        $tsHttpsOk = Invoke-Quiet -FilePath "docker" -ArgumentList @("exec", "wa-vault-tailscale", "tailscale", "serve", "--bg", "--https=443", "http://127.0.0.1:8080")

        $effectiveUrl = if ($tsHttpsOk -and $tsUrl) { $tsUrl } elseif ($tsIpUrl) { $tsIpUrl } else { $tsUrl }
        $envNow = $envNow -replace "(?m)^TAILSCALE_BASE_URL=.*$", "TAILSCALE_BASE_URL=$effectiveUrl"
        Set-Content -Path ".env" -Value $envNow -NoNewline

        if ($tsHttpsOk -and $tsUrl) {
            Write-Host "[ok] Tailscale HTTPS ready: $tsUrl" -ForegroundColor Green
        } else {
            Write-Host "[!] Tailscale HTTPS Certificates are not enabled yet in Tailscale Admin -> DNS." -ForegroundColor Yellow
            Write-Host "    Enable HTTPS at https://login.tailscale.com/admin/dns for https://*.ts.net" -ForegroundColor Yellow
        }
        if ($tsIpUrl) {
            Write-Host "[ok] Tailscale HTTP/IP ready: $tsIpUrl (works immediately on any Tailscale device)" -ForegroundColor Green
        }

        # Recreate vault-api + wa-bridge + tailscale together so tailscale attaches to the new vault-api network namespace
        & docker compose @composeFiles up -d --no-build --force-recreate vault-api wa-bridge tailscale
        if ($LASTEXITCODE -ne 0) {
            & docker compose @composeFiles up -d --build --force-recreate vault-api wa-bridge tailscale
        }
        Start-Sleep -Seconds 3
        $null = Invoke-Quiet -FilePath "docker" -ArgumentList @("exec", "wa-vault-tailscale", "tailscale", "serve", "--bg", "--http=80", "http://127.0.0.1:8080")
        $null = Invoke-Quiet -FilePath "docker" -ArgumentList @("exec", "wa-vault-tailscale", "tailscale", "serve", "--bg", "--https=443", "http://127.0.0.1:8080")
    } else {
        Write-Host "[!] Tailscale is still connecting. Check 'docker logs wa-vault-tailscale' (confirm your TS_AUTHKEY is valid)." -ForegroundColor Yellow
    }
}

# 7. Create Desktop & Start Menu shortcuts pointing to the native WhatsAppVault.exe desktop app
$desktopAppExe = Join-Path $rootDir "WhatsAppVault.exe"
try {
    $desktop = [Environment]::GetFolderPath("Desktop")
    $startMenu = Join-Path $env:APPDATA "Microsoft\Windows\Start Menu\Programs"
    if (Test-Path $desktopAppExe) {
        $shell = New-Object -ComObject WScript.Shell
        foreach ($dir in @($desktop, $startMenu)) {
            if ($dir -and (Test-Path $dir)) {
                $lnkPath = Join-Path $dir "WhatsApp Vault.lnk"
                $sc = $shell.CreateShortcut($lnkPath)
                $sc.TargetPath = $desktopAppExe
                $sc.WorkingDirectory = $rootDir
                $sc.Description = "WhatsApp Vault Desktop App"
                $sc.Save()
            }
        }
        # Clean up legacy .url browser shortcut if upgrading from v1.0.x
        $legacyUrl = Join-Path $desktop "WhatsApp Vault.url"
        if (Test-Path $legacyUrl) { Remove-Item $legacyUrl -Force -ErrorAction SilentlyContinue }
        Write-Host "[ok] Created Desktop & Start Menu shortcuts for WhatsAppVault.exe" -ForegroundColor Green
    } elseif ($desktop -and (Test-Path $desktop)) {
        $shortcutPath = Join-Path $desktop "WhatsApp Vault.url"
        $shortcutUrl = if ($tsUrl) { $tsUrl } else { "http://localhost:8080" }
        Set-Content -Path $shortcutPath -Value "[InternetShortcut]`r`nURL=$shortcutUrl`r`n" -NoNewline
        Write-Host "[ok] Created Desktop shortcut: WhatsApp Vault.url" -ForegroundColor Green
    }
} catch {}

# 8. Wait for backend health check and launch the Windows Desktop App
Write-Host "`n[i] Waiting for WhatsApp Vault backend..." -ForegroundColor Cyan
$uiReady = $false
for ($i = 0; $i -lt 45; $i++) {
    try {
        $resp = Invoke-WebRequest -Uri "http://127.0.0.1:8080/api/health" -UseBasicParsing -TimeoutSec 2 -ErrorAction Stop
        if ($resp.StatusCode -eq 200) {
            $uiReady = $true
            break
        }
    } catch {
        Start-Sleep -Seconds 2
    }
}

Write-Host "`n====================================================" -ForegroundColor Green
Write-Host "  WhatsApp Vault is READY!" -ForegroundColor Green
Write-Host "====================================================" -ForegroundColor Green
if (Test-Path $desktopAppExe) {
    Write-Host "  Desktop App:   $desktopAppExe  (auto-updates built in)" -ForegroundColor Green
}
if ($tsUrl) {
    Write-Host "  Phone HTTPS:   $tsUrl  (requires HTTPS enabled in Tailscale Admin -> DNS)" -ForegroundColor Cyan
}
if ($tsIpUrl) {
    Write-Host "  Phone HTTP:    $tsIpUrl  (works immediately on any Tailscale device)" -ForegroundColor Cyan
}
Write-Host "  AI Models:     Downloading in background (check: docker logs -f wa-vault-ollama-init)"
if (-not $uiReady) {
    Write-Host "  Note:          Backend is still finishing startup - the desktop app will connect automatically." -ForegroundColor Yellow
}

if (Test-Path $desktopAppExe) {
    Write-Host "`nLaunching WhatsApp Vault Desktop App - scan the QR code in WhatsApp -> Linked Devices!`n"
    Start-Process -FilePath $desktopAppExe -WorkingDirectory $rootDir
} else {
    Write-Host "`nOpening http://localhost:8080 now - scan the QR code in WhatsApp -> Linked Devices!`n"
    Start-Process "http://localhost:8080"
}
