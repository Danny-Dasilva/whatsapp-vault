@echo off
setlocal
cd /d "%~dp0"
echo === WhatsApp Vault — Dockerized History Importer ===
echo Reading exported WhatsApp-Chat-Exporter files from your VAULT_DATA_DIR\import folder...
docker compose --profile tools run --rm importer
echo.
pause
