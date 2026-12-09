# WhatsApp Vault

Self-hosted, local-first, AI-searchable WhatsApp archive that runs on your Windows PC, Mac, or Linux server—freeing up phone storage while letting you search your entire message, photo, and voice-note history right inside WhatsApp or over Tailscale.

## Features

- **Multi-Account WhatsApp Sync** — Link 2, 3, or more WhatsApp accounts simultaneously right from the **`+ Account`** button in the app. Filter chats/search by account or search across every linked account at once without contact collisions.
- **Native Windows Desktop App with Unattended Push Auto-Updates (`WhatsAppVault.exe`)** — Lightweight (~6 MB) WebView2 desktop app that automatically checks GitHub Releases every 30 minutes (`AUTO_UPDATE=true`), takes a pre-update database backup, verifies SHA-256 checksums, runs idempotent DB schema migrations, rolls out new Docker containers (`--remove-orphans`), swaps `WhatsAppVault.exe`, and restarts seamlessly—preserving `.env` and all user data.
- **Automated Daily Backups** — Writes compressed daily PostgreSQL dumps (`.sql.gz`, keeping the latest 14) straight into `<VAULT_DATA_DIR>\backups\` on your Windows drive (plus an on-demand **Backup** button in the top bar).
- **100% Dockerized Backend** — PostgreSQL (`pgvector`), Ollama (`embeddinggemma-2` + `granite4:micro-h`), Tailscale Serve, the WhatsApp bridge (`whatsmeow`), API/PWA, and history importer all run in Docker. Only **Docker Desktop** is required on Windows.
- **Multimodal Local AI Search** — Embeds conversation windows, photos/screenshots, and voice notes locally with **EmbeddingGemma 2** (`768`-dim `pgvector` HNSW index) fused with PostgreSQL full-text search via Reciprocal Rank Fusion (RRF).
- **Search Right Inside WhatsApp** — Ask questions in your **Message Yourself** chat (or a pinned **Vault AI** group), get grounded local AI answers with Tailscale deep-links, and restore archived photos/videos/PDFs on demand (`!media <id>`).
- **Immutable Backup** — Clearing chats or freeing media on your phone never deletes anything from your vault. Remote revocations are flagged rather than erased.
- **Private Mobile Web App over Tailscale** — Browse full chat threads and stream archived videos/audio over HTTPS (`*.ts.net`) with HTTP Range support and zero phone storage.
- **Full Multi-Year History Support** — Includes a containerized importer for [`WhatsApp-Chat-Exporter`](https://github.com/KnugiHK/WhatsApp-Chat-Exporter) JSON + media exports (capturing years older than WhatsApp's ~1-year linked-device sync).

---

## Quick Install (Windows)

### Prerequisite
Install and start **[Docker Desktop for Windows](https://www.docker.com/products/docker-desktop/)**.

*(Optional for remote phone access: create a Tailscale Auth Key at [login.tailscale.com/admin/settings/keys](https://login.tailscale.com/admin/settings/keys) with **Pre-approved** enabled and **Ephemeral** disabled.)*

### One-Line PowerShell Install (Fastest)
Open PowerShell on Windows and run:

```powershell
irm https://github.com/Danny-Dasilva/whatsapp-vault/releases/latest/download/install-windows.ps1 | iex
```

### Or Download & Double-Click
1. Download **`whatsapp-vault-windows.zip`** from the **[Releases page](https://github.com/Danny-Dasilva/whatsapp-vault/releases/latest)** and extract it (e.g., `C:\whatsapp-vault`).
2. Double-click **`install.bat`** and answer two prompts:
   - **Storage folder** (e.g., `D:\WhatsAppVault` — stores your WhatsApp media and imports)
   - **Tailscale Auth Key** (optional; press Enter to run locally first)
3. The native **WhatsApp Vault Desktop App (`WhatsAppVault.exe`)** launches automatically (with Desktop & Start Menu shortcuts created) and displays a WhatsApp QR code. On your phone, open **WhatsApp → Settings → Linked Devices → Link a Device** and scan it.
4. Once linked, open **Message Yourself** in WhatsApp and send `!help`.

### Auto-Updates
The Windows desktop app automatically checks GitHub Releases on launch (and every 6 hours, or via the **Updates** button in the top bar). Click **Update & Restart** to download, SHA-256 verify, update your Docker containers (preserving `.env` and all data), and relaunch the new version automatically.

### Everyday Controls (Windows)
- **Open Desktop App:** click **WhatsApp Vault** on your Desktop or Start Menu (or double-click `WhatsAppVault.exe`)
- **Stop Backend:** double-click `stop.bat` (data remains intact)
- **Import Older Backup:** drop exported files into `<VAULT_DATA_DIR>\import\` and double-click `import.bat`

---

## Quick Install (macOS / Linux)

```bash
git clone https://github.com/Danny-Dasilva/whatsapp-vault.git
cd whatsapp-vault
chmod +x scripts/setup.sh
./scripts/setup.sh
```

Then open **`http://localhost:8080`** in your browser to scan the WhatsApp QR code.

