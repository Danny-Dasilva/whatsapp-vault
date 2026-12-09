"""Hybrid search (pgvector cosine + Postgres full-text via Reciprocal Rank Fusion)."""

from __future__ import annotations

import logging
from dataclasses import dataclass
from typing import Any
from urllib.parse import quote

from .config import settings
from .db import format_pgvector, get_conn
from .embeddings import OllamaClient

logger = logging.getLogger(__name__)


@dataclass
class SearchHit:
    chunk_id: int
    chunk_type: str
    chat_jid: str
    chat_name: str
    first_message_id: int
    media_id: int | None
    media_type: str
    timestamp: str
    snippet: str
    score: float
    deep_link: str

    def to_dict(self) -> dict[str, Any]:
        return {
            "chunk_id": self.chunk_id,
            "chunk_type": self.chunk_type,
            "chat_jid": self.chat_jid,
            "chat_name": self.chat_name,
            "first_message_id": self.first_message_id,
            "media_id": self.media_id,
            "media_type": self.media_type,
            "timestamp": self.timestamp,
            "snippet": self.snippet,
            "score": round(self.score, 6),
            "deep_link": self.deep_link,
        }


def reciprocal_rank_fusion(
    vector_rows: list[dict[str, Any]],
    fts_rows: list[dict[str, Any]],
    k: int = 60,
    top_k: int = 8,
) -> list[tuple[dict[str, Any], float]]:
    """Fuse vector and keyword rankings using Reciprocal Rank Fusion (RRF)."""
    scores: dict[int, float] = {}
    records: dict[int, dict[str, Any]] = {}

    for rank, row in enumerate(vector_rows, start=1):
        cid = int(row["chunk_id"])
        records[cid] = row
        scores[cid] = scores.get(cid, 0.0) + 1.0 / (k + rank)

    for rank, row in enumerate(fts_rows, start=1):
        cid = int(row["chunk_id"])
        if cid not in records:
            records[cid] = row
        scores[cid] = scores.get(cid, 0.0) + 1.0 / (k + rank)

    ordered = sorted(scores.items(), key=lambda item: item[1], reverse=True)[:top_k]
    return [(records[cid], score) for cid, score in ordered]


def build_deep_link(chat_jid: str, message_id: int, base_url: str | None = None) -> str:
    root = (base_url or settings.normalized_tailscale_url).rstrip("/")
    return f"{root}/?chat={quote(chat_jid, safe='')}&msg={message_id}"


