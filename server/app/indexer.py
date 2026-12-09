"""Background indexer: groups messages into conversational windows, transcribes audio, and embeds with EmbeddingGemma 2."""

from __future__ import annotations

import logging
import threading
import time
from dataclasses import dataclass
from datetime import datetime, timedelta
from pathlib import Path
from typing import Any

from .config import settings
from .db import format_pgvector, get_conn
from .embeddings import OllamaClient

logger = logging.getLogger(__name__)


@dataclass
class ConversationChunk:
    account_id: str
    chat_jid: str
    chat_name: str
    first_message_id: int
    last_message_id: int
    started_at: datetime
    ended_at: datetime
    content: str
    message_ids: list[int]


def render_message_line(msg: dict[str, Any]) -> str:
    ts = msg["timestamp"]
    ts_str = ts.strftime("%Y-%m-%d %H:%M") if isinstance(ts, datetime) else str(ts)
    sender = "Me" if msg.get("is_from_me") else (msg.get("sender_name") or msg.get("sender_jid") or "Unknown")
    parts: list[str] = []
    if msg.get("body"):
        parts.append(str(msg["body"]).strip())
    if msg.get("caption"):
        parts.append(str(msg["caption"]).strip())
    if msg.get("transcript"):
        parts.append(f"[Voice transcript]: {str(msg['transcript']).strip()}")
    if not parts:
        mtype = msg.get("message_type") or "media"
        parts.append(f"[{mtype}]")
    return f"[{ts_str}] {sender}: {' '.join(parts)}"


def group_messages_into_chunks(
    messages: list[dict[str, Any]],
    max_messages: int = 12,
    gap_minutes: int = 20,
) -> list[ConversationChunk]:
    """Group sequential messages within a single chat into coherent conversational windows."""
    if not messages:
        return []

    max_gap = timedelta(minutes=gap_minutes)
    chunks: list[ConversationChunk] = []
    current: list[dict[str, Any]] = []

    def flush() -> None:
        if not current:
            return
        first = current[0]
        last = current[-1]
        chat_name = first.get("chat_name") or first["chat_jid"]
        header = f"Chat: {chat_name}\n"
        body = "\n".join(render_message_line(m) for m in current)
        chunks.append(
            ConversationChunk(
                account_id=str(first.get("account_id") or "default"),
                chat_jid=first["chat_jid"],
                chat_name=chat_name,
                first_message_id=int(first["id"]),
                last_message_id=int(last["id"]),
                started_at=first["timestamp"],
                ended_at=last["timestamp"],
                content=header + body,
                message_ids=[int(m["id"]) for m in current],
            )
        )
        current.clear()

    for msg in messages:
        if not current:
            current.append(msg)
            continue
        prev = current[-1]
        same_chat = msg["chat_jid"] == prev["chat_jid"]
        within_gap = (msg["timestamp"] - prev["timestamp"]) <= max_gap
        if same_chat and within_gap and len(current) < max_messages:
            current.append(msg)
        else:
            flush()
            current.append(msg)

    flush()
    return chunks


