"""Ollama EmbeddingGemma 2 (and text fallback) + local chat synthesis client."""

from __future__ import annotations

import base64
import logging
from pathlib import Path
from typing import Any

import httpx

from .config import Settings, settings as default_settings

logger = logging.getLogger(__name__)

# Size caps to keep multimodal embedding requests fast and memory-safe on Windows/Mac
MAX_IMAGE_EMBED_BYTES = 8 * 1024 * 1024   # 8 MB
MAX_AUDIO_EMBED_BYTES = 10 * 1024 * 1024  # 10 MB


def build_text_embed_payload(
    texts: list[str],
    model: str,
    dimensions: int,
) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "model": model,
        "input": texts,
    }
    if dimensions > 0:
        payload["dimensions"] = dimensions
    return payload


def build_multimodal_embed_payload(
    kind: str,
    raw_bytes: bytes,
    model: str,
    dimensions: int,
) -> dict[str, Any]:
    """Build an Ollama /api/embed payload for EmbeddingGemma 2 image or audio input."""
    if kind not in ("image", "audio"):
        raise ValueError(f"Unsupported multimodal kind: {kind}")
    b64 = base64.b64encode(raw_bytes).decode("ascii")
    payload: dict[str, Any] = {
        "model": model,
        "input": [{kind: b64}],
    }
    if dimensions > 0:
        payload["dimensions"] = dimensions
    return payload


class OllamaClient:
    def __init__(self, cfg: Settings | None = None):
        self.cfg = cfg or default_settings
        self.base_url = self.cfg.ollama_base_url.rstrip("/")

    def embed_texts(self, texts: list[str]) -> list[list[float]]:
        if not texts:
            return []
        payload = build_text_embed_payload(
            texts=texts,
            model=self.cfg.ollama_embed_model,
            dimensions=self.cfg.embed_dimensions,
        )
        with httpx.Client(timeout=120.0) as client:
            resp = client.post(f"{self.base_url}/api/embed", json=payload)
            resp.raise_for_status()
            data = resp.json()
        embeddings = data.get("embeddings")
        if not embeddings or len(embeddings) != len(texts):
            raise RuntimeError(f"Unexpected Ollama /api/embed response: keys={list(data.keys())}")
        return embeddings

    def embed_query(self, query: str) -> list[float]:
        return self.embed_texts([query])[0]

    def embed_media_file(self, kind: str, file_path: Path) -> list[float] | None:
        """Directly embed an image or audio file into EmbeddingGemma 2's unified 768-d space."""
        if not self.cfg.supports_multimodal_embeddings:
            return None
        if not file_path.exists():
            return None
        size = file_path.stat().st_size
        limit = MAX_IMAGE_EMBED_BYTES if kind == "image" else MAX_AUDIO_EMBED_BYTES
        if size == 0 or size > limit:
            logger.debug("Skipping multimodal embed for %s (size=%d)", file_path.name, size)
            return None

        raw = file_path.read_bytes()
        payload = build_multimodal_embed_payload(
            kind=kind,
            raw_bytes=raw,
            model=self.cfg.ollama_embed_model,
            dimensions=self.cfg.embed_dimensions,
        )
        try:
            with httpx.Client(timeout=120.0) as client:
                resp = client.post(f"{self.base_url}/api/embed", json=payload)
                resp.raise_for_status()
                data = resp.json()
            embeddings = data.get("embeddings") or []
            return embeddings[0] if embeddings else None
        except Exception as exc:
            logger.warning("Multimodal embed failed for %s (%s): %s", file_path.name, kind, exc)
            return None

    def synthesize_answer(self, query: str, context_blocks: list[str]) -> str:
        """Synthesize a concise, grounded answer from retrieved WhatsApp snippets."""
        if not self.cfg.ollama_chat_model.strip() or not context_blocks:
            return ""
        context_text = "\n\n---\n\n".join(context_blocks)
        messages = [
            {
                "role": "system",
                "content": (
                    "You are a private local WhatsApp archive assistant. "
                    "Answer the user's question concisely using ONLY the retrieved WhatsApp excerpts below. "
                    "Never guess or invent names, quotes, or dates. Cite [Excerpt N] and the chat name/date when relevant. "
                    "If the excerpts do not contain the answer, state 'Not mentioned in the retrieved messages.' "
                    "Keep the reply concise and readable on a phone screen."
                ),
            },
            {
                "role": "user",
                "content": f"Question: {query}\n\nRetrieved WhatsApp excerpts:\n{context_text}",
            },
        ]
        try:
            with httpx.Client(timeout=90.0) as client:
                payload: dict[str, Any] = {
                    "model": self.cfg.ollama_chat_model,
                    "messages": messages,
                    "stream": False,
                    "think": False,
                    "options": {
                        "temperature": 0.0,
                        "top_p": 0.2,
                        "repeat_penalty": 1.1,
                        "num_ctx": 8192,
                    },
                }
                resp = client.post(f"{self.base_url}/api/chat", json=payload)
                if resp.status_code == 400:
                    # Retry without `think` for models that do not support thinking mode toggle
                    payload.pop("think", None)
                    resp = client.post(f"{self.base_url}/api/chat", json=payload)
                resp.raise_for_status()
                data = resp.json()
            return (data.get("message") or {}).get("content", "").strip()
        except Exception as exc:
            logger.warning("Ollama chat synthesis unavailable (%s): %s", self.cfg.ollama_chat_model, exc)
            return ""
