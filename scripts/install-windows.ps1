# ==============================================================================
# WhatsApp Vault - One-Line Windows Installer (Windows 10/11, PowerShell 5.1+)
# Paste into Windows PowerShell:
#   irm https://github.com/Danny-Dasilva/whatsapp-vault/releases/latest/download/install-windows.ps1 | iex
# ==============================================================================

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
} catch {}

$repo = "Danny-Dasilva/whatsapp-vault"
$zipUrl = "https://github.com/$repo/releases/latest/download/whatsapp-vault-windows.zip"
$installDir = Join-Path $env:USERPROFILE "whatsapp-vault"
$tempZip = Join-Path $env:TEMP "whatsapp-vault-windows.zip"

Write-Host "`n====================================================" -ForegroundColor Cyan
Write-Host "  Downloading WhatsApp Vault for Windows..." -ForegroundColor Cyan
Write-Host "====================================================`n" -ForegroundColor Cyan

Invoke-WebRequest -Uri $zipUrl -OutFile $tempZip -UseBasicParsing

$tempExtract = Join-Path $env:TEMP ("whatsapp-vault-extract-" + [System.Guid]::NewGuid().ToString("N"))
Expand-Archive -Path $tempZip -DestinationPath $tempExtract -Force

$entries = Get-ChildItem -Path $tempExtract
if ($entries.Count -eq 1 -and $entries[0].PSIsContainer) {
    $sourceDir = $entries[0].FullName
} else {
    $sourceDir = $tempExtract
}

New-Item -ItemType Directory -Force -Path $installDir | Out-Null

# Copy files while preserving any existing .env on upgrades
Get-ChildItem -Path $sourceDir -Force | ForEach-Object {
    if ($_.Name -eq ".env" -and (Test-Path (Join-Path $installDir ".env"))) {
        return
    }
    Copy-Item -Path $_.FullName -Destination $installDir -Recurse -Force
}

Get-ChildItem -Path $installDir -Recurse -ErrorAction SilentlyContinue | Unblock-File -ErrorAction SilentlyContinue
Remove-Item -Path $tempExtract -Recurse -Force -ErrorAction SilentlyContinue
Remove-Item -Path $tempZip -Force -ErrorAction SilentlyContinue

Write-Host "[ok] Extracted to $installDir`n" -ForegroundColor Green
Set-Location $installDir
& powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $installDir "scripts\setup.ps1")
