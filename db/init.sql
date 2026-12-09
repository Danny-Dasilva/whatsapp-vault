-- ==============================================================================
-- WhatsApp Vault - PostgreSQL + pgvector Schema (Multi-Account)
-- Compatible with Windows, macOS, and Linux Docker deployments
-- ==============================================================================

CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- Separate schema for whatsmeow internal session tables (keys, contacts, app state)
CREATE SCHEMA IF NOT EXISTS whatsmeow;

-- ------------------------------------------------------------------------------
-- 0. Linked WhatsApp Accounts (supports 1, 2, 3+ WhatsApp accounts simultaneously)
-- ------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS accounts (
    id          TEXT PRIMARY KEY,
    label       TEXT NOT NULL DEFAULT '',
    jid         TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'starting', -- starting, qr, connected, logged_out
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ------------------------------------------------------------------------------
-- 1. Chats (DMs & Groups; namespaced per account so 2 accounts never collide)
-- ------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS chats (
    jid             TEXT PRIMARY KEY,
    account_id      TEXT NOT NULL DEFAULT 'default',
    raw_jid         TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL DEFAULT '',
    is_group        BOOLEAN NOT NULL DEFAULT FALSE,
    last_message_at TIMESTAMPTZ,
    message_count   INTEGER NOT NULL DEFAULT 0,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_chats_last_message ON chats (last_message_at DESC NULLS LAST);
CREATE INDEX IF NOT EXISTS idx_chats_account ON chats (account_id, last_message_at DESC NULLS LAST);

-- ------------------------------------------------------------------------------
-- 2. Messages (Immutable local backup - remote deletes are flagged, never wiped)
-- ------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS messages (
    id                  BIGSERIAL PRIMARY KEY,
    account_id          TEXT NOT NULL DEFAULT 'default',
    wa_message_id       TEXT NOT NULL,
    chat_jid            TEXT NOT NULL REFERENCES chats(jid) ON DELETE CASCADE,
    sender_jid          TEXT NOT NULL DEFAULT '',
    sender_name         TEXT NOT NULL DEFAULT '',
    is_from_me          BOOLEAN NOT NULL DEFAULT FALSE,
    timestamp           TIMESTAMPTZ NOT NULL,
    message_type        TEXT NOT NULL DEFAULT 'text',
    body                TEXT NOT NULL DEFAULT '',
    caption             TEXT NOT NULL DEFAULT '',
    transcript          TEXT NOT NULL DEFAULT '',
    quoted_wa_id        TEXT,
    is_deleted_remotely BOOLEAN NOT NULL DEFAULT FALSE,
    source              TEXT NOT NULL DEFAULT 'live',
    raw_meta            JSONB NOT NULL DEFAULT '{}'::jsonb,
    indexed_at          TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    search_tsv          TSVECTOR GENERATED ALWAYS AS (
        to_tsvector(
            'simple',
            coalesce(sender_name, '') || ' ' ||
            coalesce(body, '') || ' ' ||
            coalesce(caption, '') || ' ' ||
            coalesce(transcript, '')
        )
    ) STORED,
    UNIQUE (chat_jid, wa_message_id)
);

CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages (chat_jid, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_account_ts ON messages (account_id, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages (timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_unindexed ON messages (id) WHERE indexed_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_messages_tsv ON messages USING GIN (search_tsv);

-- ------------------------------------------------------------------------------
-- 3. Media (Stored as relative POSIX paths under MEDIA_DIR for Windows/Mac portability)
-- ------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS media (
    id              BIGSERIAL PRIMARY KEY,
    account_id      TEXT NOT NULL DEFAULT 'default',
    message_id      BIGINT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    chat_jid        TEXT NOT NULL,
    media_type      TEXT NOT NULL,
    mime_type       TEXT NOT NULL DEFAULT 'application/octet-stream',
    file_name       TEXT NOT NULL DEFAULT '',
    rel_path        TEXT NOT NULL,
    file_size       BIGINT NOT NULL DEFAULT 0,
    sha256          TEXT NOT NULL DEFAULT '',
    width           INTEGER,
    height          INTEGER,
    duration_sec    INTEGER,
    media_embedded  BOOLEAN NOT NULL DEFAULT FALSE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (message_id)
);

CREATE INDEX IF NOT EXISTS idx_media_chat ON media (chat_jid, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_media_unembedded ON media (id) WHERE media_embedded = FALSE;

-- ------------------------------------------------------------------------------
-- 4. Semantic Search Chunks (Conversational windows + Multimodal media embeddings)
-- ------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS search_chunks (
    id                  BIGSERIAL PRIMARY KEY,
    account_id          TEXT NOT NULL DEFAULT 'default',
    chat_jid            TEXT NOT NULL REFERENCES chats(jid) ON DELETE CASCADE,
    chunk_type          TEXT NOT NULL DEFAULT 'conversation',
    first_message_id    BIGINT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    last_message_id     BIGINT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    media_id            BIGINT REFERENCES media(id) ON DELETE CASCADE,
    started_at          TIMESTAMPTZ NOT NULL,
    ended_at            TIMESTAMPTZ NOT NULL,
    content             TEXT NOT NULL,
    embed_model         TEXT NOT NULL DEFAULT 'embeddinggemma-2',
    embedding           vector(768) NOT NULL,
    search_tsv          TSVECTOR GENERATED ALWAYS AS (to_tsvector('simple', coalesce(content, ''))) STORED,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_chunks_embedding_hnsw
    ON search_chunks USING hnsw (embedding vector_cosine_ops)
    WITH (m = 16, ef_construction = 64);

CREATE INDEX IF NOT EXISTS idx_chunks_tsv ON search_chunks USING GIN (search_tsv);
CREATE INDEX IF NOT EXISTS idx_chunks_chat_time ON search_chunks (chat_jid, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_chunks_account_time ON search_chunks (account_id, started_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chunks_dedup
    ON search_chunks (chunk_type, first_message_id, last_message_id, COALESCE(media_id, 0));
