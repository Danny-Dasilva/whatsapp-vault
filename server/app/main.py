"""FastAPI server: Multi-account AI search API, automated backups, HTTP-Range media streaming, and PWA."""

from __future__ import annotations

import io
import json
import logging
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

import httpx
from fastapi import FastAPI, HTTPException, Query
from fastapi.responses import FileResponse, Response
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, Field

from .backup import BackupScheduler, list_backups, run_pg_backup
from .config import settings
from .db import close_pool, ensure_schema, get_conn, init_pool
from .indexer import VaultIndexer
from .search import ask_vault

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s %(levelname)s [%(name)s] %(message)s",
)

STATIC_DIR = Path(__file__).parent / "static"
indexer = VaultIndexer()
backup_scheduler = BackupScheduler()


@asynccontextmanager
async def lifespan(_app: FastAPI):
    init_pool()
    ensure_schema()
    indexer.start()
    backup_scheduler.start()
    try:
        yield
    finally:
        backup_scheduler.stop()
        indexer.stop()
        close_pool()


app = FastAPI(title="WhatsApp Vault", version="1.2.0", lifespan=lifespan)


class AskRequest(BaseModel):
    query: str = Field(..., min_length=1, max_length=1000)
    top_k: int = Field(default=6, ge=1, le=20)
    synthesize: bool = True
    chat_jid: str | None = None
    account_id: str | None = None


class CreateAccountRequest(BaseModel):
    label: str = Field(default="", max_length=60)


class ReindexRequest(BaseModel):
    full: bool = False


def _render_qr_svg(code: str) -> Response:
    import segno

    qr = segno.make(code, error="l")
    buf = io.BytesIO()
    qr.save(buf, kind="svg", scale=7, border=2, dark="#111b21", light="#ffffff")
    return Response(
        content=buf.getvalue(),
        media_type="image/svg+xml",
        headers={"Cache-Control": "no-store"},
    )


def _fetch_bridge_accounts() -> list[dict[str, Any]]:
    url = settings.bridge_admin_url.rstrip("/") + "/internal/accounts"
    try:
        with httpx.Client(timeout=4.0) as client:
            resp = client.get(url)
            if resp.status_code == 200:
                return resp.json().get("accounts") or []
    except Exception:
        pass
    return []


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
    live = _fetch_bridge_accounts()
    for acc in live:
        if acc.get("has_qr"):
            return {
                "state": "qr",
                "account_id": acc.get("id", ""),
                "label": acc.get("label", ""),
                "jid": acc.get("jid", ""),
                "has_qr": True,
                "updated_at": acc.get("updated_at", ""),
            }
    if any(acc.get("status") == "connected" for acc in live):
        first = next(acc for acc in live if acc.get("status") == "connected")
        return {
            "state": "connected",
            "account_id": first.get("id", ""),
            "label": first.get("label", ""),
            "jid": first.get("jid", ""),
            "has_qr": False,
            "updated_at": first.get("updated_at", ""),
        }
    st = _read_qr_status()
    return {
        "state": st.get("state", "starting"),
        "jid": st.get("jid", ""),
        "has_qr": bool(st.get("state") == "qr" and st.get("code")),
        "updated_at": st.get("updated_at", ""),
    }


@app.get("/api/qr.svg")
def qr_svg():
    live = _fetch_bridge_accounts()
    for acc in live:
        if acc.get("has_qr") and acc.get("qr_code"):
            return _render_qr_svg(str(acc["qr_code"]))
    st = _read_qr_status()
    code = st.get("code", "")
    if st.get("state") != "qr" or not code:
        raise HTTPException(status_code=404, detail="No active QR code")
    return _render_qr_svg(code)


