@echo off
setlocal
cd /d "%~dp0"
title WhatsApp Vault History Importer
echo === WhatsApp Vault - History Importer ===
docker info >nul 2>&1
if errorlevel 1 (
    echo [ERROR] Docker Desktop is not running. Run install.bat first, then try import.bat again.
    pause
    exit /b 1
)
echo Reading exported WhatsApp-Chat-Exporter files from your VAULT_DATA_DIR\import folder...
docker compose --profile tools run --rm importer
echo.
pause
