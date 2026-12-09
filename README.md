# WhatsApp Vault

Self-hosted, local-first, AI-searchable WhatsApp archive with a **native Windows Desktop App (`WhatsAppVault.exe`)**, **unattended push auto-updates**, **multi-account sync**, and **private mobile access over Tailscale**.

## Features

- **Native Windows Desktop App (`WhatsAppVault.exe`)** — Lightweight (~6 MB) WebView2 desktop app (no browser tabs, no 250 MB Electron bundle). Automatically starts Docker Desktop and the backend stack on launch.
- **Unattended Push Auto-Updates** — Push a new release tag (`vX.Y.Z`) to GitHub and installed Windows machines automatically update within 30 minutes (`AUTO_UPDATE=true`): snapshots a pre-update DB backup, verifies SHA-256 checksums, runs idempotent SQL migrations, updates/adds Docker containers (`--remove-orphans`), swaps `WhatsAppVault.exe`, and restarts while preserving `.env` and all user data.
- **Multi-Account WhatsApp Sync** — Link 2, 3, or more WhatsApp accounts simultaneously via the **`+ Account`** button in the app. Filter chats and AI search by account or search across all accounts at once without contact collisions.
- **Multimodal Local AI Search** — Indexes conversation windows, photos/screenshots, and voice notes locally using **EmbeddingGemma 2** (`embeddinggemma-2`, 768d `pgvector` HNSW) fused with PostgreSQL full-text search (RRF) and grounded answers from **Granite 4 Micro** (`granite4:micro-h`).
- **Search Right Inside WhatsApp** — Query your archive from **Message Yourself** (or a pinned **Vault AI** group), get grounded answers with Tailscale deep-links, and restore archived media right into WhatsApp (`!media <id>`).
- **Private Mobile Access over Tailscale** — Browse full chat threads and stream archived videos/audio from your phone over Tailscale (`https://whatsapp-vault.<tailnet>.ts.net` and `http://100.x.y.z`) with zero phone storage used.
- **Immutable Backup + Automated Daily SQL Dumps** — Clearing chats or freeing media on your phone never deletes data from your vault. Daily compressed PostgreSQL backups (`.sql.gz`, latest 14 retained) are saved to `<VAULT_DATA_DIR>\backups\`.

---

## Windows Installation (Fresh Windows 10/11 PC)

### Option 1 — One-Line PowerShell Install (Recommended)
Open **PowerShell** on Windows and run:

```powershell
irm https://github.com/Danny-Dasilva/whatsapp-vault/releases/latest/download/install-windows.ps1 | iex
```

### Option 2 — Download & Double-Click
1. Download **`whatsapp-vault-windows.zip`** from the **[Releases page](https://github.com/Danny-Dasilva/whatsapp-vault/releases/latest)** and extract it (e.g., `C:\whatsapp-vault`).
2. Double-click **`install.bat`**.

### What the Installer Automates
1. **WSL 2 & Docker Desktop** — Checks WSL 2, offers 1-key `winget` installation if Docker Desktop isn't installed, or starts Docker Desktop automatically if closed.
2. **GPU Acceleration** — Detects NVIDIA GPUs (`nvidia-smi`) automatically for fast GPU-accelerated `embeddinggemma-2` + `granite4:micro-h` (falls back cleanly to CPU if unavailable).
3. **Storage & Tailscale** — Prompts for your storage folder (defaults to `C:\WhatsAppVault`, outside `Downloads`) and an optional Tailscale Auth Key.
4. **Desktop & Start Menu Shortcuts** — Creates **WhatsApp Vault** shortcuts pointing to `WhatsAppVault.exe` and launches the desktop app automatically.
5. **Link WhatsApp** — Scan the QR code shown inside `WhatsAppVault.exe` from your phone (**WhatsApp → Settings → Linked Devices → Link a Device**) and keep WhatsApp open on your phone for ~30–60 seconds while initial history syncs in live.

---

## Tailscale Setup (Phone Access)

To access your vault from your phone anywhere:

1. In **[Tailscale Admin → DNS](https://login.tailscale.com/admin/dns)**:
   - Enable **MagicDNS**
   - Enable **HTTPS Certificates** *(recommended for `https://whatsapp-vault.<tailnet>.ts.net`; `http://100.x.y.z` works even if HTTPS is off)*
