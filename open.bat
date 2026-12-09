@echo off
setlocal
cd /d "%~dp0"
if exist "WhatsAppVault.exe" (
    start "" "WhatsAppVault.exe"
) else (
    start "" "http://localhost:8080"
)
