# ==============================================================================
# WhatsApp Vault (Option C) — 100% Dockerized Windows Installer
# Double-click install.bat, or run:
#   powershell -ExecutionPolicy Bypass -File .\scripts\setup.ps1
# Only prerequisite on Windows: Docker Desktop (WSL 2 backend).
# ==============================================================================

$ErrorActionPreference = "Stop"

Write-Host "`n====================================================" -ForegroundColor Cyan
Write-Host "  WhatsApp Vault (Option C) — Windows Installer" -ForegroundColor Cyan
Write-Host "  100% Dockerized: Postgres + Ollama + Tailscale" -ForegroundColor Cyan
Write-Host "====================================================`n" -ForegroundColor Cyan

# 1. Verify Docker Desktop is installed and running
if (-not (Get-Command "docker" -ErrorAction SilentlyContinue)) {
    Write-Host "[ERROR] Docker Desktop is not installed." -ForegroundColor Red
    Write-Host "Install it from: https://www.docker.com/products/docker-desktop/" -ForegroundColor Yellow
    Write-Host "Then reopen Docker Desktop and run install.bat again." -ForegroundColor Yellow
    exit 1
}

try {
    docker info | Out-Null
} catch {
    Write-Host "[ERROR] Docker Desktop is installed, but not running." -ForegroundColor Red
    Write-Host "Please start Docker Desktop, wait until it says 'Engine running', then run install.bat again." -ForegroundColor Yellow
    exit 1
}
Write-Host "[ok] Docker Desktop is running." -ForegroundColor Green

# 2. Detect NVIDIA GPU for containerized Ollama acceleration
$composeFiles = @("-f", "docker-compose.yml")
$hasGpu = $false
if (Get-Command "nvidia-smi" -ErrorAction SilentlyContinue) {
    try {
        nvidia-smi | Out-Null
        $hasGpu = $true
        $composeFiles += @("-f", "docker-compose.gpu.yml")
        Write-Host "[ok] NVIDIA GPU detected — enabling GPU passthrough for Ollama (EmbeddingGemma 2 + Gemma 3)." -ForegroundColor Green
    } catch {
        Write-Host "[i] NVIDIA GPU not active; Ollama will run on CPU." -ForegroundColor Yellow
    }
} else {
    Write-Host "[i] No NVIDIA GPU detected; Ollama will run on CPU (still works great with EmbeddingGemma 2)." -ForegroundColor Yellow
}

# 3. Create / configure .env on first run
if (-not (Test-Path ".env")) {
    Copy-Item ".env.example" ".env"

    $defaultData = (Join-Path $PWD "data") -replace "\\", "/"
    Write-Host ""
    $userData = Read-Host "1) Where should WhatsApp messages & media be stored? (e.g. D:\WhatsAppVault) [Enter for default]"
    if ([string]::IsNullOrWhiteSpace($userData)) {
        $userData = $defaultData
    } else {
        $userData = $userData.Trim().Trim('"') -replace "\\", "/"
    }

    # Create host storage directories on Windows
    $winPath = $userData -replace "/", "\"
    foreach ($sub in @("postgres", "media", "ollama", "tailscale", "qr", "import")) {
        New-Item -ItemType Directory -Force -Path (Join-Path $winPath $sub) | Out-Null
    }

    Write-Host ""
    Write-Host "2) Tailscale Auth Key (optional, enables private phone access over Tailscale HTTPS inside Docker):" -ForegroundColor Cyan
    Write-Host "   Create one at: https://login.tailscale.com/admin/settings/keys" -ForegroundColor Gray
    Write-Host "   (Tip: enable 'Pre-approved', leave Ephemeral OFF. Press Enter to skip for local-only.)" -ForegroundColor Gray
    $tsKey = Read-Host "   Paste TS_AUTHKEY (tskey-auth-...) or press Enter to skip"

    $envContent = Get-Content ".env" -Raw
    $envContent = $envContent -replace "(?m)^VAULT_DATA_DIR=.*$", "VAULT_DATA_DIR=$userData"

    # Generate strong random Postgres password
    $randPass = -join ((48..57) + (65..90) + (97..122) | Get-Random -Count 24 | ForEach-Object { [char]$_ })
    $envContent = $envContent -replace "(?m)^POSTGRES_PASSWORD=.*$", "POSTGRES_PASSWORD=$randPass"

    if (-not [string]::IsNullOrWhiteSpace($tsKey)) {
        $cleanKey = $tsKey.Trim()
        $envContent = $envContent -replace "(?m)^TS_AUTHKEY=.*$", "TS_AUTHKEY=$cleanKey"
        $envContent = $envContent -replace "(?m)^COMPOSE_PROFILES=.*$", "COMPOSE_PROFILES=tailscale"
        Write-Host "[ok] Dockerized Tailscale Serve enabled." -ForegroundColor Green
    } else {
        Write-Host "[i] Skipping Tailscale for now (you can add TS_AUTHKEY & COMPOSE_PROFILES=tailscale to .env later)." -ForegroundColor Yellow
    }

    Set-Content -Path ".env" -Value $envContent -NoNewline
    Write-Host "[ok] Saved configuration to .env (data stored at $winPath)" -ForegroundColor Green
} else {
    Write-Host "[ok] Using existing .env configuration." -ForegroundColor Green
}

