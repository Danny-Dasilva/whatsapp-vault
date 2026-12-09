# ==============================================================================
# WhatsApp Vault — Guided Windows Installer
# Double-click install.bat, or run:
#   powershell -ExecutionPolicy Bypass -File .\scripts\setup.ps1
# ==============================================================================

$ErrorActionPreference = "Stop"

function Test-DockerReady {
    docker info 1>$null 2>$null
    return ($LASTEXITCODE -eq 0)
}

Write-Host "`n====================================================" -ForegroundColor Cyan
Write-Host "  WhatsApp Vault — Windows Setup" -ForegroundColor Cyan
Write-Host "====================================================`n" -ForegroundColor Cyan

# 1. Check / auto-install / auto-start Docker Desktop
if (-not (Get-Command "docker" -ErrorAction SilentlyContinue)) {
    Write-Host "[!] Docker Desktop is required and was not found on this PC." -ForegroundColor Yellow
    if (Get-Command "winget" -ErrorAction SilentlyContinue) {
        $ans = Read-Host "Install Docker Desktop automatically now using winget? [Y/n]"
        if ([string]::IsNullOrWhiteSpace($ans) -or $ans -match "^[Yy]") {
            Write-Host "[i] Installing Docker Desktop (this takes a few minutes)..." -ForegroundColor Cyan
            winget install -e --id Docker.DockerDesktop --accept-package-agreements --accept-source-agreements
            Write-Host "`n[ok] Docker Desktop installed! Please sign out/reboot if prompted, start Docker Desktop once, then double-click install.bat again." -ForegroundColor Green
            exit 0
        }
    }
    Write-Host "Please install Docker Desktop from: https://www.docker.com/products/docker-desktop/" -ForegroundColor Yellow
    Write-Host "Then start Docker Desktop and double-click install.bat again." -ForegroundColor Yellow
    exit 1
}

if (-not (Test-DockerReady)) {
    $dockerExe = Join-Path $env:ProgramFiles "Docker\Docker\Docker Desktop.exe"
    if (Test-Path $dockerExe) {
        Write-Host "[i] Starting Docker Desktop automatically..." -ForegroundColor Cyan
        Start-Process $dockerExe
        $ready = $false
        for ($i = 0; $i -lt 45; $i++) {
            Start-Sleep -Seconds 2
            if (Test-DockerReady) {
                $ready = $true
                break
            }
            if ($i % 5 -eq 0) {
                Write-Host "    Waiting for Docker engine to finish starting..." -ForegroundColor Gray
            }
        }
        if (-not $ready) {
            Write-Host "[ERROR] Docker Desktop did not finish starting in time. Wait until it says 'Engine running', then double-click install.bat again." -ForegroundColor Red
            exit 1
        }
    } else {
        Write-Host "[ERROR] Docker is installed, but the Docker engine is not running. Start Docker Desktop, then double-click install.bat again." -ForegroundColor Red
        exit 1
    }
}
Write-Host "[ok] Docker Desktop is running." -ForegroundColor Green

# 2. Auto-detect NVIDIA GPU for containerized Ollama acceleration
$composeFiles = @("-f", "docker-compose.yml")
if (Get-Command "nvidia-smi" -ErrorAction SilentlyContinue) {
    nvidia-smi 1>$null 2>$null
    if ($LASTEXITCODE -eq 0) {
        $composeFiles += @("-f", "docker-compose.gpu.yml")
        Write-Host "[ok] NVIDIA GPU detected — enabling GPU acceleration for EmbeddingGemma 2 & Gemma 3." -ForegroundColor Green
    } else {
        Write-Host "[i] NVIDIA GPU not active; Ollama will run on CPU." -ForegroundColor Yellow
    }
} else {
    Write-Host "[i] Running Ollama on CPU (EmbeddingGemma 2 runs smoothly on CPU too)." -ForegroundColor Yellow
}

