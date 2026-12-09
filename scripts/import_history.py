#!/usr/bin/env python3
"""
One-time historical importer for WhatsApp-Chat-Exporter JSON + media folders.

Captures all multi-year history BEFORE clearing phone storage (since WhatsApp's
live linked-device sync only backfills up to ~1 year).

Usage (Windows PowerShell or macOS/Linux):
  python scripts/import_history.py --json ./export/result.json --media-src ./export --media-dst D:/WhatsAppVault/media --dsn postgresql://vault:pass@127.0.0.1:5432/whatsapp_vault
"""

from __future__ import annotations

import argparse
import hashlib
import json
import mimetypes
import os
import shutil
from datetime import datetime, timezone
from pathlib import Path
from typing import Any


def normalize_timestamp(raw: Any) -> datetime:
    if isinstance(raw, (int, float)):
        val = float(raw)
        if val > 1e12:
            val /= 1000.0
        return datetime.fromtimestamp(val, tz=timezone.utc)
    if isinstance(raw, str) and raw.strip():
        try:
            dt = datetime.fromisoformat(raw.replace("Z", "+00:00"))
            return dt if dt.tzinfo else dt.replace(tzinfo=timezone.utc)
        except ValueError:
            pass
    return datetime.now(tz=timezone.utc)


def infer_media_type(mime_type: str, path_str: str) -> str:
    mt = (mime_type or "").lower()
    ext = Path(path_str).suffix.lower()
    if mt.startswith("image/") or ext in {".jpg", ".jpeg", ".png", ".webp", ".gif", ".heic"}:
        return "sticker" if ext == ".webp" else "image"
    if mt.startswith("video/") or ext in {".mp4", ".mov", ".mkv", ".3gp"}:
        return "video"
    if mt.startswith("audio/") or ext in {".ogg", ".opus", ".mp3", ".m4a", ".aac", ".wav"}:
        return "audio"
    return "document"


def parse_exporter_json(json_path: Path) -> list[dict[str, Any]]:
    """
    Parse WhatsApp-Chat-Exporter JSON output (supports both unified dict
    {chat_id: {name, messages: {...}}} and per-chat JSON files).
    Returns normalized chat dicts with message lists.
    """
    raw = json.loads(json_path.read_text(encoding="utf-8"))
    chats: list[dict[str, Any]] = []

    if isinstance(raw, dict) and "messages" in raw and isinstance(raw["messages"], (dict, list)):
        # Single-chat JSON export
        raw = {json_path.stem: raw}

    if not isinstance(raw, dict):
        return chats

    for chat_key, chat_obj in raw.items():
        if not isinstance(chat_obj, dict):
            continue
        raw_msgs = chat_obj.get("messages") or {}
        if isinstance(raw_msgs, dict):
            msg_iter = list(raw_msgs.items())
        elif isinstance(raw_msgs, list):
            msg_iter = [(str(m.get("key_id") or idx), m) for idx, m in enumerate(raw_msgs)]
        else:
            continue

        chat_jid = str(chat_key)
        if "@" not in chat_jid:
            is_group = bool(chat_obj.get("type") == "group" or "-" in chat_jid)
            chat_jid = f"{chat_jid}@{'g.us' if is_group else 's.whatsapp.net'}"
        else:
            is_group = chat_jid.endswith("@g.us")

        chat_name = str(chat_obj.get("name") or chat_obj.get("title") or chat_key).strip()
        normalized_msgs: list[dict[str, Any]] = []

        for msg_key, m in msg_iter:
            if not isinstance(m, dict):
                continue
            ts = normalize_timestamp(m.get("timestamp"))
            is_from_me = bool(m.get("from_me"))
            sender_name = "Me" if is_from_me else str(m.get("sender") or chat_name or "").strip()
            body = str(m.get("data") or m.get("text") or "").strip()
            caption = str(m.get("caption") or "").strip()
            media_rel = m.get("media") if isinstance(m.get("media"), str) else ""
            if m.get("media") is True and body:
                # WhatsApp-Chat-Exporter often puts the relative media path inside `data` when `media: true`
                media_rel = body
                body = ""
            mime_type = str(m.get("mime") or "")
            if media_rel and not mime_type:
                guessed, _ = mimetypes.guess_type(media_rel)
                mime_type = guessed or "application/octet-stream"

            wa_id = str(m.get("key_id") or f"import-{chat_key}-{msg_key}-{int(ts.timestamp())}")
            msg_type = infer_media_type(mime_type, media_rel) if media_rel else "text"

            normalized_msgs.append(
                {
                    "wa_message_id": wa_id,
                    "chat_jid": chat_jid,
                    "chat_name": chat_name,
                    "is_group": is_group,
                    "sender_jid": str(m.get("sender_jid") or ("" if is_from_me else chat_jid)),
                    "sender_name": sender_name,
                    "is_from_me": is_from_me,
                    "timestamp": ts,
                    "message_type": msg_type,
                    "body": body,
                    "caption": caption,
                    "media_rel": media_rel,
                    "mime_type": mime_type,
                }
            )

        chats.append(
            {
                "jid": chat_jid,
                "name": chat_name,
                "is_group": is_group,
                "messages": normalized_msgs,
            }
        )
    return chats


