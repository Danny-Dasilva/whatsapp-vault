"""Unit tests for WhatsApp Vault chunking, EmbeddingGemma 2 payloads, RRF ranking, and history import."""

from __future__ import annotations

import base64
import json
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import MagicMock

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "server"))
sys.path.insert(0, str(ROOT / "scripts"))

# Allow running unit tests on a clean machine without Docker/Postgres/FastAPI wheels installed
for _mod in ("psycopg", "psycopg.rows", "psycopg_pool", "httpx", "pydantic_settings"):
    if _mod not in sys.modules:
        try:
            __import__(_mod)
        except ImportError:
            stub = MagicMock()
            if _mod == "pydantic_settings":
                class _BaseSettings:
                    def __init__(self, **_kwargs):
                        for k, v in self.__class__.__dict__.items():
                            if not k.startswith("_") and not callable(v) and not isinstance(v, property):
                                setattr(self, k, v)
                stub.BaseSettings = _BaseSettings
                stub.SettingsConfigDict = lambda **kw: kw
            sys.modules[_mod] = stub

from app.auth import hash_passcode, parse_session, sign_session, slugify, verify_passcode  # noqa: E402
from app.embeddings import build_multimodal_embed_payload, build_text_embed_payload  # noqa: E402
from app.indexer import group_messages_into_chunks, render_message_line  # noqa: E402
from app.search import build_deep_link, reciprocal_rank_fusion  # noqa: E402
from app.tailscale_mgr import build_serve_config  # noqa: E402
from import_history import copy_media_to_vault, parse_exporter_json  # noqa: E402


class TestEmbeddingsPayload(unittest.TestCase):
    def test_text_embed_payload_uses_embeddinggemma2_and_dimensions(self):
        payload = build_text_embed_payload(["hello world"], model="embeddinggemma-2", dimensions=768)
        self.assertEqual(payload["model"], "embeddinggemma-2")
        self.assertEqual(payload["input"], ["hello world"])
        self.assertEqual(payload["dimensions"], 768)

    def test_multimodal_image_and_audio_payload(self):
        raw = b"\x89PNG\r\n\x1a\nfake"
        img_payload = build_multimodal_embed_payload("image", raw, "embeddinggemma-2", 768)
        self.assertEqual(img_payload["model"], "embeddinggemma-2")
        self.assertEqual(img_payload["input"], [{"image": base64.b64encode(raw).decode("ascii")}])

        aud_payload = build_multimodal_embed_payload("audio", b"OggS", "embeddinggemma-2", 512)
        self.assertEqual(aud_payload["dimensions"], 512)
        self.assertIn("audio", aud_payload["input"][0])

        with self.assertRaises(ValueError):
            build_multimodal_embed_payload("video", b"mp4", "embeddinggemma-2", 768)


class TestChunking(unittest.TestCase):
    def test_groups_by_chat_time_gap_and_max_size(self):
        t0 = datetime(2026, 6, 1, 10, 0, tzinfo=timezone.utc)
        msgs = [
            {"id": 1, "chat_jid": "111@s.whatsapp.net", "chat_name": "Alex", "sender_name": "Alex", "is_from_me": False, "timestamp": t0, "body": "Try Prado in Lisbon", "caption": "", "transcript": ""},
            {"id": 2, "chat_jid": "111@s.whatsapp.net", "chat_name": "Alex", "sender_name": "Me", "is_from_me": True, "timestamp": t0 + timedelta(minutes=3), "body": "Bookmarked!", "caption": "", "transcript": ""},
            # 45 min gap -> new chunk
            {"id": 3, "chat_jid": "111@s.whatsapp.net", "chat_name": "Alex", "sender_name": "Alex", "is_from_me": False, "timestamp": t0 + timedelta(minutes=48), "body": "", "caption": "", "transcript": "Meet at 8pm near Chiado", "message_type": "audio"},
            # Different chat -> new chunk
            {"id": 4, "chat_jid": "222@g.us", "chat_name": "Family", "sender_name": "Mom", "is_from_me": False, "timestamp": t0 + timedelta(minutes=49), "body": "Flight landed", "caption": "", "transcript": ""},
        ]
        chunks = group_messages_into_chunks(msgs, max_messages=12, gap_minutes=20)
        self.assertEqual(len(chunks), 3)
        self.assertEqual(chunks[0].message_ids, [1, 2])
        self.assertIn("Prado in Lisbon", chunks[0].content)
        self.assertEqual(chunks[1].message_ids, [3])
        self.assertIn("[Voice transcript]: Meet at 8pm near Chiado", chunks[1].content)
        self.assertEqual(chunks[2].chat_name, "Family")

    def test_render_message_line_media_fallback(self):
        line = render_message_line({
            "timestamp": datetime(2026, 1, 2, 14, 30, tzinfo=timezone.utc),
            "is_from_me": False,
            "sender_name": "Sam",
            "message_type": "image",
            "body": "",
            "caption": "",
            "transcript": "",
        })
        self.assertEqual(line, "[2026-01-02 14:30] Sam: [image]")


