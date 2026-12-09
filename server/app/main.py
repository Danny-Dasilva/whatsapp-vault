"""FastAPI server: Multi-account AI search, per-account routing/PIN login, Tailscale LocalAPI, and backups."""

from __future__ import annotations

import io
import json
import logging
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

import httpx
from fastapi import FastAPI, HTTPException, Query, Request, Response
from fastapi.responses import FileResponse
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, Field

from .auth import (
    SESSION_COOKIE_NAME,
    SESSION_TTL_SECONDS,
    hash_passcode,
    parse_session,
    sign_session,
    slugify,
    verify_passcode,
)
from .backup import BackupScheduler, list_backups, run_account_backup, run_all_backups
from .config import settings
from .db import close_pool, ensure_schema, get_conn, init_pool
from .indexer import VaultIndexer
from .search import ask_vault
from .tailscale_mgr import TailscaleKeeper, get_all_tailscale_status, repair_all_tailscale

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s %(levelname)s [%(name)s] %(message)s",
)

STATIC_DIR = Path(__file__).parent / "static"
indexer = VaultIndexer()
backup_scheduler = BackupScheduler()
tailscale_keeper = TailscaleKeeper()


@asynccontextmanager
async def lifespan(_app: FastAPI):
    init_pool()
    ensure_schema()
    indexer.start()
    backup_scheduler.start()
    tailscale_keeper.start()
    try:
        yield
    finally:
        tailscale_keeper.stop()
        backup_scheduler.stop()
        indexer.stop()
        close_pool()


app = FastAPI(title="WhatsApp Vault", version="1.3.0", lifespan=lifespan)


class AskRequest(BaseModel):
    query: str = Field(..., min_length=1, max_length=1000)
    top_k: int = Field(default=6, ge=1, le=20)
    synthesize: bool = True
    chat_jid: str | None = None
    account_id: str | None = None


class CreateAccountRequest(BaseModel):
    label: str = Field(default="", max_length=60)
    slug: str = Field(default="", max_length=40)
    custom_hostname: str = Field(default="", max_length=255)
    passcode: str = Field(default="", max_length=64)


class UpdateAccountRequest(BaseModel):
    label: str | None = Field(default=None, max_length=60)
    slug: str | None = Field(default=None, max_length=40)
    custom_hostname: str | None = Field(default=None, max_length=255)
    passcode: str | None = Field(default=None, max_length=64)
    clear_passcode: bool = False


class LoginRequest(BaseModel):
    account_id: str = Field(..., min_length=1, max_length=120)
    passcode: str = Field(default="", max_length=64)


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


def _extract_host(request: Request) -> str:
    raw = (request.headers.get("x-forwarded-host") or request.headers.get("host") or "").strip().lower()
    if ":" in raw:
        raw = raw.split(":", 1)[0]
    return raw.rstrip(".")


def _is_local_request(request: Request) -> bool:
    host = _extract_host(request)
    return host in ("127.0.0.1", "localhost", "::1")


def _find_account_by_hostname(host: str) -> dict[str, Any] | None:
    if not host or host in ("127.0.0.1", "localhost", "::1"):
        return None
    with get_conn() as conn:
        row = conn.execute(
            """
            SELECT id, label, slug, custom_hostname, passcode_hash
            FROM accounts
            WHERE LOWER(TRIM(BOTH '.' FROM custom_hostname)) = %s
               OR (custom_hostname <> '' AND %s LIKE LOWER(custom_hostname) || '.%%')
            LIMIT 1
            """,
            (host, host),
        ).fetchone()
    return row


def _find_account_by_id_or_slug(identifier: str) -> dict[str, Any] | None:
    clean = identifier.strip()
    if not clean:
        return None
    with get_conn() as conn:
        row = conn.execute(
            """
            SELECT id, label, slug, custom_hostname, passcode_hash
            FROM accounts
            WHERE id = %s OR LOWER(slug) = LOWER(%s)
            LIMIT 1
            """,
            (clean, clean),
        ).fetchone()
    return row


