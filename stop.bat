@echo off
setlocal
cd /d "%~dp0"
echo Stopping WhatsApp Vault containers...
docker compose --profile tailscale down
echo Done. Your messages and media remain safely stored in your data folder.
pause
