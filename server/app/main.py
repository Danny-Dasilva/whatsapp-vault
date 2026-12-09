"""FastAPI server: Option C AI search API, HTTP-Range media streaming, and Tailscale mobile PWA."""

from __future__ import annotations

import io
import json
import logging
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

from fastapi import FastAPI, HTTPException, Query
from fastapi.responses import FileResponse, Response
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, Field

from .config import settings
from .db import close_pool, get_conn, init_pool
from .indexer import VaultIndexer
from .search import ask_vault

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s %(levelname)s [%(name)s] %(message)s",
)

STATIC_DIR = Path(__file__).parent / "static"
indexer = VaultIndexer()


@asynccontextmanager
async def lifespan(_app: FastAPI):
    init_pool()
    indexer.start()
    try:
        yield
    finally:
        indexer.stop()
        close_pool()


app = FastAPI(title="WhatsApp Vault", version="1.0.0", lifespan=lifespan)


class AskRequest(BaseModel):
    query: str = Field(..., min_length=1, max_length=1000)
    top_k: int = Field(default=6, ge=1, le=20)
    synthesize: bool = True
    chat_jid: str | None = None


class ReindexRequest(BaseModel):
    full: bool = False


@app.get("/api/health")
def health() -> dict[str, Any]:
    with get_conn() as conn:
        conn.execute("SELECT 1")
    return {
        "status": "ok",
        "embed_model": settings.ollama_embed_model,
        "multimodal": settings.supports_multimodal_embeddings,
        "chat_model": settings.ollama_chat_model,
    }