def _resolve_access(request: Request, requested_account_id: str | None = None) -> dict[str, Any]:
    """
    Resolve active account scoping & PIN lock state from Host header + signed session cookie.
    - Host matching an account's `custom_hostname` locks that hostname strictly to that account.
    - Localhost desktop has seamless admin access unless explicitly scoped.
    - Remote Tailscale requests honor per-account PIN locks & session cookies.
    """
    host = _extract_host(request)
    is_local = _is_local_request(request)
    host_acct = _find_account_by_hostname(host)
    sess = parse_session(request.cookies.get(SESSION_COOKIE_NAME))

    forced_account_id: str | None = host_acct["id"] if host_acct else None
    cookie_account_id: str | None = sess.get("aid") if sess else None
    is_admin = bool(is_local or (sess and sess.get("adm")))

    effective_account_id = forced_account_id or requested_account_id or (None if is_admin else cookie_account_id)

    # Check if the target account requires a PIN unlock on remote devices
    locked = False
    locked_account: dict[str, Any] | None = None
    if not is_local:
        target_id = forced_account_id or effective_account_id
        if target_id:
            acct = _find_account_by_id_or_slug(target_id)
            if acct and acct.get("passcode_hash"):
                unlocked = bool(sess and (sess.get("adm") or sess.get("aid") == acct["id"]))
                if not unlocked:
                    locked = True
                    locked_account = acct
        else:
            # If ANY account has a passcode set and user has no session cookie on a remote host,
            # require choosing & signing into an account rather than exposing protected accounts.
            with get_conn() as conn:
                protected = conn.execute(
                    "SELECT id, label, slug FROM accounts WHERE passcode_hash <> '' ORDER BY id ASC LIMIT 1"
                ).fetchone()
            if protected and not sess:
                locked = True
                locked_account = protected

    return {
        "host": host,
        "is_local": is_local,
        "is_admin": is_admin,
        "forced_account_id": forced_account_id,
        "active_account_id": effective_account_id,
        "locked": locked,
        "locked_account_id": locked_account["id"] if locked_account else None,
        "locked_account_label": (locked_account.get("label") or locked_account["id"]) if locked_account else "",
    }


def _require_unlocked(request: Request, requested_account_id: str | None = None) -> dict[str, Any]:
    access = _resolve_access(request, requested_account_id)
    if access["locked"]:
        raise HTTPException(status_code=401, detail="Account PIN required")
    return access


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


@app.get("/api/session")
def get_session(request: Request, account_id: str | None = Query(default=None)) -> dict[str, Any]:
    return _resolve_access(request, account_id)


@app.post("/api/auth/login")
def auth_login(req: LoginRequest, request: Request, response: Response) -> dict[str, Any]:
    acct = _find_account_by_id_or_slug(req.account_id)
    if not acct:
        raise HTTPException(status_code=404, detail="Account not found")
    if acct.get("passcode_hash") and not verify_passcode(req.passcode, acct["passcode_hash"]):
        raise HTTPException(status_code=401, detail="Invalid PIN")

    token = sign_session(account_id=acct["id"], is_admin=_is_local_request(request))
    is_https = request.url.scheme == "https" or request.headers.get("x-forwarded-proto") == "https"
    response.set_cookie(
        key=SESSION_COOKIE_NAME,
        value=token,
        max_age=SESSION_TTL_SECONDS,
        httponly=True,
        samesite="lax",
        secure=is_https,
    )
    return {
        "authenticated": True,
        "account_id": acct["id"],
        "label": acct.get("label") or acct["id"],
        "slug": acct.get("slug") or acct["id"],
    }


