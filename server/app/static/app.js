const state = {
  accounts: [],
  session: { is_local: true, locked: false, forced_account_id: null, active_account_id: null },
  selectedAccountId: "",
  pairingAccountId: "",
  chats: [],
  activeChat: null,
  oldestLoadedId: null,
  settingsTab: "accounts",
  tailscale: null,
  backups: [],
  stats: null,
};

const els = {
  layout: document.getElementById("layout"),
  chatList: document.getElementById("chatList"),
  chatFilter: document.getElementById("chatFilter"),
  accountSelect: document.getElementById("accountSelect"),
  addAccountBtn: document.getElementById("addAccountBtn"),
  backupBtn: document.getElementById("backupBtn"),
  settingsBtn: document.getElementById("settingsBtn"),
  threadTitle: document.getElementById("threadTitle"),
  threadBody: document.getElementById("threadBody"),
  backBtn: document.getElementById("backBtn"),
  loadOlderBtn: document.getElementById("loadOlderBtn"),
  statsPill: document.getElementById("statsPill"),
  aiForm: document.getElementById("aiForm"),
  aiQuery: document.getElementById("aiQuery"),
  searchDrawer: document.getElementById("searchDrawer"),
  searchContent: document.getElementById("searchContent"),
  closeSearch: document.getElementById("closeSearch"),
  qrModal: document.getElementById("qrModal"),
  qrTitle: document.getElementById("qrTitle"),
  qrImg: document.getElementById("qrImg"),
  qrStatusText: document.getElementById("qrStatusText"),
  dismissQrBtn: document.getElementById("dismissQrBtn"),
  loginModal: document.getElementById("loginModal"),
  loginForm: document.getElementById("loginForm"),
  loginAccountSelect: document.getElementById("loginAccountSelect"),
  loginPinInput: document.getElementById("loginPinInput"),
  loginError: document.getElementById("loginError"),
  loginPromptText: document.getElementById("loginPromptText"),
  settingsModal: document.getElementById("settingsModal"),
  closeSettingsBtn: document.getElementById("closeSettingsBtn"),
  settingsTabs: document.getElementById("settingsTabs"),
  settingsBody: document.getElementById("settingsBody"),
};

let qrDismissed = false;
let lastQrUpdated = "";
let qrPollTimer = null;

function escapeHtml(s) {
  return String(s ?? "")
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;");
}

function formatTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? String(iso) : d.toLocaleString([], {
    year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit",
  });
}

function formatBytes(b) {
  const n = Number(b || 0);
  if (n >= 1024 * 1024 * 1024) return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  if (n >= 1024) return `${Math.round(n / 1024)} KB`;
  return `${n} B`;
}

function detectSlugFromPath() {
  const m = window.location.pathname.match(/^\/u\/([^/]+)/i);
  return m ? decodeURIComponent(m[1]) : "";
}

async function loadStats() {
  try {
    const res = await fetch("/api/stats");
    const st = await res.json();
    state.stats = st;
    const mb = ((st.media_bytes || 0) / (1024 * 1024)).toFixed(0);
    els.statsPill.textContent = `${st.messages} msgs · ${st.media_files} media (${mb} MB) · ${st.embed_model}`;
  } catch {
    els.statsPill.textContent = "Offline";
  }
}

async function loadAccounts() {
  try {
    const res = await fetch("/api/accounts", { cache: "no-store" });
    if (!res.ok) return;
    const data = await res.json();
    state.accounts = data.accounts || [];
    if (data.forced_account_id) {
      state.selectedAccountId = data.forced_account_id;
    }

    // If URL is /u/<slug>, auto-select that account
    const pathSlug = detectSlugFromPath();
    if (pathSlug && !state.selectedAccountId) {
      const match = state.accounts.find(
        (a) => a.slug.toLowerCase() === pathSlug.toLowerCase() || a.id.toLowerCase() === pathSlug.toLowerCase()
      );
      if (match) state.selectedAccountId = match.id;
    }

    const cur = state.selectedAccountId;
    const options = [];
    if (!data.forced_account_id) {
      options.push(`<option value="">All Accounts (${state.accounts.length})</option>`);
    }
    state.accounts.forEach((a) => {
      const dot = a.status === "connected" ? "●" : "○";
      const lock = a.has_passcode ? " 🔒" : "";
      options.push(`<option value="${escapeHtml(a.id)}">${dot} ${escapeHtml(a.label || a.id)}${lock}</option>`);
    });
    els.accountSelect.innerHTML = options.join("");
    els.accountSelect.value = cur;
    els.accountSelect.disabled = Boolean(data.forced_account_id);
  } catch {}
}