class VaultIndexer:
    def __init__(self, ollama: OllamaClient | None = None):
        self.ollama = ollama or OllamaClient(settings)
        self._stop_event = threading.Event()
        self._thread: threading.Thread | None = None
        self._whisper_model = None

    def start(self) -> None:
        if self._thread and self._thread.is_alive():
            return
        self._stop_event.clear()
        self._thread = threading.Thread(target=self._run_loop, name="vault-indexer", daemon=True)
        self._thread.start()
        logger.info(
            "Background indexer started (model=%s, multimodal=%s, whisper=%s)",
            settings.ollama_embed_model,
            settings.supports_multimodal_embeddings,
            settings.enable_whisper,
        )

    def stop(self) -> None:
        self._stop_event.set()
        if self._thread:
            self._thread.join(timeout=5)

    def _run_loop(self) -> None:
        while not self._stop_event.is_set():
            try:
                did_work = self.index_once()
                if did_work:
                    continue  # immediately process next batch if backlog exists
            except Exception as exc:
                logger.warning("Indexer cycle error (will retry): %s", exc)
            self._stop_event.wait(settings.index_poll_seconds)

    def _maybe_transcribe_audio(self, rel_path: str) -> str:
        if not settings.enable_whisper:
            return ""
        full_path = settings.media_dir / Path(rel_path)
        if not full_path.exists():
            return ""
        try:
            if self._whisper_model is None:
                from faster_whisper import WhisperModel  # type: ignore

                device = settings.whisper_device
                compute_type = "float16" if device == "cuda" else "int8"
                self._whisper_model = WhisperModel(settings.whisper_model, device=device, compute_type=compute_type)
            segments, _ = self._whisper_model.transcribe(str(full_path), vad_filter=True)
            return " ".join(seg.text.strip() for seg in segments if seg.text.strip()).strip()
        except Exception as exc:
            logger.warning("Whisper transcription failed for %s: %s", rel_path, exc)
            return ""

    def index_once(self, batch_limit: int = 120) -> bool:
        did_work = False

        # 1. Optional Whisper transcription for unindexed audio messages
        if settings.enable_whisper:
            with get_conn() as conn:
                audio_rows = conn.execute(
                    """
                    SELECT m.id, med.rel_path
                    FROM messages m
                    JOIN media med ON med.message_id = m.id
                    WHERE m.indexed_at IS NULL
                      AND med.media_type = 'audio'
                      AND m.transcript = ''
                    ORDER BY m.timestamp ASC
                    LIMIT 10
                    """
                ).fetchall()
            for row in audio_rows:
                transcript = self._maybe_transcribe_audio(row["rel_path"])
                if transcript:
                    with get_conn() as conn:
                        conn.execute(
                            "UPDATE messages SET transcript = %s WHERE id = %s",
                            (transcript, row["id"]),
                        )
                        conn.commit()
                    did_work = True

        # 2. Group unindexed text/caption/transcript messages into conversation chunks
        with get_conn() as conn:
            rows = conn.execute(
                """
                SELECT m.id, m.account_id, m.chat_jid, c.name AS chat_name, m.sender_jid, m.sender_name,
                       m.is_from_me, m.timestamp, m.message_type, m.body, m.caption, m.transcript
                FROM messages m
                JOIN chats c ON c.jid = m.chat_jid
                WHERE m.indexed_at IS NULL
                ORDER BY m.chat_jid ASC, m.timestamp ASC, m.id ASC
                LIMIT %s
                """,
                (batch_limit,),
            ).fetchall()

        if rows:
            chunks = group_messages_into_chunks(
                rows,
                max_messages=settings.chunk_max_messages,
                gap_minutes=settings.chunk_gap_minutes,
            )
            vectors = self.ollama.embed_texts([c.content for c in chunks])
            with get_conn() as conn:
                for chunk, vec in zip(chunks, vectors):
                    conn.execute(
                        """
                        INSERT INTO search_chunks (
                            account_id, chat_jid, chunk_type, first_message_id, last_message_id,
                            media_id, started_at, ended_at, content, embed_model, embedding
                        )
                        VALUES (%s, %s, 'conversation', %s, %s, NULL, %s, %s, %s, %s, %s::vector)
                        ON CONFLICT (chunk_type, first_message_id, last_message_id, COALESCE(media_id, 0))
                        DO UPDATE SET content = EXCLUDED.content, embedding = EXCLUDED.embedding
                        """,
                        (
                            chunk.account_id,
                            chunk.chat_jid,
                            chunk.first_message_id,
                            chunk.last_message_id,
                            chunk.started_at,
                            chunk.ended_at,
                            chunk.content,
                            settings.ollama_embed_model,
                            format_pgvector(vec),
                        ),
                    )
                    conn.execute(
                        "UPDATE messages SET indexed_at = NOW() WHERE id = ANY(%s)",
                        (chunk.message_ids,),
                    )
                conn.commit()
            logger.info("Indexed %d messages into %d conversation chunks", len(rows), len(chunks))
            did_work = True

        # 3. Direct multimodal media indexing with EmbeddingGemma 2 (images & audio)
        if settings.supports_multimodal_embeddings:
            with get_conn() as conn:
                media_rows = conn.execute(
                    """
                    SELECT med.id AS media_id, med.account_id, med.message_id, med.chat_jid, med.media_type,
                           med.rel_path, med.file_name, m.timestamp, m.sender_name, m.is_from_me,
                           m.caption, m.transcript, c.name AS chat_name
                    FROM media med
                    JOIN messages m ON m.id = med.message_id
                    JOIN chats c ON c.jid = med.chat_jid
                    WHERE med.media_embedded = FALSE
                      AND med.media_type IN ('image', 'audio')
                    ORDER BY m.timestamp DESC
                    LIMIT 12
                    """
                ).fetchall()

            for mrow in media_rows:
                full_path = settings.media_dir / Path(mrow["rel_path"])
                vec = self.ollama.embed_media_file(mrow["media_type"], full_path)
                with get_conn() as conn:
                    if vec is not None:
                        sender = "Me" if mrow["is_from_me"] else (mrow["sender_name"] or "Unknown")
                        label = mrow["caption"] or mrow["transcript"] or mrow["file_name"] or mrow["media_type"]
                        desc = f"Chat: {mrow['chat_name'] or mrow['chat_jid']}\n[{mrow['timestamp'].strftime('%Y-%m-%d %H:%M')}] {sender} sent {mrow['media_type']}: {label}"
                        conn.execute(
                            """
                            INSERT INTO search_chunks (
                                account_id, chat_jid, chunk_type, first_message_id, last_message_id,
                                media_id, started_at, ended_at, content, embed_model, embedding
                            )
                            VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s::vector)
                            ON CONFLICT (chunk_type, first_message_id, last_message_id, COALESCE(media_id, 0))
                            DO UPDATE SET content = EXCLUDED.content, embedding = EXCLUDED.embedding
                            """,
                            (
                                mrow["account_id"] or "default",
                                mrow["chat_jid"],
                                mrow["media_type"],
                                mrow["message_id"],
                                mrow["message_id"],
                                mrow["media_id"],
                                mrow["timestamp"],
                                mrow["timestamp"],
                                desc,
                                settings.ollama_embed_model,
                                format_pgvector(vec),
                            ),
                        )
                    conn.execute("UPDATE media SET media_embedded = TRUE WHERE id = %s", (mrow["media_id"],))
                    conn.commit()
                did_work = True

        return did_work
