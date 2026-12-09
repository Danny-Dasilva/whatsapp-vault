"""Automated scheduled PostgreSQL backups stored directly on the host Windows/Mac drive."""

from __future__ import annotations

import gzip
import logging
import subprocess
import threading
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from .config import settings

logger = logging.getLogger(__name__)


def run_pg_backup(backup_dir: Path | None = None, retain: int | None = None) -> dict[str, Any]:
    """Dump the PostgreSQL database to a timestamped .sql.gz file and prune older backups."""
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

    # Prune old backups beyond retention count
    existing = sorted(dst_dir.glob("whatsapp-vault-*.sql.gz"), key=lambda p: p.name, reverse=True)
    for old in existing[keep_count:]:
        old.unlink(missing_ok=True)

    logger.info("Created PostgreSQL backup %s (%d bytes)", out_file.name, size_bytes)
    return {
        "file": out_file.name,
        "size_bytes": size_bytes,
        "created_at": datetime.now(tz=timezone.utc).isoformat(),
    }


def list_backups(backup_dir: Path | None = None) -> list[dict[str, Any]]:
    dst_dir = backup_dir or settings.backup_dir
    if not dst_dir.is_dir():
        return []
    items: list[dict[str, Any]] = []
    for p in sorted(dst_dir.glob("whatsapp-vault-*.sql.gz"), key=lambda x: x.name, reverse=True):
        st = p.stat()
        items.append(
            {
                "file": p.name,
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
            "Automated DB backup scheduler started (every %dh -> %s, keep %d)",
            settings.backup_interval_hours,
            settings.backup_dir,
            settings.backup_retain_count,
        )

    def stop(self) -> None:
        self._stop.set()
        if self._thread:
            self._thread.join(timeout=3)

    def _loop(self) -> None:
        # Initial short delay so startup stays snappy
        if self._stop.wait(120):
            return
        interval_sec = max(settings.backup_interval_hours, 1) * 3600
        while not self._stop.is_set():
            try:
                existing = list_backups()
                needs_backup = True
                if existing:
                    newest = datetime.fromisoformat(existing[0]["modified_at"])
                    age_sec = (datetime.now(tz=timezone.utc) - newest).total_seconds()
                    needs_backup = age_sec >= interval_sec
                if needs_backup:
                    run_pg_backup()
            except Exception as exc:
                logger.warning("Scheduled backup failed (will retry): %s", exc)
            self._stop.wait(3600)
