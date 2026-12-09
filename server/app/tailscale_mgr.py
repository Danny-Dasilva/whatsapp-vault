"""Direct Tailscale LocalAPI manager over Unix sockets (supports 1 or 2+ MagicDNS nodes)."""

from __future__ import annotations

import logging
import threading
from pathlib import Path
from typing import Any

import httpx

from .config import settings

logger = logging.getLogger(__name__)


def build_serve_config(cert_domain: str | None = None, backend_port: int = 8080) -> dict[str, Any]:
    """Build a valid Tailscale ServeConfig that ALWAYS exposes HTTP :80/:8080 and adds HTTPS :443 when enabled."""
    cfg: dict[str, Any] = {
        "TCP": {
            "80": {"TCPForward": f"127.0.0.1:{backend_port}"},
            "8080": {"TCPForward": f"127.0.0.1:{backend_port}"},
        }
    }
    if cert_domain:
        clean = cert_domain.rstrip(".")
        cfg["TCP"]["443"] = {"HTTPS": True}
        cfg["Web"] = {
            f"{clean}:443": {
                "Handlers": {
                    "/": {"Proxy": f"http://127.0.0.1:{backend_port}"}
                }
            }
        }
        cfg["AllowFunnel"] = {f"{clean}:443": False}
    return cfg


def _uds_client(sock_path: Path) -> httpx.Client:
    transport = httpx.HTTPTransport(uds=str(sock_path))
    return httpx.Client(transport=transport, base_url="http://local-tailscaled.sock", timeout=6.0)


def inspect_tailscale_socket(name: str, sock_path: Path) -> dict[str, Any]:
    info: dict[str, Any] = {
        "name": name,
        "socket": str(sock_path),
        "available": False,
        "backend_state": "NotRunning",
        "auth_url": "",
        "dns_name": "",
        "tailscale_ip": "",
        "https_enabled": False,
        "https_url": "",
        "http_url": "",
        "ip_url": "",
        "serve_configured": False,
        "error": "",
    }
    if not sock_path.exists():
        info["error"] = "Tailscale container not running or socket not mounted"
        return info

    try:
        with _uds_client(sock_path) as client:
            resp = client.get("/localapi/v0/status")
            resp.raise_for_status()
            st = resp.json()

            info["available"] = True
            info["backend_state"] = str(st.get("BackendState") or "Unknown")
            info["auth_url"] = str(st.get("AuthURL") or "")

            self_node = st.get("Self") or {}
            dns_name = str(self_node.get("DNSName") or "").rstrip(".")
            ips = self_node.get("TailscaleIPs") or []
            ts_ip = str(ips[0]) if ips else ""
            cert_domains = st.get("CertDomains") or []

            info["dns_name"] = dns_name
            info["tailscale_ip"] = ts_ip
            info["https_enabled"] = bool(cert_domains)
            if dns_name:
                info["http_url"] = f"http://{dns_name}"
                if info["https_enabled"]:
                    info["https_url"] = f"https://{dns_name}"
            if ts_ip:
                info["ip_url"] = f"http://{ts_ip}"

            sc_resp = client.get("/localapi/v0/serve-config")
            if sc_resp.status_code == 200:
                sc = sc_resp.json() or {}
                info["serve_configured"] = bool(sc.get("TCP") or sc.get("Web"))
    except Exception as exc:
        info["error"] = str(exc)
    return info


def configure_tailscale_socket(name: str, sock_path: Path, backend_port: int = 8080) -> dict[str, Any]:
    """Push a working ServeConfig over LocalAPI (HTTP + IP always, HTTPS when CertDomains exist)."""
    info = inspect_tailscale_socket(name, sock_path)
    if not info["available"] or info["backend_state"] != "Running":
        return info

    cert_domain = info["dns_name"] if info["https_enabled"] else None
    serve_cfg = build_serve_config(cert_domain=cert_domain, backend_port=backend_port)
    try:
        with _uds_client(sock_path) as client:
            resp = client.post("/localapi/v0/serve-config", json=serve_cfg)
            if resp.status_code >= 300 and cert_domain is not None:
                # Fall back to HTTP-only TCPForward if HTTPS cert setup fails
                fallback_cfg = build_serve_config(cert_domain=None, backend_port=backend_port)
                resp = client.post("/localapi/v0/serve-config", json=fallback_cfg)
                info["https_enabled"] = False
                info["https_url"] = ""
            resp.raise_for_status()
            info["serve_configured"] = True
            logger.info(
                "Configured Tailscale Serve on %s (https=%s, url=%s, ip=%s)",
                name,
                info["https_enabled"],
                info["https_url"] or info["http_url"],
                info["ip_url"],
            )
    except Exception as exc:
        info["error"] = f"serve-config failed: {exc}"
        logger.warning("Tailscale serve-config failed on %s: %s", name, exc)
    return info


def configured_sockets() -> list[tuple[str, Path]]:
    socks: list[tuple[str, Path]] = [("primary", settings.tailscale_socket)]
    if settings.tailscale_socket_2:
        socks.append(("account2", settings.tailscale_socket_2))
    return socks


def get_all_tailscale_status() -> list[dict[str, Any]]:
    return [inspect_tailscale_socket(name, path) for name, path in configured_sockets()]


def repair_all_tailscale() -> list[dict[str, Any]]:
    return [configure_tailscale_socket(name, path) for name, path in configured_sockets()]


class TailscaleKeeper:
    """Periodically ensures Tailscale Serve stays configured on all active Tailscale sidecars."""

    def __init__(self) -> None:
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    def start(self) -> None:
        if self._thread and self._thread.is_alive():
            return
        self._stop.clear()
        self._thread = threading.Thread(target=self._loop, name="tailscale-keeper", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread:
            self._thread.join(timeout=3)

    def _loop(self) -> None:
        # Check quickly on boot, then every 60s
        for delay in (3, 8, 15):
            if self._stop.wait(delay):
                return
            self._ensure_once()
        while not self._stop.wait(60):
            self._ensure_once()

    def _ensure_once(self) -> None:
        for name, path in configured_sockets():
            if not path.exists():
                continue
            st = inspect_tailscale_socket(name, path)
            if st["backend_state"] == "Running" and not st["serve_configured"]:
                configure_tailscale_socket(name, path)