def _read_qr_status() -> dict[str, Any]:
    status_file = settings.qr_dir / "status.json"
    if not status_file.is_file():
        return {"state": "starting", "code": "", "jid": "", "updated_at": ""}
    try:
        data = json.loads(status_file.read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else {"state": "starting", "code": "", "jid": ""}
    except Exception:
        return {"state": "starting", "code": "", "jid": ""}


@app.get("/api/qr")
def qr_status() -> dict[str, Any]:
    st = _read_qr_status()
    return {
        "state": st.get("state", "starting"),
        "jid": st.get("jid", ""),
        "has_qr": bool(st.get("state") == "qr" and st.get("code")),
        "updated_at": st.get("updated_at", ""),
    }


@app.get("/api/qr.svg")
def qr_svg():
    st = _read_qr_status()
    code = st.get("code", "")
    if st.get("state") != "qr" or not code:
        raise HTTPException(status_code=404, detail="No active QR code")
    import segno

    qr = segno.make(code, error="l")
    buf = io.BytesIO()
    qr.save(buf, kind="svg", scale=7, border=2, dark="#111b21", light="#ffffff")
    return Response(
        content=buf.getvalue(),
        media_type="image/svg+xml",
        headers={"Cache-Control": "no-store"},
    )


@app.get("/api/stats")
def stats() -> dict[str, Any]:
    with get_conn() as conn:
        row = conn.execute(
            """
            SELECT
                (SELECT COUNT(*) FROM chats) AS chats,
                (SELECT COUNT(*) FROM messages) AS messages,
                (SELECT COUNT(*) FROM messages WHERE indexed_at IS NULL) AS pending_messages,
                (SELECT COUNT(*) FROM media) AS media_files,
                (SELECT COALESCE(SUM(file_size), 0) FROM media) AS media_bytes,
                (SELECT COUNT(*) FROM search_chunks) AS chunks,
                (SELECT MIN(timestamp) FROM messages) AS oldest_message,
                (SELECT MAX(timestamp) FROM messages) AS newest_message
            """
        ).fetchone()
    return {
        **row,
        "embed_model": settings.ollama_embed_model,
        "multimodal": settings.supports_multimodal_embeddings,
        "tailscale_base_url": settings.normalized_tailscale_url,
    }


@app.get("/api/chats")
def list_chats(
    q: str = Query(default="", max_length=200),
    limit: int = Query(default=100, ge=1, le=500),
) -> list[dict[str, Any]]:
    with get_conn() as conn:
        if q.strip():
            like = f"%{q.strip()}%"
            rows = conn.execute(
                """
                SELECT jid, COALESCE(NULLIF(name, ''), jid) AS name, is_group,
                       last_message_at, message_count
                FROM chats
                WHERE name ILIKE %s OR jid ILIKE %s
                ORDER BY last_message_at DESC NULLS LAST
                LIMIT %s
                """,
                (like, like, limit),
            ).fetchall()
        else:
            rows = conn.execute(
                """
                SELECT jid, COALESCE(NULLIF(name, ''), jid) AS name, is_group,
                       last_message_at, message_count
                FROM chats
                ORDER BY last_message_at DESC NULLS LAST
                LIMIT %s
                """,
                (limit,),
            ).fetchall()
    return rows


@app.get("/api/chats/{chat_jid}/messages")
def get_chat_messages(
    chat_jid: str,
    around_id: int | None = Query(default=None),
    before_id: int | None = Query(default=None),
    limit: int = Query(default=60, ge=1, le=200),
) -> dict[str, Any]:
    with get_conn() as conn:
        chat = conn.execute(
            "SELECT jid, COALESCE(NULLIF(name, ''), jid) AS name, is_group, message_count FROM chats WHERE jid = %s",
            (chat_jid,),
        ).fetchone()
        if not chat:
            raise HTTPException(status_code=404, detail="Chat not found")

        if around_id is not None:
            half = max(limit // 2, 15)
            rows = conn.execute(
                """
                (
                    SELECT m.id, m.wa_message_id, m.sender_jid, m.sender_name, m.is_from_me,
                           m.timestamp, m.message_type, m.body, m.caption, m.transcript,
                           m.is_deleted_remotely, m.source,
                           med.id AS media_id, med.media_type, med.mime_type, med.file_name,
                           med.file_size, med.duration_sec
                    FROM messages m
                    LEFT JOIN media med ON med.message_id = m.id
                    WHERE m.chat_jid = %s AND m.id <= %s
                    ORDER BY m.id DESC
                    LIMIT %s
                )
                UNION ALL
                (
                    SELECT m.id, m.wa_message_id, m.sender_jid, m.sender_name, m.is_from_me,
                           m.timestamp, m.message_type, m.body, m.caption, m.transcript,
                           m.is_deleted_remotely, m.source,
                           med.id AS media_id, med.media_type, med.mime_type, med.file_name,
                           med.file_size, med.duration_sec
                    FROM messages m
                    LEFT JOIN media med ON med.message_id = m.id
                    WHERE m.chat_jid = %s AND m.id > %s
                    ORDER BY m.id ASC
                    LIMIT %s
                )
                ORDER BY timestamp ASC, id ASC
                """,
                (chat_jid, around_id, half, chat_jid, around_id, half),
            ).fetchall()
        elif before_id is not None:
            rows = conn.execute(
                """
                SELECT * FROM (
                    SELECT m.id, m.wa_message_id, m.sender_jid, m.sender_name, m.is_from_me,
                           m.timestamp, m.message_type, m.body, m.caption, m.transcript,
                           m.is_deleted_remotely, m.source,
                           med.id AS media_id, med.media_type, med.mime_type, med.file_name,
                           med.file_size, med.duration_sec
                    FROM messages m
                    LEFT JOIN media med ON med.message_id = m.id
                    WHERE m.chat_jid = %s AND m.id < %s
                    ORDER BY m.id DESC
                    LIMIT %s
                ) sub
                ORDER BY timestamp ASC, id ASC
                """,
                (chat_jid, before_id, limit),
            ).fetchall()
        else:
            rows = conn.execute(
                """
                SELECT * FROM (
                    SELECT m.id, m.wa_message_id, m.sender_jid, m.sender_name, m.is_from_me,
                           m.timestamp, m.message_type, m.body, m.caption, m.transcript,
                           m.is_deleted_remotely, m.source,
                           med.id AS media_id, med.media_type, med.mime_type, med.file_name,
                           med.file_size, med.duration_sec
                    FROM messages m
                    LEFT JOIN media med ON med.message_id = m.id
                    WHERE m.chat_jid = %s
                    ORDER BY m.timestamp DESC, m.id DESC
                    LIMIT %s
                ) sub
                ORDER BY timestamp ASC, id ASC
                """,
                (chat_jid, limit),
            ).fetchall()

    return {"chat": chat, "messages": rows}


@app.get("/api/media/{media_id}")
def stream_media(media_id: int):
    """Serve archived media with HTTP Range support for mobile video/audio streaming."""
    with get_conn() as conn:
        row = conn.execute(
            "SELECT rel_path, mime_type, file_name FROM media WHERE id = %s",
            (media_id,),
        ).fetchone()
    if not row:
        raise HTTPException(status_code=404, detail="Media not found")

    media_root = settings.media_dir.resolve()
    target = (media_root / Path(row["rel_path"])).resolve()
    try:
        target.relative_to(media_root)
    except ValueError:
        raise HTTPException(status_code=403, detail="Invalid media path")

    if not target.is_file():
        raise HTTPException(status_code=404, detail="Media file missing on disk")

    return FileResponse(
        path=target,
        media_type=row["mime_type"] or "application/octet-stream",
        filename=row["file_name"] or target.name,
        content_disposition_type="inline",
    )


@app.post("/api/ask")
def api_ask(req: AskRequest) -> dict[str, Any]:
    return ask_vault(
        query=req.query,
        top_k=req.top_k,
        synthesize=req.synthesize,
        chat_jid=req.chat_jid,
    )


@app.post("/api/reindex")
def api_reindex(req: ReindexRequest) -> dict[str, Any]:
    if req.full:
        with get_conn() as conn:
            conn.execute("TRUNCATE TABLE search_chunks")
            conn.execute("UPDATE messages SET indexed_at = NULL")
            conn.execute("UPDATE media SET media_embedded = FALSE")
            conn.commit()
    did_work = indexer.index_once()
    return {"triggered": True, "did_work": did_work}


app.mount("/static", StaticFiles(directory=STATIC_DIR), name="static")


@app.get("/")
def serve_index():
    return FileResponse(STATIC_DIR / "index.html")