def hybrid_search(
    query: str,
    top_k: int = 6,
    chat_jid: str | None = None,
    account_id: str | None = None,
    ollama: OllamaClient | None = None,
) -> list[SearchHit]:
    client = ollama or OllamaClient(settings)
    candidate_limit = max(top_k * 4, 20)

    vector_rows: list[dict[str, Any]] = []
    fts_rows: list[dict[str, Any]] = []

    query_vec: list[float] | None = None
    try:
        query_vec = client.embed_query(query)
    except Exception as exc:
        logger.warning("Semantic embedding unavailable, falling back to full-text search: %s", exc)

    filter_clauses: list[str] = []
    filter_params: list[Any] = []
    if chat_jid:
        filter_clauses.append("sc.chat_jid = %s")
        filter_params.append(chat_jid)
    if account_id:
        filter_clauses.append("sc.account_id = %s")
        filter_params.append(account_id)
    extra_filter_sql = ("AND " + " AND ".join(filter_clauses)) if filter_clauses else ""

    with get_conn() as conn:
        if query_vec is not None:
            vec_lit = format_pgvector(query_vec)
            params: list[Any] = [vec_lit, *filter_params, vec_lit, candidate_limit]
            vector_rows = conn.execute(
                f"""
                SELECT sc.id AS chunk_id, sc.chunk_type, sc.chat_jid,
                       COALESCE(NULLIF(c.name, ''), sc.chat_jid) AS chat_name,
                       sc.first_message_id, sc.media_id,
                       COALESCE(med.media_type, '') AS media_type,
                       sc.started_at, sc.content,
                       1 - (sc.embedding <=> %s::vector) AS vec_score
                FROM search_chunks sc
                JOIN chats c ON c.jid = sc.chat_jid
                LEFT JOIN media med ON med.id = sc.media_id
                WHERE TRUE {extra_filter_sql}
                ORDER BY sc.embedding <=> %s::vector ASC
                LIMIT %s
                """,
                params,
            ).fetchall()

        fts_params: list[Any] = [query, query, *filter_params, candidate_limit]

        fts_rows = conn.execute(
            f"""
            SELECT sc.id AS chunk_id, sc.chunk_type, sc.chat_jid,
                   COALESCE(NULLIF(c.name, ''), sc.chat_jid) AS chat_name,
                   sc.first_message_id, sc.media_id,
                   COALESCE(med.media_type, '') AS media_type,
                   sc.started_at, sc.content,
                   ts_rank_cd(sc.search_tsv, plainto_tsquery('simple', %s)) AS fts_score
            FROM search_chunks sc
            JOIN chats c ON c.jid = sc.chat_jid
            LEFT JOIN media med ON med.id = sc.media_id
            WHERE sc.search_tsv @@ plainto_tsquery('simple', %s)
              {extra_filter_sql}
            ORDER BY fts_score DESC
            LIMIT %s
            """,
            fts_params,
        ).fetchall()

        # Fallback directly to raw messages FTS if chunks haven't been indexed yet
        if not vector_rows and not fts_rows:
            raw_clauses: list[str] = []
            raw_filter_params: list[Any] = []
            if chat_jid:
                raw_clauses.append("m.chat_jid = %s")
                raw_filter_params.append(chat_jid)
            if account_id:
                raw_clauses.append("m.account_id = %s")
                raw_filter_params.append(account_id)
            raw_filter = ("AND " + " AND ".join(raw_clauses)) if raw_clauses else ""
            raw_params: list[Any] = [query, query, *raw_filter_params, top_k]
            raw_rows = conn.execute(
                f"""
                SELECT m.id AS chunk_id, m.message_type AS chunk_type, m.chat_jid,
                       COALESCE(NULLIF(c.name, ''), m.chat_jid) AS chat_name,
                       m.id AS first_message_id, med.id AS media_id,
                       COALESCE(med.media_type, '') AS media_type,
                       m.timestamp AS started_at,
                       CONCAT(COALESCE(NULLIF(m.sender_name, ''), 'Unknown'), ': ',
                              COALESCE(NULLIF(m.body, ''), NULLIF(m.caption, ''), m.transcript)) AS content,
                       ts_rank_cd(m.search_tsv, plainto_tsquery('simple', %s)) AS fts_score
                FROM messages m
                JOIN chats c ON c.jid = m.chat_jid
                LEFT JOIN media med ON med.message_id = m.id
                WHERE m.search_tsv @@ plainto_tsquery('simple', %s)
                  {raw_filter}
                ORDER BY fts_score DESC, m.timestamp DESC
                LIMIT %s
                """,
                raw_params,
            ).fetchall()
            fts_rows = raw_rows

    fused = reciprocal_rank_fusion(vector_rows, fts_rows, top_k=top_k)

    # Also resolve any attached media inside conversation chunks if media_id wasn't set directly
    hits: list[SearchHit] = []
    with get_conn() as conn:
        for row, score in fused:
            media_id = row.get("media_id")
            media_type = row.get("media_type") or ""
            if media_id is None and row.get("first_message_id"):
                med_row = conn.execute(
                    """
                    SELECT id, media_type FROM media
                    WHERE message_id = %s
                    LIMIT 1
                    """,
                    (row["first_message_id"],),
                ).fetchone()
                if med_row:
                    media_id = int(med_row["id"])
                    media_type = med_row["media_type"]

            ts = row["started_at"]
            ts_str = ts.strftime("%Y-%m-%d %H:%M") if hasattr(ts, "strftime") else str(ts)
            hits.append(
                SearchHit(
                    chunk_id=int(row["chunk_id"]),
                    chunk_type=str(row["chunk_type"]),
                    chat_jid=str(row["chat_jid"]),
                    chat_name=str(row["chat_name"]),
                    first_message_id=int(row["first_message_id"]),
                    media_id=int(media_id) if media_id is not None else None,
                    media_type=media_type,
                    timestamp=ts_str,
                    snippet=str(row["content"]),
                    score=score,
                    deep_link=build_deep_link(str(row["chat_jid"]), int(row["first_message_id"])),
                )
            )
    return hits


def ask_vault(
    query: str,
    top_k: int = 5,
    synthesize: bool = True,
    chat_jid: str | None = None,
    account_id: str | None = None,
) -> dict[str, Any]:
    ollama = OllamaClient(settings)
    hits = hybrid_search(query=query, top_k=top_k, chat_jid=chat_jid, account_id=account_id, ollama=ollama)
    answer = ""
    if synthesize and hits:
        formatted = [
            f"[Excerpt {idx} | Chat: {h.chat_name} | Date: {h.timestamp}]\n{h.snippet}"
            for idx, h in enumerate(hits, start=1)
        ]
        answer = ollama.synthesize_answer(query, formatted)
    return {
        "query": query,
        "answer": answer,
        "hits": [h.to_dict() for h in hits],
    }