2. In **[Tailscale Admin → Settings → Keys](https://login.tailscale.com/admin/settings/keys)**, click **Generate auth key**:
   - Turn **Pre-approved** ON
   - Keep **Ephemeral** OFF
3. Paste that `tskey-auth-...` key when `install.bat` prompts for it (or add `TS_AUTHKEY=...` and `COMPOSE_PROFILES=tailscale` to `.env` and re-run `install.bat`).
4. Install the **Tailscale** app on your phone (signed into the same tailnet) and open the Tailscale HTTPS or `http://100.x.y.z` URL printed at the end of setup.

---

## Syncing Multiple WhatsApp Accounts & Per-Account Routing / Login

1. Open **Settings → Accounts** inside **WhatsApp Vault** (or click **`+ Account`** in the sidebar) and give the account a label (e.g., `Danny`, `Jessi`, `Work`).
2. Scan the QR code with that phone's WhatsApp (**Settings → Linked Devices → Link a Device**).
3. Configure each account in **Settings → Accounts**:
   - **Per-Account Direct URL (`/u/<slug>`):** e.g. `https://whatsapp-vault.<tailnet>.ts.net/u/danny` and `https://whatsapp-vault.<tailnet>.ts.net/u/jessi`.
   - **Optional 2nd Dedicated MagicDNS Hostname:** set `COMPOSE_PROFILES=tailscale-multi`, `TS_HOSTNAME_2=wa-jessi`, and `TS_AUTHKEY_2=...` in `.env`, then set that account's **Dedicated MagicDNS Hostname** to `wa-jessi` (or `wa-jessi.<tailnet>.ts.net`) in **Settings → Accounts**—visiting that MagicDNS URL automatically locks to that account only.
   - **Per-Account PIN:** set a PIN on any account so remote Tailscale visitors must unlock that account before viewing chats/media.
   - **Per-Account Backups:** click **Backup** on any account (or **Backup All Accounts Now** in **Settings → Backups**) to save both the full Postgres dump and individual portable `.json.gz` backups for every linked account into `<VAULT_DATA_DIR>\backups\`.

> **Tailscale Diagnostics:** Open **Settings → Tailscale & Routing** anytime to view live node status directly from Tailscale's LocalAPI, sign in with 1 click if an auth key expired, see your exact HTTPS/HTTP/IP URLs, or click **Repair Tailscale Routing**.

---

## In-WhatsApp Commands

Send any of these in **Message Yourself** on any linked account (or type plain questions in a private 1-person group named **`Vault AI`**):

| Command | Description |
| :--- | :--- |
| `? <question>` / `!ask <question>` | Multimodal AI search + grounded Granite 4 Micro answer + Tailscale deep-links |
| `!find <keywords>` | Fast hybrid vector + keyword results without LLM synthesis |
| `!media <id>` | Re-sends archived photo, video, voice note, or document `#<id>` into WhatsApp |
| `!stats` | Shows linked accounts, chats, messages, media size, and indexed chunks |
| `!help` | Lists commands and your private Tailscale URL |

---

## Pushing Remote Auto-Updates

Any time you add new containers, features, backups, or fixes to this repo:

```bash
git add ...
git commit -m "Describe your change"
git push origin main
git tag -a v1.3.0 -m "Release v1.3.0"
git push origin v1.3.0
```

GitHub Actions automatically compiles `WhatsAppVault.exe`, `wa-bridge` binaries, multi-arch GHCR Docker images, `whatsapp-vault-windows.zip`, and `SHA256SUMS.txt` and publishes the GitHub Release.

Every installed **`WhatsAppVault.exe`** on Windows checks GitHub Releases every 30 minutes (or on clicking **Updates**), takes a pre-update DB backup, verifies SHA-256, runs automatic SQL schema migrations, pulls/rebuilds all Docker containers (including any new containers in `docker-compose.yml`), swaps `WhatsAppVault.exe`, and relaunches cleanly.

---

## Importing Older History (>1 Year)

WhatsApp's initial linked-device sync backfills up to ~1 year. To preserve older years before freeing phone storage:

1. Extract your full phone backup with [`WhatsApp-Chat-Exporter`](https://github.com/KnugiHK/WhatsApp-Chat-Exporter) (`-j` JSON + media).
2. Copy `result.json` (or per-chat `.json` files) and exported media folders into `<VAULT_DATA_DIR>\import\`.
3. Double-click **`import.bat`** (Windows) or run `docker compose --profile tools run --rm importer` (macOS/Linux).

---

## Everyday Controls (Windows)

- **Open Desktop App:** Click **WhatsApp Vault** on Desktop / Start Menu (or double-click `WhatsAppVault.exe`)
- **Manual Backup Now:** Click **Backup** in the app header (automatic daily backups live in `<VAULT_DATA_DIR>\backups\`)
- **Stop Backend:** Double-click `stop.bat`
- **Re-run Setup / Repair:** Double-click `install.bat`

## macOS / Linux Setup

```bash
git clone https://github.com/Danny-Dasilva/whatsapp-vault.git
cd whatsapp-vault
chmod +x scripts/setup.sh
./scripts/setup.sh
```

> **Apple Silicon tip:** For Metal GPU speed on M-series Macs, run [Ollama for macOS](https://ollama.com/download/mac) natively and set `OLLAMA_BASE_URL=http://host.docker.internal:11434` in `.env`.

## Architecture

| Component | Tech | Purpose |
| :--- | :--- | :--- |
| `WhatsAppVault.exe` | Go + Edge WebView2 | Native Windows desktop app, Docker lifecycle manager, SHA-256 GitHub Releases auto-updater |
| `wa-bridge` | Go + [`whatsmeow`](https://github.com/tulir/whatsmeow) | Multi-account live message/media archiver, async history sync, and in-WhatsApp recall bot |
| `postgres` | PostgreSQL 17 + `pgvector` | Immutable message backup (native WSL2 volume), FTS, 768d HNSW vector index, auto-migrations |
| `ollama` | Ollama (`embeddinggemma-2`, `granite4:micro-h`) | Local multimodal text/image/audio embeddings and grounded RAG answers |
| `vault-api` | Python + FastAPI | Background indexer, hybrid RRF search, daily `pg_dump` backups, HTTP-Range streaming, mobile PWA |
| `tailscale` | Tailscale Serve (userspace) | Shares `vault-api` loopback; exposes HTTPS `:443` + HTTP `:80`/`:8080` privately to your tailnet |

## Disclaimer

This project connects to WhatsApp as a Linked Device using the open-source [`whatsmeow`](https://github.com/tulir/whatsmeow) library. It is not affiliated with or endorsed by WhatsApp or Meta. Use responsibly with your own personal accounts.