async function checkSession() {
  const params = state.selectedAccountId ? `?account_id=${encodeURIComponent(state.selectedAccountId)}` : "";
  const res = await fetch(`/api/session${params}`, { cache: "no-store" });
  if (!res.ok) return;
  state.session = await res.json();
  if (state.session.forced_account_id) {
    state.selectedAccountId = state.session.forced_account_id;
  }
  if (state.session.locked) {
    openLoginModal(state.session.locked_account_id);
  } else {
    els.loginModal.classList.remove("open");
  }
}

function openLoginModal(preselectAccountId = "") {
  els.loginError.style.display = "none";
  els.loginPinInput.value = "";
  els.loginAccountSelect.innerHTML = state.accounts
    .map((a) => `<option value="${escapeHtml(a.id)}">${escapeHtml(a.label || a.id)}${a.has_passcode ? " (PIN)" : ""}</option>`)
    .join("");
  if (preselectAccountId) els.loginAccountSelect.value = preselectAccountId;
  els.loginModal.classList.add("open");
}

async function loadChats(query = "") {
  const params = new URLSearchParams();
  if (query) params.set("q", query);
  if (state.selectedAccountId) params.set("account_id", state.selectedAccountId);
  const qs = params.toString();
  const res = await fetch(qs ? `/api/chats?${qs}` : "/api/chats");
  if (res.status === 401) {
    openLoginModal(state.selectedAccountId);
    return;
  }
  if (!res.ok) return;
  state.chats = await res.json();
  renderChatList();
}

function renderChatList() {
  if (!state.chats.length) {
    els.chatList.innerHTML = `<div class="empty-state">No chats archived yet. Click <strong>+ Account</strong> to link a WhatsApp account or run import.bat.</div>`;
    return;
  }
  const showAcctBadge = !state.selectedAccountId && state.accounts.length > 1;
  els.chatList.innerHTML = state.chats.map((c) => `
    <div class="chat-item ${state.activeChat === c.jid ? "active" : ""}" data-jid="${escapeHtml(c.jid)}">
      <div class="chat-title">
        <span>${escapeHtml(c.name)}${showAcctBadge ? `<span class="acct-badge">${escapeHtml(c.account_label || c.account_id)}</span>` : ""}</span>
        <span style="font-size:11px; color:var(--muted);">${c.message_count}</span>
      </div>
      <div class="chat-meta">${formatTime(c.last_message_at)}</div>
    </div>
  `).join("");

  els.chatList.querySelectorAll(".chat-item").forEach((node) => {
    node.addEventListener("click", () => openChat(node.dataset.jid));
  });
}

function renderMediaBlock(m) {
  if (!m.media_id) return "";
  const url = `/api/media/${m.media_id}`;
  if (m.media_type === "image" || m.media_type === "sticker") {
    return `<div class="msg-media"><a href="${url}" target="_blank" rel="noopener"><img src="${url}" loading="lazy" alt="${escapeHtml(m.file_name)}" /></a></div>`;
  }
  if (m.media_type === "video") {
    return `<div class="msg-media"><video controls preload="metadata" src="${url}"></video></div>`;
  }
  if (m.media_type === "audio") {
    return `<div class="msg-media"><audio controls preload="none" src="${url}"></audio></div>`;
  }
  return `<div class="msg-media"><a href="${url}" target="_blank" rel="noopener" style="color:#53bdeb;">📎 ${escapeHtml(m.file_name || "Download file")}</a></div>`;
}

