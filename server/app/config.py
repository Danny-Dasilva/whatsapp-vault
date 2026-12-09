from pathlib import Path
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=".env", extra="ignore")

    database_url: str = "postgresql://vault:change_me_strong_password@localhost:5432/whatsapp_vault"
    media_dir: Path = Path("/data/media")
    qr_dir: Path = Path("/data/qr")
    backup_dir: Path = Path("/data/backups")
    bridge_admin_url: str = "http://wa-bridge:8090"
    tailscale_base_url: str = "http://localhost:8080"
    tailscale_socket: Path = Path("/var/run/tailscale/tailscaled.sock")
    tailscale_socket_2: Path | None = Path("/var/run/tailscale-2/tailscaled.sock")

    # Automated SQL backups to Windows/Mac host folder
    backup_interval_hours: int = 24
    backup_retain_count: int = 14

    # Ollama (runs containerized at http://ollama:11434 by default)
    ollama_base_url: str = "http://ollama:11434"
    ollama_embed_model: str = "embeddinggemma-2"
    embed_dimensions: int = 768
    embed_multimodal: bool = True
    ollama_chat_model: str = "granite4:micro-h"

    # Optional voice-note transcription (faster-whisper)
    enable_whisper: bool = False
    whisper_model: str = "small"
    whisper_device: str = "auto"

    # Background indexer settings
    index_poll_seconds: int = 15
    chunk_max_messages: int = 12
    chunk_gap_minutes: int = 20

    @property
    def normalized_tailscale_url(self) -> str:
        return self.tailscale_base_url.rstrip("/")

    @property
    def supports_multimodal_embeddings(self) -> bool:
        return self.embed_multimodal and "embeddinggemma-2" in self.ollama_embed_model.lower()


settings = Settings()