# 3. First-time configuration (.env + Windows storage directories)
if (-not (Test-Path ".env")) {
    Copy-Item ".env.example" ".env"

    $defaultData = (Join-Path $PWD "data") -replace "\\", "/"
    Write-Host ""
    $userData = Read-Host "1) Storage folder for WhatsApp messages & media (e.g. D:\WhatsAppVault) [Enter for $defaultData]"
    if ([string]::IsNullOrWhiteSpace($userData)) {
        $userData = $defaultData
    } else {
        $userData = $userData.Trim().Trim('"').TrimEnd("\", "/") -replace "\\", "/"
    }

    $winPath = $userData -replace "/", "\"
    foreach ($sub in @("postgres", "media", "ollama", "tailscale", "qr", "import")) {
        New-Item -ItemType Directory -Force -Path (Join-Path $winPath $sub) | Out-Null
    }

    Write-Host ""
    Write-Host "2) Tailscale Auth Key (optional — lets your phone browse & stream media privately over Tailscale HTTPS):" -ForegroundColor Cyan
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
}

# 4. Pull prebuilt images if publicly accessible; otherwise build locally cleanly
Write-Host "`n[i] Starting WhatsApp Vault containers (first run downloads Docker images + EmbeddingGemma 2 & Gemma 3)..." -ForegroundColor Cyan
$started = $false

& docker compose @composeFiles pull --ignore-pull-failures 2>$null
& docker compose @composeFiles up -d --no-build 2>$null
if ($LASTEXITCODE -eq 0) {
    $started = $true
}

if (-not $started) {
    Write-Host "[i] Building local containers from bundled source (first time takes ~1-2 min)..." -ForegroundColor Cyan
    & docker compose @composeFiles up -d --build
    if ($LASTEXITCODE -ne 0) {
        Write-Host "[ERROR] Docker Compose failed to start. Check the output above for details." -ForegroundColor Red
        exit 1
    }
}

# 5. Auto-discover containerized Tailscale HTTPS URL and wire deep-links
$tsUrl = ""
$envNow = Get-Content ".env" -Raw
if ($envNow -match "(?m)^COMPOSE_PROFILES=.*tailscale") {
    Write-Host "`n[i] Waiting for Tailscale container to join your tailnet..." -ForegroundColor Cyan
    for ($i = 0; $i -lt 25; $i++) {
        Start-Sleep -Seconds 2
        try {
            $rawStatus = docker exec wa-vault-tailscale tailscale status --json 2>$null
            if ($LASTEXITCODE -eq 0 -and $rawStatus) {
                $statusJson = $rawStatus | ConvertFrom-Json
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

    if ($tsUrl) {
        $envNow = $envNow -replace "(?m)^TAILSCALE_BASE_URL=.*$", "TAILSCALE_BASE_URL=$tsUrl"
        Set-Content -Path ".env" -Value $envNow -NoNewline
        Write-Host "[ok] Private Tailscale HTTPS URL ready: $tsUrl" -ForegroundColor Green
        & docker compose @composeFiles up -d vault-api wa-bridge
    } else {
        Write-Host "[!] Tailscale is still connecting. Check 'docker logs wa-vault-tailscale' and set TAILSCALE_BASE_URL in .env." -ForegroundColor Yellow
    }
}

# 6. Create a convenient Desktop shortcut for opening WhatsApp Vault
try {
    $desktop = [Environment]::GetFolderPath("Desktop")
    $shortcutPath = Join-Path $desktop "WhatsApp Vault.url"
    $shortcutUrl = if ($tsUrl) { $tsUrl } else { "http://localhost:8080" }
    Set-Content -Path $shortcutPath -Value "[InternetShortcut]`r`nURL=$shortcutUrl`r`n" -NoNewline
    Write-Host "[ok] Created Desktop shortcut: WhatsApp Vault.url" -ForegroundColor Green
} catch {
    # non-fatal
}

# 7. Wait for web UI health check and open browser automatically
Write-Host "`n[i] Waiting for WhatsApp Vault web UI (http://localhost:8080)..." -ForegroundColor Cyan
for ($i = 0; $i -lt 40; $i++) {
    try {
        Invoke-WebRequest -Uri "http://127.0.0.1:8080/api/health" -UseBasicParsing -TimeoutSec 2 | Out-Null
        break
    } catch {
        Start-Sleep -Seconds 2
    }
}

Write-Host "`n====================================================" -ForegroundColor Green
Write-Host "  WhatsApp Vault is READY!" -ForegroundColor Green
Write-Host "====================================================" -ForegroundColor Green
Write-Host "  Local Web UI:  http://localhost:8080"
if ($tsUrl) {
    Write-Host "  Phone URL:     $tsUrl  (open on phone with Tailscale on)" -ForegroundColor Cyan
}
Write-Host "  AI Models:     Pulling in background (docker logs -f wa-vault-ollama-init)"
Write-Host "`nOpening http://localhost:8080 now — scan the QR code in WhatsApp -> Linked Devices!"
Write-Host "Once linked, message yourself '!help' inside WhatsApp to search your archive.`n"

Start-Process "http://localhost:8080"
