const state = {
  accounts: [],
  selectedAccountId: "",
  pairingAccountId: "",
  chats: [],
  activeChat: null,
  oldestLoadedId: null,
};

const els = {
  layout: document.getElementById("layout"),
  chatList: document.getElementById("chatList"),
  chatFilter: document.getElementById("chatFilter"),
  accountSelect: document.getElementById("accountSelect"),
  addAccountBtn: document.getElementById("addAccountBtn"),
  backupBtn: document.getElementById("backupBtn"),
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

async function loadStats() {
  try {
    const res = await fetch("/api/stats");
    const st = await res.json();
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
    const cur = state.selectedAccountId;
    els.accountSelect.innerHTML =
      `<option value="">All Accounts (${state.accounts.length})</option>` +
      state.accounts.map((a) => {
        const dot = a.status === "connected" ? "●" : "○";
        return `<option value="${escapeHtml(a.id)}">${dot} ${escapeHtml(a.label || a.id)}</option>`;
      }).join("");
    els.accountSelect.value = cur;
  } catch {}
}

async function loadChats(query = "") {
  const params = new URLSearchParams();
  if (query) params.set("q", query);
  if (state.selectedAccountId) params.set("account_id", state.selectedAccountId);
  const qs = params.toString();
  const res = await fetch(qs ? `/api/chats?${qs}` : "/api/chats");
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
    els.searchContent.innerHTML = `<div style="color:#f15c6d;">Search failed: ${escapeHtml(err.message)}</div>`;
  }
}

els.aiForm.addEventListener("submit", runAISearch);
els.closeSearch.addEventListener("click", () => els.searchDrawer.classList.remove("open"));
els.backBtn.addEventListener("click", () => els.layout.classList.remove("viewing-chat"));
els.loadOlderBtn.addEventListener("click", loadOlderMessages);
els.chatFilter.addEventListener("input", () => loadChats(els.chatFilter.value));
els.accountSelect.addEventListener("change", () => {
  state.selectedAccountId = els.accountSelect.value;
  loadChats(els.chatFilter.value);
});
els.addAccountBtn.addEventListener("click", async () => {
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
    els.qrTitle.textContent = `Link WhatsApp: ${acc.label || acc.id}`;
    els.qrModal.classList.add("open");
    await pollQrStatus();
  } catch (err) {
    alert(err.message);
  }
});
els.backupBtn.addEventListener("click", async () => {
  els.backupBtn.disabled = true;
  els.backupBtn.textContent = "Backing up...";
  try {
    const res = await fetch("/api/backups", { method: "POST" });
    if (!res.ok) throw new Error("Backup failed");
    const b = await res.json();
    const kb = Math.max(1, Math.round((b.size_bytes || 0) / 1024));
    els.backupBtn.textContent = `Saved (${kb} KB)`;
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

    // Fallback check when no accounts exist yet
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
  } catch {
    // Ignore transient startup poll errors
  }
}

async function boot() {
  await Promise.all([loadStats(), loadAccounts(), loadChats(), pollQrStatus()]);
  qrPollTimer = setInterval(pollQrStatus, 3000);
  // Keep stats and chat list fresh automatically as WhatsApp pushes history sync batches
  setInterval(() => {
    loadStats();
    if (!els.chatFilter.value.trim()) {
      loadChats();
    }
  }, 5000);
  // Support Tailscale deep-links sent inside WhatsApp: /?chat=<jid>&msg=<id>
  const params = new URLSearchParams(window.location.search);
  const deepChat = params.get("chat");
  const deepMsg = params.get("msg");
  if (deepChat) {
    await openChat(deepChat, deepMsg);
  }
}

boot();