function renderMessageEl(m, highlightId) {
  const cls = `msg ${m.is_from_me ? "me" : ""} ${highlightId && Number(m.id) === Number(highlightId) ? "highlighted" : ""}`;
  const senderHtml = m.is_from_me ? "" : `<div class="msg-sender">${escapeHtml(m.sender_name || m.sender_jid)}</div>`;
  const text = m.body || m.caption || "";
  const transcriptHtml = m.transcript ? `<div class="msg-transcript">🎙️ ${escapeHtml(m.transcript)}</div>` : "";
  const deletedHtml = m.is_deleted_remotely ? `<span class="deleted-tag">deleted on phone (kept in vault)</span>` : "";
  return `
    <div class="${cls}" id="msg-${m.id}">
      ${senderHtml}
      ${renderMediaBlock(m)}
      ${text ? `<div>${escapeHtml(text).replaceAll("\n", "<br/>")}</div>` : ""}
      ${transcriptHtml}
      <div class="msg-time">${formatTime(m.timestamp)}${deletedHtml}</div>
    </div>
  `;
}

async function openChat(chatJid, aroundMsgId = null) {
  state.activeChat = chatJid;
  els.layout.classList.add("viewing-chat");
  renderChatList();

  const params = new URLSearchParams({ limit: "80" });
  if (aroundMsgId) params.set("around_id", String(aroundMsgId));
  const res = await fetch(`/api/chats/${encodeURIComponent(chatJid)}/messages?${params}`);
  if (res.status === 401) {
    openLoginModal(state.selectedAccountId);
    return;
  }
  if (!res.ok) {
    els.threadBody.innerHTML = `<div class="empty-state">Could not load chat.</div>`;
    return;
  }
  const data = await res.json();
  els.threadTitle.textContent = `${data.chat.name} (${data.chat.message_count})`;
  els.loadOlderBtn.style.display = data.messages.length ? "inline-block" : "none";
  state.oldestLoadedId = data.messages.length ? data.messages[0].id : null;

  els.threadBody.innerHTML = data.messages.map((m) => renderMessageEl(m, aroundMsgId)).join("");
  if (aroundMsgId) {
    const target = document.getElementById(`msg-${aroundMsgId}`);
    if (target) target.scrollIntoView({ behavior: "smooth", block: "center" });
  } else {
    els.threadBody.scrollTop = els.threadBody.scrollHeight;
  }
}

async function loadOlderMessages() {
  if (!state.activeChat || !state.oldestLoadedId) return;
  const prevHeight = els.threadBody.scrollHeight;
  const res = await fetch(
    `/api/chats/${encodeURIComponent(state.activeChat)}/messages?before_id=${state.oldestLoadedId}&limit=60`
  );
  const data = await res.json();
  if (!data.messages.length) {
    els.loadOlderBtn.style.display = "none";
    return;
  }
  state.oldestLoadedId = data.messages[0].id;
  els.threadBody.insertAdjacentHTML("afterbegin", data.messages.map((m) => renderMessageEl(m, null)).join(""));
  els.threadBody.scrollTop = els.threadBody.scrollHeight - prevHeight;
}