> **Apple Silicon tip:** Docker on macOS does not pass through Apple Metal GPUs. For faster embeddings/answers on an M-series Mac, install [Ollama for macOS](https://ollama.com/download/mac) natively and set `OLLAMA_BASE_URL=http://host.docker.internal:11434` in `.env`.

---

## In-WhatsApp Commands

Send any of these in **Message Yourself** (or type plain questions in a private 1-person group named **`Vault AI`**):

| Command | Description |
| :--- | :--- |
| `? <question>` / `!ask <question>` | Multimodal AI search + local Granite 4 Micro answer + Tailscale deep-links |
| `!find <keywords>` | Fast hybrid vector + keyword results without LLM synthesis |
| `!media <id>` | Re-sends archived photo, video, voice note, or document `#<id>` into WhatsApp |
| `!stats` | Shows archived chats, message count, media size, and indexed chunks |
| `!help` | Lists commands and your Tailscale Web Vault URL |

---

## Importing Older History (>1 Year)

WhatsApp's initial linked-device sync backfills up to ~1 year. To archive older years before freeing phone storage:

1. Extract your full phone backup using [`WhatsApp-Chat-Exporter`](https://github.com/KnugiHK/WhatsApp-Chat-Exporter) (`-j` JSON + media).
2. Copy `result.json` (or per-chat `.json` files) and exported media folders into `<VAULT_DATA_DIR>/import/`.
3. Run the containerized importer:
   - **Windows:** double-click `import.bat`
   - **macOS / Linux:** `docker compose --profile tools run --rm importer`

The background indexer automatically chunks and embeds all imported history with EmbeddingGemma 2.

---

## Architecture

| Service | Tech | Purpose |
| :--- | :--- | :--- |
| `wa-bridge` | Go + [`whatsmeow`](https://github.com/tulir/whatsmeow) | Live message/media archiver, initial history sync, and in-WhatsApp bot |
| `postgres` | PostgreSQL 17 + `pgvector` | Immutable message store, `tsvector` full-text index, 768-d HNSW vector index |
| `ollama` | Ollama (`embeddinggemma-2`, `granite4:micro-h`) | Local multimodal text/image/audio embeddings and fast RAG answer synthesis |
| `vault-api` | Python + FastAPI | Background indexer, hybrid RRF search API, HTTP-Range media streaming, QR & mobile PWA |
| `tailscale` | Tailscale Serve (userspace) | Private HTTPS (`*.ts.net`) access from your phone with zero router ports opened |

---

## Configuration

Copy `.env.example` to `.env` (done automatically by `install.bat` / `scripts/setup.sh`). Key options:

- `VAULT_DATA_DIR` — Host directory for Postgres, media, Ollama models, and Tailscale state (e.g., `D:/WhatsAppVault`).
- `OLLAMA_EMBED_MODEL` — Defaults to `embeddinggemma-2` (multimodal text/image/audio, 768 dims). Set to `embeddinggemma` and `EMBED_MULTIMODAL=false` for text-only CPU setups.
- `OLLAMA_CHAT_MODEL` — Local LLM for answer synthesis (defaults to `granite4:micro-h` — 1.9 GB, zero thinking latency, strong RAG grounding; alternatives: `qwen3:1.7b`, `qwen3:4b-instruct`, or blank for ranked matches only).
- `ENABLE_WHISPER` — Set to `true` (and uncomment `faster-whisper` in `server/requirements.txt`) to also transcribe voice notes into searchable text quotes.
- `BOT_DEDICATED_GROUP_NAME` — Name of a private group where every message triggers AI search without a prefix (default: `Vault AI`).

---

## Disclaimer

This project connects to WhatsApp as a Linked Device using the open-source [`whatsmeow`](https://github.com/tulir/whatsmeow) library. It is not affiliated with or endorsed by WhatsApp or Meta. Use responsibly with your own personal account.
