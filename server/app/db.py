from contextlib import contextmanager
import logging
from typing import Iterator

from psycopg.rows import dict_row
from psycopg_pool import ConnectionPool

from .config import settings

logger = logging.getLogger(__name__)
_pool: ConnectionPool | None = None

# Idempotent migrations executed automatically on every startup so auto-updates
# cleanly upgrade existing PostgreSQL volumes without manual SQL.
AUTO_MIGRATIONS = [
    """
    CREATE TABLE IF NOT EXISTS app_settings (
        key         TEXT PRIMARY KEY,
        value       TEXT NOT NULL,
        updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
    );
    """,
    """
    CREATE TABLE IF NOT EXISTS accounts (
        id              TEXT PRIMARY KEY,
        label           TEXT NOT NULL DEFAULT '',
        slug            TEXT NOT NULL DEFAULT '',
        custom_hostname TEXT NOT NULL DEFAULT '',
        passcode_hash   TEXT NOT NULL DEFAULT '',
        jid             TEXT NOT NULL DEFAULT '',
        status          TEXT NOT NULL DEFAULT 'starting',
        updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
    );
    """,
    "ALTER TABLE accounts ADD COLUMN IF NOT EXISTS slug TEXT NOT NULL DEFAULT '';",
    "ALTER TABLE accounts ADD COLUMN IF NOT EXISTS custom_hostname TEXT NOT NULL DEFAULT '';",
    "ALTER TABLE accounts ADD COLUMN IF NOT EXISTS passcode_hash TEXT NOT NULL DEFAULT '';",
    "UPDATE accounts SET slug = id WHERE slug = '';",
    "ALTER TABLE chats ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default';",
    "ALTER TABLE chats ADD COLUMN IF NOT EXISTS raw_jid TEXT NOT NULL DEFAULT '';",
    "UPDATE chats SET raw_jid = jid WHERE raw_jid = '';",
    "ALTER TABLE messages ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default';",
    "ALTER TABLE media ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default';",
    "ALTER TABLE search_chunks ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default';",
    "CREATE INDEX IF NOT EXISTS idx_chats_account ON chats (account_id, last_message_at DESC NULLS LAST);",
    "CREATE INDEX IF NOT EXISTS idx_messages_account_ts ON messages (account_id, timestamp DESC);",
    "CREATE INDEX IF NOT EXISTS idx_chunks_account_time ON search_chunks (account_id, started_at DESC);",
]


def init_pool() -> ConnectionPool:
    global _pool
    if _pool is None:
        _pool = ConnectionPool(
            conninfo=settings.database_url,
            min_size=1,
            max_size=10,
            kwargs={"row_factory": dict_row},
            open=True,
        )
    return _pool


def ensure_schema() -> None:
    """Run idempotent schema upgrades automatically on boot (safe across auto-updates)."""
    with get_conn() as conn:
        for stmt in AUTO_MIGRATIONS:
            conn.execute(stmt)
        conn.commit()
    logger.info("Database schema verified/migrated.")


def close_pool() -> None:
    global _pool
    if _pool is not None:
        _pool.close()
        _pool = None


@contextmanager
def get_conn() -> Iterator:
    pool = init_pool()
    with pool.connection() as conn:
        yield conn


def format_pgvector(vec: list[float]) -> str:
    """Format a Python float list as a pgvector literal string."""
    return "[" + ",".join(f"{x:.7f}" for x in vec) + "]"