async function runAISearch(e) {
  e.preventDefault();
  const q = els.aiQuery.value.trim();
  if (!q) return;

  els.searchDrawer.classList.add("open");
  els.searchContent.innerHTML = `<div style="color:var(--muted); font-size:13px;">Searching local EmbeddingGemma 2 index...</div>`;

  try {
    const body = { query: q, top_k: 8, synthesize: true };
    if (state.selectedAccountId) body.account_id = state.selectedAccountId;
    const res = await fetch("/api/ask", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (res.status === 401) {
      els.searchDrawer.classList.remove("open");
      openLoginModal(state.selectedAccountId);
      return;
    }
    const data = await res.json();
    let html = "";
    if (data.answer) {
      html += `<div class="ai-answer">${escapeHtml(data.answer)}</div>`;
    }
    if (!data.hits || !data.hits.length) {
      html += `<div style="color:var(--muted); font-size:13px;">No matches found.</div>`;
    } else {
      html += data.hits.map((h) => `
        <div class="hit-card" data-jid="${escapeHtml(h.chat_jid)}" data-msg="${h.first_message_id}">
          <div class="hit-meta">${escapeHtml(h.chat_name)} · ${escapeHtml(h.timestamp)} ${h.media_id ? `· 📎 ${escapeHtml(h.media_type)} #${h.media_id}` : ""}</div>
          <div class="hit-snippet">${escapeHtml(h.snippet.slice(0, 320))}</div>
        </div>
      `).join("");
    }
    els.searchContent.innerHTML = html;
    els.searchContent.querySelectorAll(".hit-card").forEach((card) => {
      card.addEventListener("click", () => {
        els.searchDrawer.classList.remove("open");
        openChat(card.dataset.jid, card.dataset.msg);
      });
    });
  } catch (err) {
    els.searchContent.innerHTML = `<div style="color:var(--danger);">Search failed: ${escapeHtml(err.message)}</div>`;
  }
}

async function startAddAccount() {
  const label = window.prompt("Name for this WhatsApp account (e.g. Personal, Work, Jessi):", "");
  if (label === null) return;
  try {
    const res = await fetch("/api/accounts", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ label: label.trim() }),
    });
    if (!res.ok) throw new Error("Failed to start new pairing session");
    const acc = await res.json();
    state.pairingAccountId = acc.id;
    qrDismissed = false;
    lastQrUpdated = "";
    els.settingsModal.classList.remove("open");
    els.qrTitle.textContent = `Link WhatsApp: ${acc.label || acc.id}`;
    els.qrModal.classList.add("open");
    await pollQrStatus();
  } catch (err) {
    alert(err.message);
  }
}

/* =========================== Settings Modal =========================== */

async function openSettings(tab = "accounts") {
  state.settingsTab = tab;
  els.settingsModal.classList.add("open");
  els.settingsTabs.querySelectorAll(".tab-btn").forEach((b) => {
    b.classList.toggle("active", b.dataset.tab === tab);
  });
  await renderSettingsTab();
}

async function renderSettingsTab() {
  els.settingsBody.innerHTML = `<div style="color:var(--muted); font-size:13px;">Loading...</div>`;
  if (state.settingsTab === "accounts") {
    await Promise.all([loadAccounts(), fetchTailscaleData()]);
    renderAccountsSettings();
  } else if (state.settingsTab === "tailscale") {
    await fetchTailscaleData();
    renderTailscaleSettings();
  } else if (state.settingsTab === "backups") {
    await Promise.all([loadAccounts(), fetchBackupsData()]);
    renderBackupsSettings();
  } else {
    await loadStats();
    renderSystemSettings();
  }
}

async function fetchTailscaleData() {
  try {
    const res = await fetch("/api/tailscale", { cache: "no-store" });
    if (res.ok) state.tailscale = await res.json();
  } catch {}
}

async function fetchBackupsData() {
  try {
    const res = await fetch("/api/backups", { cache: "no-store" });
    if (res.ok) state.backups = (await res.json()).backups || [];
  } catch {}
}

function renderAccountsSettings() {
  const base = (state.tailscale && state.tailscale.effective_url) || window.location.origin;
  const rows = state.accounts.map((a) => {
    const statusPill = a.status === "connected"
      ? `<span class="pill">Connected</span>`
      : `<span class="pill warn">${escapeHtml(a.status)}</span>`;
    const acctUrl = `${base.replace(/\/$/, "")}/u/${encodeURIComponent(a.slug || a.id)}`;
    return `
      <div class="card-box" data-aid="${escapeHtml(a.id)}">
        <div class="row">
          <div>
            <strong>${escapeHtml(a.label || a.id)}</strong> ${statusPill}
            ${a.has_passcode ? `<span class="pill warn" style="margin-left:4px;">PIN Locked</span>` : ""}
            <div style="font-size:12px; color:var(--muted); margin-top:2px;">
              ${escapeHtml(a.jid || "Waiting to pair")} · ${a.chat_count} chats · ${a.message_count} msgs · ${formatBytes(a.media_bytes)}
            </div>
          </div>
          <div style="display:flex; gap:6px; flex-wrap:wrap;">
            <button class="secondary js-switch-acct" type="button" data-aid="${escapeHtml(a.id)}">Switch</button>
            <button class="secondary js-backup-acct" type="button" data-aid="${escapeHtml(a.id)}">Backup</button>
            <button class="danger js-unlink-acct" type="button" data-aid="${escapeHtml(a.id)}">Unlink</button>
          </div>
        </div>
        <div class="mono">Direct URL: ${escapeHtml(acctUrl)}</div>
        <div class="field-grid">
          <label>Display Name
            <input class="js-in-label" value="${escapeHtml(a.label)}" />
          </label>
          <label>URL Slug (/u/&lt;slug&gt;)
            <input class="js-in-slug" value="${escapeHtml(a.slug)}" />
          </label>
          <label>Dedicated MagicDNS Hostname (optional, e.g. wa-jessi.tail123.ts.net)
            <input class="js-in-host" value="${escapeHtml(a.custom_hostname)}" placeholder="whatsapp-vault-2.tailnet.ts.net" />
          </label>
          <label>Account PIN (leave blank to keep current)
            <input class="js-in-pin" type="password" placeholder="${a.has_passcode ? "•••• (set)" : "No PIN"}" />
          </label>
        </div>
        <div class="row">
          <span class="js-save-msg" style="font-size:12px; color:var(--accent);"></span>
          <div style="display:flex; gap:6px;">
            ${a.has_passcode ? `<button class="secondary js-clear-pin" type="button" data-aid="${escapeHtml(a.id)}">Clear PIN</button>` : ""}
            <button class="js-save-acct" type="button" data-aid="${escapeHtml(a.id)}">Save Account</button>
          </div>
        </div>
      </div>
    `;
  }).join("");

  els.settingsBody.innerHTML = `
    <div class="row">
      <div style="font-size:13px; color:var(--muted);">Link multiple WhatsApp accounts, assign each a private <span class="mono">/u/&lt;slug&gt;</span> or dedicated MagicDNS hostname, and protect each with its own PIN.</div>
      <button id="settingsAddAcctBtn" type="button">+ Link WhatsApp Account</button>
    </div>
    ${rows || `<div class="card-box">No accounts linked yet.</div>`}
  `;

  document.getElementById("settingsAddAcctBtn").onclick = startAddAccount;
  els.settingsBody.querySelectorAll(".js-switch-acct").forEach((btn) => {
    btn.onclick = async () => {
      state.selectedAccountId = btn.dataset.aid;
      els.accountSelect.value = btn.dataset.aid;
      els.settingsModal.classList.remove("open");
      await checkSession();
      await loadChats(els.chatFilter.value);
    };
  });
  els.settingsBody.querySelectorAll(".js-backup-acct").forEach((btn) => {
    btn.onclick = async () => {
      btn.disabled = true;
      btn.textContent = "Backing up...";
      const res = await fetch(`/api/accounts/${encodeURIComponent(btn.dataset.aid)}/backup`, { method: "POST" });
      if (res.ok) {
        const d = await res.json();
        btn.textContent = `Saved (${formatBytes(d.size_bytes)})`;
      } else {
        btn.textContent = "Failed";
      }
      setTimeout(() => { btn.textContent = "Backup"; btn.disabled = false; }, 3000);
    };
  });
  els.settingsBody.querySelectorAll(".js-unlink-acct").forEach((btn) => {
    btn.onclick = async () => {
      if (!confirm("Unlink this WhatsApp account? Archived messages remain safely stored in the vault.")) return;
      await fetch(`/api/accounts/${encodeURIComponent(btn.dataset.aid)}`, { method: "DELETE" });
      await renderSettingsTab();
    };
  });
  els.settingsBody.querySelectorAll(".js-clear-pin").forEach((btn) => {
    btn.onclick = async () => {
      await fetch(`/api/accounts/${encodeURIComponent(btn.dataset.aid)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ clear_passcode: true }),
      });
      await renderSettingsTab();
    };
  });
  els.settingsBody.querySelectorAll(".js-save-acct").forEach((btn) => {
    btn.onclick = async () => {
      const box = btn.closest(".card-box");
      const payload = {
        label: box.querySelector(".js-in-label").value.trim(),
        slug: box.querySelector(".js-in-slug").value.trim(),
        custom_hostname: box.querySelector(".js-in-host").value.trim(),
      };
      const pinVal = box.querySelector(".js-in-pin").value.trim();
      if (pinVal) payload.passcode = pinVal;
      const res = await fetch(`/api/accounts/${encodeURIComponent(btn.dataset.aid)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const msg = box.querySelector(".js-save-msg");
      if (res.ok) {
        msg.textContent = "Saved!";
        await loadAccounts();
      } else {
        msg.textContent = "Save failed";
      }
    };
  });
}

function renderTailscaleSettings() {
  const nodes = (state.tailscale && state.tailscale.nodes) || [];
  const cards = nodes.map((n) => {
    const isRunning = n.backend_state === "Running";
    const pillCls = isRunning ? "" : (n.backend_state === "NeedsLogin" ? "warn" : "err");
    const loginHtml = n.auth_url
      ? `<div style="margin-top:4px;"><a href="${escapeHtml(n.auth_url)}" target="_blank" rel="noopener" style="color:#25d366; font-weight:700;">→ Click here to Sign In to Tailscale (${escapeHtml(n.name)})</a></div>`
      : "";
    const httpsNote = isRunning && !n.https_enabled
      ? `<div style="font-size:12px; color:#f6c343;">HTTPS Certificates are disabled on your tailnet. Use the HTTP/IP URL below, or enable HTTPS at <a href="https://login.tailscale.com/admin/dns" target="_blank" style="color:#53bdeb;">Tailscale Admin → DNS</a> and click Repair.</div>`
      : "";
    return `
      <div class="card-box">
        <div class="row">
          <strong>Tailscale Node: ${escapeHtml(n.name)}</strong>
          <span class="pill ${pillCls}">${escapeHtml(n.backend_state)}</span>
        </div>
        ${n.https_url ? `<div class="mono">HTTPS MagicDNS: ${escapeHtml(n.https_url)}</div>` : ""}
        ${n.http_url ? `<div class="mono">HTTP MagicDNS:  ${escapeHtml(n.http_url)}</div>` : ""}
        ${n.ip_url ? `<div class="mono">Direct IP URL:  ${escapeHtml(n.ip_url)}</div>` : ""}
        <div style="font-size:12px; color:var(--muted);">Serve active: <strong>${n.serve_configured ? "Yes" : "No"}</strong> ${n.error ? `· ${escapeHtml(n.error)}` : ""}</div>
        ${loginHtml}
        ${httpsNote}
      </div>
    `;
  }).join("");

  els.settingsBody.innerHTML = `
    <div class="row">
      <div style="font-size:13px; color:var(--muted);">Live status directly from Tailscale's LocalAPI socket. For a 2nd dedicated MagicDNS URL, set <span class="mono">COMPOSE_PROFILES=tailscale-multi</span> + <span class="mono">TS_HOSTNAME_2</span> in <span class="mono">.env</span>.</div>
      <button id="repairTsBtn" type="button">Repair Tailscale Routing</button>
    </div>
    ${cards}
  `;

  document.getElementById("repairTsBtn").onclick = async (e) => {
    e.target.disabled = true;
    e.target.textContent = "Repairing...";
    const res = await fetch("/api/tailscale/repair", { method: "POST" });
    if (res.ok) state.tailscale = { ...(state.tailscale || {}), ...(await res.json()) };
    await fetchTailscaleData();
    renderTailscaleSettings();
  };
}

function renderBackupsSettings() {
  const listHtml = state.backups.map((b) => `
    <div class="row" style="padding:8px 0; border-bottom:1px solid var(--border); font-size:13px;">
      <div>
        <span class="pill ${b.scope === "all" ? "" : "warn"}" style="margin-right:6px;">${b.scope === "all" ? "Full DB" : escapeHtml(b.slug || "Account")}</span>
        <span class="mono">${escapeHtml(b.file)}</span>
      </div>
      <div style="color:var(--muted); font-size:12px;">${formatBytes(b.size_bytes)} · ${formatTime(b.modified_at)}</div>
    </div>
  `).join("");

  els.settingsBody.innerHTML = `
    <div class="row">
      <div style="font-size:13px; color:var(--muted);">Daily automatic backups include the full PostgreSQL database plus individual portable JSON backups for every linked account (stored in <span class="mono">&lt;VAULT_DATA_DIR&gt;/backups</span>).</div>
      <button id="backupAllNowBtn" type="button">Backup All Accounts Now</button>
    </div>
    <div class="card-box">
      ${listHtml || `<div style="color:var(--muted); font-size:13px;">No backups saved yet. Click Backup All Accounts Now to create one immediately.</div>`}
    </div>
  `;

  document.getElementById("backupAllNowBtn").onclick = async (e) => {
    e.target.disabled = true;
    e.target.textContent = "Backing up...";
    await fetch("/api/backups", { method: "POST" });
    await fetchBackupsData();
    renderBackupsSettings();
  };
}

function renderSystemSettings() {
  const st = state.stats || {};
  els.settingsBody.innerHTML = `
    <div class="card-box">
      <div class="row"><strong>AI Search Engine</strong><span class="pill">Active</span></div>
      <div style="font-size:13px; color:var(--muted);">
        Embed model: <span class="mono">${escapeHtml(st.embed_model || "embeddinggemma-2")}</span> (multimodal: ${st.multimodal ? "on" : "off"})<br/>
        Chat model: <span class="mono">${escapeHtml(st.chat_model || "granite4:micro-h")}</span><br/>
        Indexed chunks: <strong>${st.chunks || 0}</strong> · Pending messages: <strong>${st.pending_messages || 0}</strong>
      </div>
      <div style="display:flex; gap:8px; margin-top:6px;">
        <button id="reindexBtn" class="secondary" type="button">Index Pending Now</button>
        <button id="fullReindexBtn" class="danger" type="button">Full Reindex</button>
      </div>
    </div>
  `;
  document.getElementById("reindexBtn").onclick = async (e) => {
    e.target.textContent = "Indexing...";
    await fetch("/api/reindex", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ full: false }) });
    await loadStats();
    renderSystemSettings();
  };
  document.getElementById("fullReindexBtn").onclick = async () => {
    if (!confirm("Rebuild all AI embeddings from scratch?")) return;
    await fetch("/api/reindex", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ full: true }) });
    await loadStats();
    renderSystemSettings();
  };
}

/* =========================== Events & Boot =========================== */

els.aiForm.addEventListener("submit", runAISearch);
els.closeSearch.addEventListener("click", () => els.searchDrawer.classList.remove("open"));
els.backBtn.addEventListener("click", () => els.layout.classList.remove("viewing-chat"));
els.loadOlderBtn.addEventListener("click", loadOlderMessages);
els.chatFilter.addEventListener("input", () => loadChats(els.chatFilter.value));
els.addAccountBtn.addEventListener("click", startAddAccount);
els.settingsBtn.addEventListener("click", () => openSettings("accounts"));
els.closeSettingsBtn.addEventListener("click", () => els.settingsModal.classList.remove("open"));
els.settingsTabs.querySelectorAll(".tab-btn").forEach((b) => {
  b.addEventListener("click", () => openSettings(b.dataset.tab));
});

els.accountSelect.addEventListener("change", async () => {
  state.selectedAccountId = els.accountSelect.value;
  await checkSession();
  if (!state.session.locked) {
    await loadChats(els.chatFilter.value);
  }
});

els.loginForm.addEventListener("submit", async (e) => {
  e.preventDefault();
  els.loginError.style.display = "none";
  const accountId = els.loginAccountSelect.value;
  const passcode = els.loginPinInput.value;
  const res = await fetch("/api/auth/login", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ account_id: accountId, passcode }),
  });
  if (!res.ok) {
    els.loginError.textContent = "Incorrect PIN. Try again.";
    els.loginError.style.display = "block";
    return;
  }
  state.selectedAccountId = accountId;
  els.accountSelect.value = accountId;
  els.loginModal.classList.remove("open");
  await checkSession();
  await loadChats(els.chatFilter.value);
});

els.backupBtn.addEventListener("click", async () => {
  els.backupBtn.disabled = true;
  els.backupBtn.textContent = "Backing up...";
  try {
    const res = await fetch("/api/backups", { method: "POST" });
    if (!res.ok) throw new Error("Backup failed");
    const d = await res.json();
    const totalAccts = (d.accounts || []).length;
    els.backupBtn.textContent = `Saved (${totalAccts} accts)`;
    setTimeout(() => { els.backupBtn.textContent = "Backup"; els.backupBtn.disabled = false; }, 3500);
  } catch {
    els.backupBtn.textContent = "Backup failed";
    setTimeout(() => { els.backupBtn.textContent = "Backup"; els.backupBtn.disabled = false; }, 3000);
  }
});

els.dismissQrBtn.addEventListener("click", () => {
  qrDismissed = true;
  state.pairingAccountId = "";
  els.qrModal.classList.remove("open");
});

async function pollQrStatus() {
  try {
    await loadAccounts();
    const pending = state.pairingAccountId
      ? state.accounts.find((a) => a.id === state.pairingAccountId)
      : state.accounts.find((a) => a.has_qr);

    if (pending && pending.has_qr && !qrDismissed) {
      els.qrTitle.textContent = `Link WhatsApp: ${pending.label || pending.id}`;
      els.qrModal.classList.add("open");
      if (pending.updated_at !== lastQrUpdated) {
        lastQrUpdated = pending.updated_at;
        els.qrImg.src = `/api/accounts/${encodeURIComponent(pending.id)}/qr.svg?t=${encodeURIComponent(pending.updated_at || Date.now())}`;
        els.qrStatusText.textContent = "QR refreshes automatically — scan with WhatsApp.";
      }
      return;
    }

    if (state.pairingAccountId && pending && pending.status === "connected") {
      state.pairingAccountId = "";
      els.qrModal.classList.remove("open");
      await Promise.all([loadStats(), loadChats(els.chatFilter.value)]);
      return;
    }

    if (state.accounts.length === 0) {
      const res = await fetch("/api/qr", { cache: "no-store" });
      if (!res.ok) return;
      const st = await res.json();
      if (st.state === "qr" && st.has_qr && !qrDismissed) {
        els.qrModal.classList.add("open");
        if (st.updated_at !== lastQrUpdated) {
          lastQrUpdated = st.updated_at;
          els.qrImg.src = `/api/qr.svg?t=${encodeURIComponent(st.updated_at || Date.now())}`;
        }
      }
    } else if (!state.pairingAccountId && !pending) {
      els.qrModal.classList.remove("open");
    }
  } catch {}
}

async function boot() {
  await loadAccounts();
  await checkSession();
  await Promise.all([loadStats(), pollQrStatus()]);
  if (!state.session.locked) {
    await loadChats();
  }
  qrPollTimer = setInterval(pollQrStatus, 3000);
  setInterval(() => {
    loadStats();
    if (!state.session.locked && !els.chatFilter.value.trim()) {
      loadChats();
    }
  }, 5000);

  const params = new URLSearchParams(window.location.search);
  const deepChat = params.get("chat");
  const deepMsg = params.get("msg");
  if (deepChat && !state.session.locked) {
    await openChat(deepChat, deepMsg);
  }
}

boot();