# 4. Pull prebuilt images (fast!) or build locally as fallback, then start the stack
Write-Host "`n[i] Starting all containers (first run pulls images + EmbeddingGemma 2 & Gemma 3)..." -ForegroundColor Cyan
$pulled = $false
try {
    & docker compose @composeFiles pull --ignore-pull-failures
    & docker compose @composeFiles up -d --no-build
    $pulled = $true
} catch {
    $pulled = $false
}
if (-not $pulled) {
    Write-Host "[i] Prebuilt images unavailable locally; building containers from source..." -ForegroundColor Yellow
    & docker compose @composeFiles up -d --build
}

# 5. If Tailscale container is active, auto-discover its HTTPS *.ts.net URL and update .env
$envNow = Get-Content ".env" -Raw
if ($envNow -match "(?m)^COMPOSE_PROFILES=.*tailscale") {
    Write-Host "`n[i] Waiting for containerized Tailscale to join your tailnet..." -ForegroundColor Cyan
    $tsUrl = ""
    for ($i = 0; $i -lt 20; $i++) {
        Start-Sleep -Seconds 2
        try {
            $statusJson = docker exec wa-vault-tailscale tailscale status --json 2>$null | ConvertFrom-Json
            if ($statusJson.Self.DNSName) {
                $dns = $statusJson.Self.DNSName.TrimEnd(".")
                $tsUrl = "https://$dns"
                break
            }
        } catch {
            # still booting
        }
    }

    if ($tsUrl) {
        $envNow = $envNow -replace "(?m)^TAILSCALE_BASE_URL=.*$", "TAILSCALE_BASE_URL=$tsUrl"
        Set-Content -Path ".env" -Value $envNow -NoNewline
        Write-Host "[ok] Private Tailscale HTTPS URL ready: $tsUrl" -ForegroundColor Green
        # Refresh vault-api and wa-bridge so WhatsApp deep-links use the real Tailscale HTTPS URL
        & docker compose @composeFiles up -d vault-api wa-bridge
    } else {
        Write-Host "[!] Tailscale is still connecting. Check 'docker logs wa-vault-tailscale' and set TAILSCALE_BASE_URL in .env." -ForegroundColor Yellow
    }
}

# 6. Wait briefly for web UI and open browser so user can scan the WhatsApp QR code on screen
Write-Host "`n[i] Waiting for WhatsApp Vault web UI (http://localhost:8080)..." -ForegroundColor Cyan
for ($i = 0; $i -lt 30; $i++) {
    try {
        Invoke-WebRequest -Uri "http://127.0.0.1:8080/api/health" -UseBasicParsing -TimeoutSec 2 | Out-Null
        break
    } catch {
        Start-Sleep -Seconds 2
    }
}

Write-Host "`n====================================================" -ForegroundColor Green
Write-Host "  WhatsApp Vault is LIVE!" -ForegroundColor Green
Write-Host "====================================================" -ForegroundColor Green
Write-Host "  Local UI:   http://localhost:8080"
if ($tsUrl) {
    Write-Host "  Phone URL:  $tsUrl  (open on phone with Tailscale on)" -ForegroundColor Cyan
}
Write-Host "  Models:     Downloading in background (check: docker logs -f wa-vault-ollama-init)"
Write-Host "`nOpening http://localhost:8080 now — scan the QR code in WhatsApp -> Linked Devices!"
Write-Host "Once linked, message yourself '!help' inside WhatsApp to test AI search.`n"

Start-Process "http://localhost:8080"
