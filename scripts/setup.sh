#!/usr/bin/env bash
# ==============================================================================
# WhatsApp Vault (Option C) — 100% Dockerized macOS / Linux Setup Script
# ==============================================================================
set -euo pipefail

echo "=== WhatsApp Vault (Option C) — Dockerized Setup ==="

if ! command -v docker >/dev/null 2>&1; then
  echo "[ERROR] Docker (or OrbStack) is required."
  exit 1
fi

if [ ! -f .env ]; then
  cp .env.example .env
  RAND_PASS="$(openssl rand -hex 16 2>/dev/null || python3 -c 'import secrets; print(secrets.token_hex(16))')"
  read -r -p "Storage folder [./data]: " USER_DATA
  USER_DATA="${USER_DATA:-./data}"
  read -r -p "Tailscale Auth Key (tskey-auth-..., or Enter to skip): " TS_KEY

  mkdir -p "${USER_DATA}/postgres" "${USER_DATA}/media" "${USER_DATA}/ollama" "${USER_DATA}/tailscale" "${USER_DATA}/qr" "${USER_DATA}/import"

  python3 - "$USER_DATA" "$RAND_PASS" "$TS_KEY" <<'PY'
import re, sys
from pathlib import Path

user_data, rand_pass, ts_key = sys.argv[1], sys.argv[2], sys.argv[3].strip()
p = Path(".env")
t = p.read_text()
t = re.sub(r"^VAULT_DATA_DIR=.*$", f"VAULT_DATA_DIR={user_data}", t, flags=re.M)
t = re.sub(r"^POSTGRES_PASSWORD=.*$", f"POSTGRES_PASSWORD={rand_pass}", t, flags=re.M)
if ts_key:
    t = re.sub(r"^TS_AUTHKEY=.*$", f"TS_AUTHKEY={ts_key}", t, flags=re.M)
    t = re.sub(r"^COMPOSE_PROFILES=.*$", "COMPOSE_PROFILES=tailscale", t, flags=re.M)
p.write_text(t)
PY
  echo "[ok] Created .env and storage folders at ${USER_DATA}"
fi

docker compose up -d --build

if grep -q "^COMPOSE_PROFILES=.*tailscale" .env; then
  echo "[i] Waiting for containerized Tailscale HTTPS URL..."
  for _ in $(seq 1 20); do
    sleep 2
    DNS_NAME="$(docker exec wa-vault-tailscale tailscale status --json 2>/dev/null | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("Self",{}).get("DNSName","").rstrip("."))' 2>/dev/null || true)"
    if [ -n "${DNS_NAME}" ]; then
      TS_URL="https://${DNS_NAME}"
      python3 - "$TS_URL" <<'PY'
import re, sys
from pathlib import Path
p = Path(".env")
p.write_text(re.sub(r"^TAILSCALE_BASE_URL=.*$", f"TAILSCALE_BASE_URL={sys.argv[1]}", p.read_text(), flags=re.M))
PY
      docker compose up -d vault-api wa-bridge
      echo "[ok] Tailscale HTTPS URL ready: ${TS_URL}"
      break
    fi
  done
fi

echo ""
echo "=== WhatsApp Vault is LIVE ==="
echo "Open http://localhost:8080 in your browser to scan the WhatsApp QR code!"