@app.post("/api/auth/logout")
def auth_logout(response: Response) -> dict[str, Any]:
    response.delete_cookie(SESSION_COOKIE_NAME)
    return {"logged_out": True}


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
def list_accounts(request: Request) -> dict[str, Any]:
    access = _resolve_access(request)
    live = _fetch_bridge_accounts()
    by_id: dict[str, dict[str, Any]] = {}
    with get_conn() as conn:
        rows = conn.execute(
            """
            SELECT a.id, a.label, a.slug, a.custom_hostname,
                   (a.passcode_hash <> '') AS has_passcode,
                   a.jid, a.status, a.updated_at,
                   (SELECT COUNT(*) FROM chats c WHERE c.account_id = a.id) AS chat_count,
                   (SELECT COUNT(*) FROM messages m WHERE m.account_id = a.id) AS message_count,
                   (SELECT COALESCE(SUM(med.file_size), 0) FROM media med WHERE med.account_id = a.id) AS media_bytes
            FROM accounts a
            ORDER BY a.id ASC
            """
        ).fetchall()
        for row in rows:
            by_id[row["id"]] = {
                "id": row["id"],
                "label": row["label"] or row["id"],
                "slug": row["slug"] or slugify(row["label"] or row["id"], fallback=row["id"]),
                "custom_hostname": row["custom_hostname"] or "",
                "has_passcode": bool(row["has_passcode"]),
                "jid": row["jid"],
                "status": row["status"],
                "has_qr": False,
                "chat_count": int(row["chat_count"] or 0),
                "message_count": int(row["message_count"] or 0),
                "media_bytes": int(row["media_bytes"] or 0),
                "updated_at": row["updated_at"].isoformat() if hasattr(row["updated_at"], "isoformat") else str(row["updated_at"]),
            }
    for acc in live:
        aid = acc["id"]
        existing = by_id.get(aid, {})
        by_id[aid] = {
            "id": aid,
            "label": existing.get("label") or acc.get("label") or aid,
            "slug": existing.get("slug") or slugify(acc.get("label") or aid, fallback=aid),
            "custom_hostname": existing.get("custom_hostname") or "",
            "has_passcode": bool(existing.get("has_passcode", False)),
            "jid": acc.get("jid") or existing.get("jid", ""),
            "status": acc.get("status", "starting"),
            "has_qr": bool(acc.get("has_qr")),
            "chat_count": existing.get("chat_count", 0),
            "message_count": existing.get("message_count", 0),
            "media_bytes": existing.get("media_bytes", 0),
            "updated_at": acc.get("updated_at", ""),
        }
    ordered = sorted(by_id.values(), key=lambda x: (x["id"] != "default", x["id"]))
    if access["forced_account_id"]:
        ordered = [a for a in ordered if a["id"] == access["forced_account_id"]]
    return {"accounts": ordered, "forced_account_id": access["forced_account_id"]}


@app.post("/api/accounts")
def create_account(req: CreateAccountRequest) -> dict[str, Any]:
    url = settings.bridge_admin_url.rstrip("/") + "/internal/accounts"
    try:
        with httpx.Client(timeout=10.0) as client:
            resp = client.post(url, json={"label": req.label.strip()})
            resp.raise_for_status()
            data = resp.json()
            data.pop("qr_code", None)
    except Exception as exc:
        raise HTTPException(status_code=502, detail=f"Bridge unavailable: {exc}")

    aid = data["id"]
    slug = slugify(req.slug or req.label or aid, fallback=slugify(aid))
    custom_host = req.custom_hostname.strip().lower().rstrip(".")
    p_hash = hash_passcode(req.passcode) if req.passcode.strip() else ""
    with get_conn() as conn:
        conn.execute(
            """
            INSERT INTO accounts (id, label, slug, custom_hostname, passcode_hash, jid, status, updated_at)
            VALUES (%s, %s, %s, %s, %s, %s, %s, NOW())
            ON CONFLICT (id) DO UPDATE SET
                label = CASE WHEN EXCLUDED.label <> '' THEN EXCLUDED.label ELSE accounts.label END,
                slug = CASE WHEN EXCLUDED.slug <> '' THEN EXCLUDED.slug ELSE accounts.slug END,
                custom_hostname = CASE WHEN EXCLUDED.custom_hostname <> '' THEN EXCLUDED.custom_hostname ELSE accounts.custom_hostname END,
                passcode_hash = CASE WHEN EXCLUDED.passcode_hash <> '' THEN EXCLUDED.passcode_hash ELSE accounts.passcode_hash END,
                updated_at = NOW()
            """,
            (aid, req.label.strip() or data.get("label") or aid, slug, custom_host, p_hash, data.get("jid", ""), data.get("status", "qr")),
        )
        conn.commit()
    data["slug"] = slug
    data["custom_hostname"] = custom_host
    data["has_passcode"] = bool(p_hash)
    return data


@app.patch("/api/accounts/{account_id}")
def update_account(account_id: str, req: UpdateAccountRequest) -> dict[str, Any]:
    with get_conn() as conn:
        cur = conn.execute(
            "SELECT id, label, slug, custom_hostname, passcode_hash FROM accounts WHERE id = %s",
            (account_id,),
        ).fetchone()
        if not cur:
            raise HTTPException(status_code=404, detail="Account not found")

        new_label = req.label.strip() if req.label is not None else cur["label"]
        new_slug = slugify(req.slug, fallback=cur["slug"] or account_id) if req.slug is not None else (cur["slug"] or slugify(new_label, fallback=account_id))
        new_host = req.custom_hostname.strip().lower().rstrip(".") if req.custom_hostname is not None else cur["custom_hostname"]
        new_hash = cur["passcode_hash"]
        if req.clear_passcode:
            new_hash = ""
        elif req.passcode is not None and req.passcode.strip():
            new_hash = hash_passcode(req.passcode.strip())

        conn.execute(
            """
            UPDATE accounts
            SET label = %s, slug = %s, custom_hostname = %s, passcode_hash = %s, updated_at = NOW()
            WHERE id = %s
            """,
            (new_label, new_slug, new_host, new_hash, account_id),
        )
        conn.commit()
    return {
        "id": account_id,
        "label": new_label,
        "slug": new_slug,
        "custom_hostname": new_host,
        "has_passcode": bool(new_hash),
    }