def copy_media_to_vault(
    src_file: Path,
    media_dst_root: Path,
    chat_jid: str,
    wa_msg_id: str,
    ts: datetime,
) -> tuple[str, int, str]:
    raw_bytes = src_file.read_bytes()
    digest = hashlib.sha256(raw_bytes).hexdigest()
    chat_hash = hashlib.sha256(chat_jid.encode("utf-8")).hexdigest()[:12]
    ext = src_file.suffix.lower() or ".bin"
    safe_id = "".join(ch if ch.isalnum() or ch in "._-" else "_" for ch in wa_msg_id)[:48]
    fname = f"{safe_id}_{digest[:8]}{ext}"
    rel_posix = f"{ts.strftime('%Y')}/{ts.strftime('%m')}/{chat_hash}/{fname}"
    dst_file = media_dst_root / Path(rel_posix)
    dst_file.parent.mkdir(parents=True, exist_ok=True)
    if not dst_file.exists():
        shutil.copy2(src_file, dst_file)
    return rel_posix, len(raw_bytes), digest


def import_into_postgres(
    chats: list[dict[str, Any]],
    dsn: str,
    media_src_root: Path | None,
    media_dst_root: Path,
) -> tuple[int, int]:
    import psycopg  # Imported lazily so parser helpers remain testable without psycopg

    imported_msgs = 0
    imported_media = 0

    with psycopg.connect(dsn) as conn:
        for chat in chats:
            msgs = chat["messages"]
            if not msgs:
                continue
            last_ts = max(m["timestamp"] for m in msgs)
            conn.execute(
                """
                INSERT INTO chats (jid, name, is_group, last_message_at, updated_at)
                VALUES (%s, %s, %s, %s, NOW())
                ON CONFLICT (jid) DO UPDATE SET
                    name = CASE WHEN EXCLUDED.name <> '' THEN EXCLUDED.name ELSE chats.name END,
                    last_message_at = GREATEST(COALESCE(chats.last_message_at, EXCLUDED.last_message_at), EXCLUDED.last_message_at),
                    updated_at = NOW()
                """,
                (chat["jid"], chat["name"], chat["is_group"], last_ts),
            )

            for m in msgs:
                row = conn.execute(
                    """
                    INSERT INTO messages (
                        wa_message_id, chat_jid, sender_jid, sender_name, is_from_me,
                        timestamp, message_type, body, caption, source
                    )
                    VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, 'import')
                    ON CONFLICT (chat_jid, wa_message_id) DO UPDATE SET
                        body = CASE WHEN EXCLUDED.body <> '' THEN EXCLUDED.body ELSE messages.body END
                    RETURNING id
                    """,
                    (
                        m["wa_message_id"],
                        m["chat_jid"],
                        m["sender_jid"],
                        m["sender_name"],
                        m["is_from_me"],
                        m["timestamp"],
                        m["message_type"],
                        m["body"],
                        m["caption"],
                    ),
                ).fetchone()
                msg_id = int(row[0])
                imported_msgs += 1

                if m["media_rel"] and media_src_root is not None:
                    candidate = media_src_root / Path(m["media_rel"])
                    if candidate.is_file():
                        rel_posix, size, digest = copy_media_to_vault(
                            candidate, media_dst_root, m["chat_jid"], m["wa_message_id"], m["timestamp"]
                        )
                        conn.execute(
                            """
                            INSERT INTO media (
                                message_id, chat_jid, media_type, mime_type, file_name,
                                rel_path, file_size, sha256
                            )
                            VALUES (%s, %s, %s, %s, %s, %s, %s, %s)
                            ON CONFLICT (message_id) DO NOTHING
                            """,
                            (
                                msg_id,
                                m["chat_jid"],
                                m["message_type"],
                                m["mime_type"] or "application/octet-stream",
                                candidate.name,
                                rel_posix,
                                size,
                                digest,
                            ),
                        )
                        imported_media += 1

            conn.execute(
                "UPDATE chats SET message_count = (SELECT COUNT(*) FROM messages WHERE chat_jid = %s) WHERE jid = %s",
                (chat["jid"], chat["jid"]),
            )
            conn.commit()

    return imported_msgs, imported_media


def main() -> None:
    parser = argparse.ArgumentParser(description="Import WhatsApp-Chat-Exporter JSON + media into WhatsApp Vault")
    parser.add_argument("--json", required=True, help="Path to result.json or a directory of per-chat .json files")
    parser.add_argument("--media-src", default="", help="Root directory containing exported media folders")
    parser.add_argument("--media-dst", default="./data/media", help="Vault media destination folder (e.g. D:/WhatsAppVault/media)")
    parser.add_argument("--dsn", default=os.environ.get("DATABASE_URL", ""), help="PostgreSQL connection string")
    args = parser.parse_args()

    if not args.dsn:
        raise SystemExit("ERROR: Provide --dsn or set DATABASE_URL")

    json_input = Path(args.json)
    json_files = sorted(json_input.glob("*.json")) if json_input.is_dir() else [json_input]
    media_src = Path(args.media_src) if args.media_src else json_input.parent
    media_dst = Path(args.media_dst)
    media_dst.mkdir(parents=True, exist_ok=True)

    total_msgs = 0
    total_media = 0
    for jf in json_files:
        chats = parse_exporter_json(jf)
        m_count, med_count = import_into_postgres(chats, args.dsn, media_src, media_dst)
        total_msgs += m_count
        total_media += med_count
        print(f"Imported {jf.name}: {m_count} messages, {med_count} media files")

    print(f"Done! Total imported: {total_msgs} messages, {total_media} media files.")
    print("The background EmbeddingGemma 2 indexer will automatically embed imported history.")


if __name__ == "__main__":
    main()
