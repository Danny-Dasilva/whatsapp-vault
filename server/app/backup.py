"""Automated full PostgreSQL + per-account portable backups stored on the Windows/Mac host drive."""

from __future__ import annotations

import gzip
import json
import logging
import subprocess
import threading
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from .auth import slugify
from .config import settings
from .db import get_conn

logger = logging.getLogger(__name__)


def run_pg_backup(backup_dir: Path | None = None, retain: int | None = None) -> dict[str, Any]:
    """Dump the full PostgreSQL database (all accounts) to a timestamped .sql.gz file."""
    dst_dir = backup_dir or settings.backup_dir
    keep_count = retain if retain is not None else settings.backup_retain_count
    dst_dir.mkdir(parents=True, exist_ok=True)

    stamp = datetime.now(tz=timezone.utc).strftime("%Y%m%d-%H%M%S")
    out_file = dst_dir / f"whatsapp-vault-{stamp}.sql.gz"
    tmp_file = dst_dir / f".whatsapp-vault-{stamp}.sql.gz.tmp"

    proc = subprocess.Popen(
        ["pg_dump", "--no-owner", "--no-privileges", settings.database_url],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    assert proc.stdout is not None
    with gzip.open(tmp_file, "wb", compresslevel=6) as gz:
        while True:
            chunk = proc.stdout.read(65536)
            if not chunk:
                break
            gz.write(chunk)

    stderr_bytes = proc.stderr.read() if proc.stderr else b""
    rc = proc.wait()
    if rc != 0:
        tmp_file.unlink(missing_ok=True)
        raise RuntimeError(f"pg_dump exited with {rc}: {stderr_bytes.decode('utf-8', errors='replace').strip()}")

    tmp_file.replace(out_file)
    size_bytes = out_file.stat().st_size

    existing = sorted(dst_dir.glob("whatsapp-vault-*.sql.gz"), key=lambda p: p.name, reverse=True)
    for old in existing[keep_count:]:
        old.unlink(missing_ok=True)

    logger.info("Created full PostgreSQL backup %s (%d bytes)", out_file.name, size_bytes)
    return {
        "scope": "all",
        "file": out_file.name,
        "size_bytes": size_bytes,
        "created_at": datetime.now(tz=timezone.utc).isoformat(),
    }


def run_account_backup(
    account_id: str,
    backup_dir: Path | None = None,
    retain: int | None = None,
) -> dict[str, Any]:
    """Export a single WhatsApp account's complete chats, messages, and media manifest as .json.gz."""
    base_dir = backup_dir or settings.backup_dir
    keep_count = retain if retain is not None else settings.backup_retain_count

    with get_conn() as conn:
        acct = conn.execute(
            "SELECT id, label, slug, jid, status FROM accounts WHERE id = %s",
            (account_id,),
        ).fetchone()
        slug = slugify((acct or {}).get("slug") or (acct or {}).get("label") or account_id, fallback=slugify(account_id))
        chats = conn.execute(
            """
            SELECT jid, raw_jid, name, is_group, last_message_at, message_count
            FROM chats
            WHERE account_id = %s
            ORDER BY last_message_at DESC NULLS LAST
            """,
            (account_id,),
        ).fetchall()
        messages = conn.execute(
            """
            SELECT m.id, m.wa_message_id, m.chat_jid, m.sender_jid, m.sender_name,
                   m.is_from_me, m.timestamp, m.message_type, m.body, m.caption,
                   m.transcript, m.is_deleted_remotely, m.source,
                   med.rel_path AS media_rel_path, med.media_type, med.mime_type,
                   med.file_name, med.file_size, med.sha256
            FROM messages m
            LEFT JOIN media med ON med.message_id = m.id
            WHERE m.account_id = %s
            ORDER BY m.timestamp ASC, m.id ASC
            """,
            (account_id,),
        ).fetchall()

    acct_dir = base_dir / "accounts" / slug
    acct_dir.mkdir(parents=True, exist_ok=True)
    stamp = datetime.now(tz=timezone.utc).strftime("%Y%m%d-%H%M%S")
    out_file = acct_dir / f"account-{slug}-{stamp}.json.gz"
    tmp_file = acct_dir / f".account-{slug}-{stamp}.json.gz.tmp"

    payload = {
        "exported_at": datetime.now(tz=timezone.utc).isoformat(),
        "account": acct or {"id": account_id, "slug": slug},
        "chat_count": len(chats),
        "message_count": len(messages),
        "chats": chats,
        "messages": messages,
    }

    with gzip.open(tmp_file, "wt", encoding="utf-8", compresslevel=6) as gz:
        json.dump(payload, gz, default=str, ensure_ascii=False)

    tmp_file.replace(out_file)
    size_bytes = out_file.stat().st_size

    existing = sorted(acct_dir.glob(f"account-{slug}-*.json.gz"), key=lambda p: p.name, reverse=True)
    for old in existing[keep_count:]:
        old.unlink(missing_ok=True)

    logger.info("Created account backup %s (%d msgs, %d bytes)", out_file.name, len(messages), size_bytes)
    return {
        "scope": "account",
        "account_id": account_id,
        "slug": slug,
        "file": f"accounts/{slug}/{out_file.name}",
        "chat_count": len(chats),
        "message_count": len(messages),
        "size_bytes": size_bytes,
        "created_at": datetime.now(tz=timezone.utc).isoformat(),
    }


def run_all_backups(backup_dir: Path | None = None) -> dict[str, Any]:
    """Run full PostgreSQL backup PLUS an individual portable backup for every linked account."""
    full = run_pg_backup(backup_dir=backup_dir)
    acct_results: list[dict[str, Any]] = []
    with get_conn() as conn:
        acct_ids = [r["id"] for r in conn.execute("SELECT id FROM accounts ORDER BY id ASC").fetchall()]
        if not acct_ids:
            acct_ids = [
                r["account_id"]
                for r in conn.execute("SELECT DISTINCT account_id FROM chats ORDER BY account_id ASC").fetchall()
            ]
    for aid in acct_ids:
        try:
            acct_results.append(run_account_backup(aid, backup_dir=backup_dir))
        except Exception as exc:
            logger.warning("Per-account backup failed for %s: %s", aid, exc)
    return {"full": full, "accounts": acct_results}


def list_backups(backup_dir: Path | None = None) -> list[dict[str, Any]]:
    dst_dir = backup_dir or settings.backup_dir
    if not dst_dir.is_dir():
        return []
    items: list[dict[str, Any]] = []
    for p in sorted(dst_dir.glob("whatsapp-vault-*.sql.gz"), key=lambda x: x.name, reverse=True):
        st = p.stat()
        items.append(
            {
                "scope": "all",
                "file": p.name,
                "size_bytes": st.st_size,
                "modified_at": datetime.fromtimestamp(st.st_mtime, tz=timezone.utc).isoformat(),
            }
        )
    acct_root = dst_dir / "accounts"
    if acct_root.is_dir():
        for p in sorted(acct_root.glob("*/*.json.gz"), key=lambda x: x.stat().st_mtime, reverse=True):
            st = p.stat()
            items.append(
                {
                    "scope": "account",
                    "slug": p.parent.name,
                    "file": f"accounts/{p.parent.name}/{p.name}",
                    "size_bytes": st.st_size,
                    "modified_at": datetime.fromtimestamp(st.st_mtime, tz=timezone.utc).isoformat(),
                }
            )
    return items


class BackupScheduler:
    def __init__(self) -> None:
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    def start(self) -> None:
        if settings.backup_interval_hours <= 0:
            return
        if self._thread and self._thread.is_alive():
            return
        self._stop.clear()
        self._thread = threading.Thread(target=self._loop, name="vault-backup", daemon=True)
        self._thread.start()
        logger.info(
            "Automated DB + per-account backup scheduler started (every %dh -> %s, keep %d)",
            settings.backup_interval_hours,
            settings.backup_dir,
            settings.backup_retain_count,
        )

    def stop(self) -> None:
        self._stop.set()
        if self._thread:
            self._thread.join(timeout=3)

    def _loop(self) -> None:
        if self._stop.wait(120):
            return
        interval_sec = max(settings.backup_interval_hours, 1) * 3600
        while not self._stop.is_set():
            try:
                existing = [b for b in list_backups() if b.get("scope") == "all"]
                needs_backup = True
                if existing:
                    newest = datetime.fromisoformat(existing[0]["modified_at"])
                    age_sec = (datetime.now(tz=timezone.utc) - newest).total_seconds()
                    needs_backup = age_sec >= interval_sec
                if needs_backup:
                    run_all_backups()
            except Exception as exc:
                logger.warning("Scheduled backup failed (will retry): %s", exc)
            self._stop.wait(3600)