@app.get("/api/accounts")
def list_accounts() -> dict[str, Any]:
    live = _fetch_bridge_accounts()
    by_id: dict[str, dict[str, Any]] = {}
    with get_conn() as conn:
        for row in conn.execute("SELECT id, label, jid, status, updated_at FROM accounts ORDER BY id ASC").fetchall():
            by_id[row["id"]] = {
                "id": row["id"],
                "label": row["label"] or row["id"],
                "jid": row["jid"],
                "status": row["status"],
                "has_qr": False,
                "updated_at": row["updated_at"].isoformat() if hasattr(row["updated_at"], "isoformat") else str(row["updated_at"]),
            }
    for acc in live:
        by_id[acc["id"]] = {
            "id": acc["id"],
            "label": acc.get("label") or acc["id"],
            "jid": acc.get("jid", ""),
            "status": acc.get("status", "starting"),
            "has_qr": bool(acc.get("has_qr")),
            "updated_at": acc.get("updated_at", ""),
        }
    ordered = sorted(by_id.values(), key=lambda x: (x["id"] != "default", x["id"]))
    return {"accounts": ordered}


@app.post("/api/accounts")
def create_account(req: CreateAccountRequest) -> dict[str, Any]:
    url = settings.bridge_admin_url.rstrip("/") + "/internal/accounts"
    try:
        with httpx.Client(timeout=10.0) as client:
            resp = client.post(url, json={"label": req.label.strip()})
            resp.raise_for_status()
            data = resp.json()
            data.pop("qr_code", None)
            return data
    except Exception as exc:
        raise HTTPException(status_code=502, detail=f"Bridge unavailable: {exc}")


@app.get("/api/accounts/{account_id}/qr.svg")
def account_qr_svg(account_id: str):
    for acc in _fetch_bridge_accounts():
        if acc.get("id") == account_id and acc.get("has_qr") and acc.get("qr_code"):
            return _render_qr_svg(str(acc["qr_code"]))
    raise HTTPException(status_code=404, detail="No active QR code for account")


@app.delete("/api/accounts/{account_id}")
def delete_account(account_id: str) -> dict[str, Any]:
    url = settings.bridge_admin_url.rstrip("/") + f"/internal/accounts/{account_id}"
    try:
        with httpx.Client(timeout=15.0) as client:
            resp = client.delete(url)
            resp.raise_for_status()
            return resp.json()
    except Exception as exc:
        raise HTTPException(status_code=502, detail=f"Could not unlink account: {exc}")


@app.get("/api/backups")
def api_list_backups() -> dict[str, Any]:
    return {"backups": list_backups()}


@app.post("/api/backups")
def api_create_backup() -> dict[str, Any]:
    try:
        return run_pg_backup()
    except Exception as exc:
        raise HTTPException(status_code=500, detail=f"Backup failed: {exc}")


@app.get("/api/stats")
def stats() -> dict[str, Any]:
    with get_conn() as conn:
        row = conn.execute(
            """
            SELECT
                (SELECT COUNT(*) FROM accounts WHERE status = 'connected') AS connected_accounts,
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
    account_id: str | None = Query(default=None),
    limit: int = Query(default=150, ge=1, le=500),
) -> list[dict[str, Any]]:
    clauses: list[str] = []
    params: list[Any] = []
    if q.strip():
        like = f"%{q.strip()}%"
        clauses.append("(c.name ILIKE %s OR c.jid ILIKE %s)")
        params.extend([like, like])
    if account_id:
        clauses.append("c.account_id = %s")
        params.append(account_id)
    where_sql = ("WHERE " + " AND ".join(clauses)) if clauses else ""
    params.append(limit)
    with get_conn() as conn:
        rows = conn.execute(
            f"""
            SELECT c.jid, c.account_id, COALESCE(NULLIF(a.label, ''), c.account_id) AS account_label,
                   COALESCE(NULLIF(c.name, ''), c.raw_jid, c.jid) AS name, c.is_group,
                   c.last_message_at, c.message_count
            FROM chats c
            LEFT JOIN accounts a ON a.id = c.account_id
            {where_sql}
            ORDER BY c.last_message_at DESC NULLS LAST
            LIMIT %s
            """,
            params,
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
            """
            SELECT c.jid, c.account_id, COALESCE(NULLIF(a.label, ''), c.account_id) AS account_label,
                   COALESCE(NULLIF(c.name, ''), c.raw_jid, c.jid) AS name, c.is_group, c.message_count
            FROM chats c
            LEFT JOIN accounts a ON a.id = c.account_id
            WHERE c.jid = %s
            """,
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
        account_id=req.account_id,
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
