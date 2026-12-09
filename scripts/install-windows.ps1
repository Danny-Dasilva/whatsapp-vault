# ==============================================================================
# WhatsApp Vault — One-Line Windows Installer
# Usage in Windows PowerShell:
#   irm https://github.com/Danny-Dasilva/whatsapp-vault/releases/latest/download/install-windows.ps1 | iex
# ==============================================================================

$ErrorActionPreference = "Stop"

$repo = "Danny-Dasilva/whatsapp-vault"
$zipUrl = "https://github.com/$repo/releases/latest/download/whatsapp-vault-windows.zip"
$installDir = Join-Path $env:USERPROFILE "whatsapp-vault"
$tempZip = Join-Path $env:TEMP "whatsapp-vault-windows.zip"

Write-Host "`n=== Downloading WhatsApp Vault for Windows ===" -ForegroundColor Cyan
Write-Host "Source: $zipUrl"
Invoke-WebRequest -Uri $zipUrl -OutFile $tempZip -UseBasicParsing

Write-Host "Extracting to $installDir ..." -ForegroundColor Cyan
$tempExtract = Join-Path $env:TEMP ("whatsapp-vault-extract-" + [System.Guid]::NewGuid().ToString("N"))
Expand-Archive -Path $tempZip -DestinationPath $tempExtract -Force

# Handle zip containing a single top-level folder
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

Remove-Item -Path $tempExtract -Recurse -Force -ErrorAction SilentlyContinue
Remove-Item -Path $tempZip -Force -ErrorAction SilentlyContinue

Write-Host "[ok] Installed to $installDir" -ForegroundColor Green
Set-Location $installDir
& powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $installDir "scripts\setup.ps1")