class TestHybridSearch(unittest.TestCase):
    def test_rrf_boosts_overlap(self):
        vec = [{"chunk_id": 10}, {"chunk_id": 20}, {"chunk_id": 30}]
        fts = [{"chunk_id": 20}, {"chunk_id": 40}]
        fused = reciprocal_rank_fusion(vec, fts, top_k=3)
        # chunk_id 20 appears in both rankings and should win #1
        self.assertEqual(fused[0][0]["chunk_id"], 20)
        self.assertEqual(len(fused), 3)

    def test_deep_link_encodes_jid(self):
        url = build_deep_link("12345@s.whatsapp.net", 99, base_url="https://win-pc.tail123.ts.net/")
        self.assertEqual(url, "https://win-pc.tail123.ts.net/?chat=12345%40s.whatsapp.net&msg=99")


class TestHistoryImporter(unittest.TestCase):
    def test_parse_exporter_json_and_copy_media_posix_path(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            media_src = root / "export"
            (media_src / "Media").mkdir(parents=True)
            img_file = media_src / "Media" / "IMG-001.jpg"
            img_file.write_bytes(b"fake-jpeg-bytes")

            export_json = media_src / "result.json"
            export_json.write_text(
                json.dumps({
                    "15551234567": {
                        "name": "Alex",
                        "messages": {
                            "1": {
                                "from_me": False,
                                "timestamp": 1700000000,
                                "sender": "Alex",
                                "data": "Here is the receipt",
                                "media": False,
                            },
                            "2": {
                                "from_me": False,
                                "timestamp": 1700000060,
                                "sender": "Alex",
                                "data": "Media/IMG-001.jpg",
                                "media": True,
                                "caption": "Lisbon dinner",
                                "mime": "image/jpeg",
                            },
                        },
                    }
                }),
                encoding="utf-8",
            )

            chats = parse_exporter_json(export_json)
            self.assertEqual(len(chats), 1)
            self.assertEqual(chats[0]["jid"], "15551234567@s.whatsapp.net")
            self.assertEqual(len(chats[0]["messages"]), 2)
            self.assertEqual(chats[0]["messages"][1]["message_type"], "image")
            self.assertEqual(chats[0]["messages"][1]["media_rel"], "Media/IMG-001.jpg")

            dst = root / "vault_media"
            rel_posix, size, digest = copy_media_to_vault(
                img_file, dst, chats[0]["jid"], "MSG2", chats[0]["messages"][1]["timestamp"]
            )
            self.assertNotIn("\\", rel_posix)
            self.assertEqual(size, len(b"fake-jpeg-bytes"))
            self.assertEqual(len(digest), 64)
            self.assertTrue((dst / Path(rel_posix)).is_file())


class TestAuthAndTailscaleConfig(unittest.TestCase):
    def test_passcode_hashing_and_session_tokens(self):
        h = hash_passcode("4821")
        self.assertTrue(verify_passcode("4821", h))
        self.assertFalse(verify_passcode("0000", h))
        self.assertEqual(slugify("Jessi's Work!"), "jessi-s-work")

        tok = sign_session("acct-2", is_admin=False, secret="test-secret")
        parsed = parse_session(tok, secret="test-secret")
        self.assertIsNotNone(parsed)
        self.assertEqual(parsed["aid"], "acct-2")
        self.assertFalse(parsed["adm"])
        self.assertIsNone(parse_session(tok, secret="wrong-secret"))

    def test_tailscale_serve_config_http_and_https(self):
        http_only = build_serve_config(cert_domain=None, backend_port=8080)
        self.assertIn("80", http_only["TCP"])
        self.assertIn("8080", http_only["TCP"])
        self.assertNotIn("Web", http_only)

        both = build_serve_config(cert_domain="whatsapp-vault.tail123.ts.net.", backend_port=8080)
        self.assertIn("443", both["TCP"])
        self.assertEqual(
            both["Web"]["whatsapp-vault.tail123.ts.net:443"]["Handlers"]["/"]["Proxy"],
            "http://127.0.0.1:8080",
        )


if __name__ == "__main__":
    unittest.main()