@app.get("/api/accounts/{account_id}/qr.svg")
def account_qr_svg(account_id: str):
    for acc in _fetch_bridge_accounts():
        if acc.get("id") == account_id and acc.get("has_qr") and acc.get("qr_code"):
            return _render_qr_svg(str(acc["qr_code"]))
    raise HTTPException(status_code=404, detail="No active QR code for account")


@app.post("/api/accounts/{account_id}/backup")
def api_backup_account(account_id: str) -> dict[str, Any]:
    try:
        return run_account_backup(account_id)
    except Exception as exc:
        raise HTTPException(status_code=500, detail=f"Account backup failed: {exc}")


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


@app.get("/api/tailscale")
def api_tailscale_status() -> dict[str, Any]:
    nodes = get_all_tailscale_status()
    primary = nodes[0] if nodes else {}
    return {
        "nodes": nodes,
        "configured_base_url": settings.normalized_tailscale_url,
        "effective_url": primary.get("https_url") or primary.get("http_url") or primary.get("ip_url") or settings.normalized_tailscale_url,
    }


@app.post("/api/tailscale/repair")
def api_tailscale_repair() -> dict[str, Any]:
    nodes = repair_all_tailscale()
    return {"nodes": nodes}


@app.get("/api/backups")
def api_list_backups() -> dict[str, Any]:
    return {"backups": list_backups()}


@app.post("/api/backups")
def api_create_backup() -> dict[str, Any]:
    try:
        return run_all_backups()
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
        "chat_model": settings.ollama_chat_model,
        "multimodal": settings.supports_multimodal_embeddings,
        "tailscale_base_url": settings.normalized_tailscale_url,
    }


@app.get("/api/chats")
def list_chats(
    request: Request,
    q: str = Query(default="", max_length=200),
    account_id: str | None = Query(default=None),
    limit: int = Query(default=150, ge=1, le=500),
) -> list[dict[str, Any]]:
    access = _require_unlocked(request, account_id)
    effective_account = access["forced_account_id"] or account_id or (None if access["is_admin"] else access["active_account_id"])

    clauses: list[str] = []
    params: list[Any] = []
    if q.strip():
        like = f"%{q.strip()}%"
        clauses.append("(c.name ILIKE %s OR c.jid ILIKE %s)")
        params.extend([like, like])
    if effective_account:
        clauses.append("c.account_id = %s")
        params.append(effective_account)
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
    request: Request,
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

        access = _require_unlocked(request, chat["account_id"])
        if access["forced_account_id"] and chat["account_id"] != access["forced_account_id"]:
            raise HTTPException(status_code=403, detail="Chat belongs to another account")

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
def stream_media(media_id: int, request: Request):
    """Serve archived media with HTTP Range support for mobile video/audio streaming."""
    with get_conn() as conn:
        row = conn.execute(
            "SELECT account_id, rel_path, mime_type, file_name FROM media WHERE id = %s",
            (media_id,),
        ).fetchone()
    if not row:
        raise HTTPException(status_code=404, detail="Media not found")

    access = _require_unlocked(request, row["account_id"])
    if access["forced_account_id"] and row["account_id"] != access["forced_account_id"]:
        raise HTTPException(status_code=403, detail="Media belongs to another account")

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
def api_ask(req: AskRequest, request: Request) -> dict[str, Any]:
    access = _require_unlocked(request, req.account_id)
    effective_account = access["forced_account_id"] or req.account_id or (None if access["is_admin"] else access["active_account_id"])
    return ask_vault(
        query=req.query,
        top_k=req.top_k,
        synthesize=req.synthesize,
        chat_jid=req.chat_jid,
        account_id=effective_account,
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
@app.get("/u/{account_slug}")
def serve_index(account_slug: str | None = None):
    return FileResponse(STATIC_DIR / "index.html")
