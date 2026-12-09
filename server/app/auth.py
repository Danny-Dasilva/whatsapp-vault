"""Per-account PIN hashing and signed HttpOnly session cookies for account isolation & switching."""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import re
import secrets
import time
from typing import Any

from .db import get_conn

SESSION_COOKIE_NAME = "wv_session"
SESSION_TTL_SECONDS = 30 * 24 * 3600  # 30 days
_cached_secret: str | None = None


def slugify(raw: str, fallback: str = "account") -> str:
    cleaned = re.sub(r"[^a-z0-9-]+", "-", (raw or "").strip().lower()).strip("-")
    return cleaned[:40] or fallback


def hash_passcode(passcode: str) -> str:
    """Create a salted PBKDF2-SHA256 hash for an account PIN/passcode."""
    salt = secrets.token_bytes(16)
    dk = hashlib.pbkdf2_hmac("sha256", passcode.encode("utf-8"), salt, 120_000)
    return f"pbkdf2${salt.hex()}${dk.hex()}"


def verify_passcode(passcode: str, stored_hash: str) -> bool:
    if not stored_hash:
        return True
    parts = stored_hash.split("$")
    if len(parts) != 3 or parts[0] != "pbkdf2":
        return False
    try:
        salt = bytes.fromhex(parts[1])
        expected = bytes.fromhex(parts[2])
    except ValueError:
        return False
    actual = hashlib.pbkdf2_hmac("sha256", passcode.encode("utf-8"), salt, 120_000)
    return hmac.compare_digest(actual, expected)


def get_signing_secret() -> str:
    global _cached_secret
    if _cached_secret:
        return _cached_secret
    with get_conn() as conn:
        row = conn.execute("SELECT value FROM app_settings WHERE key = 'session_secret'").fetchone()
        if row and row["value"]:
            _cached_secret = str(row["value"])
            return _cached_secret
        secret = secrets.token_hex(32)
        conn.execute(
            "INSERT INTO app_settings (key, value) VALUES ('session_secret', %s) ON CONFLICT (key) DO NOTHING",
            (secret,),
        )
        conn.commit()
        row = conn.execute("SELECT value FROM app_settings WHERE key = 'session_secret'").fetchone()
        _cached_secret = str(row["value"]) if row else secret
        return _cached_secret


def sign_session(account_id: str, is_admin: bool = False, secret: str | None = None) -> str:
    key = (secret or get_signing_secret()).encode("utf-8")
    payload = {
        "aid": account_id,
        "adm": is_admin,
        "exp": int(time.time()) + SESSION_TTL_SECONDS,
    }
    raw = base64.urlsafe_b64encode(json.dumps(payload, separators=(",", ":")).encode("utf-8")).decode("ascii")
    sig = hmac.new(key, raw.encode("ascii"), hashlib.sha256).hexdigest()
    return f"{raw}.{sig}"


def parse_session(token: str | None, secret: str | None = None) -> dict[str, Any] | None:
    if not token or "." not in token:
        return None
    raw, sig = token.rsplit(".", 1)
    key = (secret or get_signing_secret()).encode("utf-8")
    expected = hmac.new(key, raw.encode("ascii"), hashlib.sha256).hexdigest()
    if not hmac.compare_digest(sig, expected):
        return None
    try:
        padded = raw + "=" * (-len(raw) % 4)
        payload = json.loads(base64.urlsafe_b64decode(padded).decode("utf-8"))
        if int(payload.get("exp", 0)) < int(time.time()):
            return None
        return payload
    except Exception:
        return None
