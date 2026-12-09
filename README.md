# WhatsApp Vault (Option C — 100% Dockerized)

A local, **AI-searchable** WhatsApp backup stored on your **Windows PC** (or Mac), accessible right **inside the official WhatsApp app** + via a private **Tailscale mobile PWA**—keeping your phone storage tiny.

**Everything runs in Docker:** PostgreSQL (`pgvector`), Ollama (`embeddinggemma-2` + `gemma3:4b`), Tailscale Serve, the Go `whatsmeow` archiver/bot, the Python AI search + mobile PWA, and the history importer. **Docker Desktop is the only software you need to install on Windows.**

---

## Windows 2-Minute Install

### Only Prerequisite
Install **[Docker Desktop for Windows](https://www.docker.com/products/docker-desktop/)** (default WSL 2 backend) and make sure it is running.
*(Optional for remote phone access: grab a free Tailscale Auth Key from https://login.tailscale.com/admin/settings/keys — enable **Pre-approved**, leave **Ephemeral** off.)*

### 1. Double-Click `install.bat`
Copy this folder to your Windows PC and double-click **`install.bat`** (or run `powershell -ExecutionPolicy Bypass -File .\scripts\setup.ps1`).

It asks just **2 questions** and automates everything else:
1. **Storage folder** on Windows (e.g. `D:\WhatsAppVault` — holds Postgres, all photos/videos/voice notes, Ollama models, and Tailscale state).
2. **Optional Tailscale Auth Key** (`tskey-auth-...`) — starts Tailscale Serve inside Docker, configures private HTTPS (`https://whatsapp-vault.<your-tailnet>.ts.net`), and wires your deep-links automatically.

`install.bat` also auto-detects NVIDIA GPUs (`nvidia-smi`) for fast GPU-accelerated Ollama embeddings, pulls **`embeddinggemma-2`** + **`gemma3:4b`** automatically, and opens **`http://localhost:8080`** in your browser.

### 2. Scan the QR Code in Your Browser
A crisp **Link WhatsApp** QR modal pops up automatically at `http://localhost:8080`:
* On your phone: **WhatsApp → Settings → Linked Devices → Link a Device** → scan the screen.
* Initial sync immediately archives up to ~1 year of history + media to your Windows folder and dismisses the modal when connected.

### 3. Search Right Inside WhatsApp on Your Phone
Open **"Message Yourself"** in WhatsApp (or create a pinned 1-person group named **`Vault AI`**) and send:

| Command | What It Does |
| :--- | :--- |
| `? what did Sarah say about the lease` | Multimodal AI search (`embeddinggemma-2`) + local Gemma answer + Tailscale deep-links |
| `!ask find the photo of the Wi-Fi password` | Searches actual image/screenshot contents & captions directly |
| `!find invoice 2024` | Fast hybrid keyword + vector hits without LLM synthesis |
| `!media 42` | Re-sends archived photo/video/PDF/voice note `#42` from your Windows drive right into WhatsApp |
| `!stats` | Shows archived chats, messages, media size, and indexed chunks |
| `!help` | Lists commands and your private Tailscale Web Vault link |

*(Inside a **`Vault AI`** group, you don't even need a prefix—just type your question.)*

---

## Importing Older History (>1 Year) Before Freeing Phone Storage

WhatsApp's linked-device sync only pulls up to ~1 year. To preserve older years permanently on your Windows PC:

1. Export your phone's full WhatsApp backup with [`KnugiHK/WhatsApp-Chat-Exporter`](https://github.com/KnugiHK/WhatsApp-Chat-Exporter) (`-j` JSON + media).
2. Copy the exported files (`result.json` + media folders) into **`<VAULT_DATA_DIR>\import\`** (for example `D:\WhatsAppVault\import\`).
3. Double-click **`import.bat`** — it imports everything inside Docker (no Python needed on Windows) and the background EmbeddingGemma 2 indexer embeds it automatically.

---

## Architecture

```
  Official WhatsApp App (Phone)
    ├── Native messaging/calls (keep phone tiny via Companion Mode or clearing media)
    ├── "Message Yourself" / "Vault AI" chat -> ask AI, fetch "!media <id>", tap Tailscale links
    └── Private Tailscale HTTPS PWA -> browse full threads & stream videos from Windows (0 phone storage)

  Windows PC (Docker Desktop — single `install.bat`)
    ├── wa-vault-postgres   (pgvector/pg17: immutable backup + HNSW 768-d vectors + FTS)
    ├── wa-vault-ollama     (embeddinggemma-2 multimodal text/image/audio + gemma3:4b; auto NVIDIA GPU)
    ├── wa-vault-tailscale  (private HTTPS *.ts.net proxy -> vault-api:8080, zero open ports)
    ├── wa-vault-api        (FastAPI indexer, hybrid RRF search, HTTP-Range media streaming, QR + PWA)
    └── wa-vault-bridge     (Go whatsmeow live archiver + in-WhatsApp Option C bot)
```

### Everyday Controls on Windows
* **Start / Update:** double-click `install.bat`
* **Stop:** double-click `stop.bat`
* **Import older export:** drop files in `<VAULT_DATA_DIR>\import\` and double-click `import.bat`
* **Keep PC awake:** set Windows Power settings to *Never sleep when plugged in* so live archiving and Tailscale stay reachable 24/7.
* **macOS note:** `./scripts/setup.sh` runs the same Dockerized stack on macOS (for Apple Silicon Metal GPU acceleration, you can optionally run Ollama natively on macOS and set `OLLAMA_BASE_URL=http://host.docker.internal:11434` in `.env`).
