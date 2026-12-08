const state = {
  csrfToken: "",
  version: "",
  accounts: [],
  categories: [],
  granularity: "monthly",
  period: "all",
  summary: null,
  updateStatus: null,
  updatePollTimer: null,
  updatePollTarget: "",
  updatePollPrevVer: "",
  updatePollStartedAt: 0,
  justUpdated: false,
  txFilters: { category: "all", account: "all", q: "" },
};

const DISMISSED_UPDATE_KEY = "spendbox_dismissed_update_at";
const NEW_CAT_VALUE = "__new__";
const CAT_PALETTE = [
  "#3b82f6", "#a855f7", "#14b8a6", "#f43f5e", "#eab308", "#06b6d4",
  "#ec4899", "#84cc16", "#f97316", "#6366f1", "#10b981", "#64748b",
];
let catModalCallbacks = null;

function safeColor(c) {
  return /^#[0-9a-fA-F]{6}$/.test(c || "") ? c : "#6366f1";
}

function nextUnusedColor() {
  const used = new Set(state.categories.map((c) => (c.color || "").toLowerCase()));
  return CAT_PALETTE.find((c) => !used.has(c)) || CAT_PALETTE[state.categories.length % CAT_PALETTE.length];
}

function buildCategoryOptions({ includeUncat = false, includeKind = false, includeNew = true } = {}) {
  let html = includeUncat ? `<option value="">— Uncategorized —</option>` : "";
  html += state.categories.map((c) => {
    const label = includeKind ? `${esc(c.name)} (${esc(c.kind)})` : esc(c.name);
    return `<option value="${esc(c.id)}">${label}</option>`;
  }).join("");
  if (includeNew) {
    html += `<option value="${NEW_CAT_VALUE}">+ New Category…</option>`;
  }
  return html;
}

function refreshAllCategorySelects() {
  populateSelects();
  document.querySelectorAll(".q-cat").forEach((sel) => {
    const cur = sel.value === NEW_CAT_VALUE ? (sel.dataset.prev || "") : sel.value;
    sel.innerHTML = buildCategoryOptions();
    if (cur && catById(cur)) sel.value = cur;
    sel.dataset.prev = sel.value;
  });
  document.querySelectorAll(".tx-inline-cat").forEach((sel) => {
    const cur = sel.value === NEW_CAT_VALUE ? (sel.dataset.prev || "") : sel.value;
    sel.innerHTML = buildCategoryOptions({ includeUncat: true });
    sel.value = cur && catById(cur) ? cur : "";
    sel.dataset.prev = sel.value;
  });
}

function openNewCategoryModal({ defaultKind = "expense", onCreated = null, onCancel = null } = {}) {
  catModalCallbacks = { onCreated, onCancel };
  const modal = document.getElementById("category-modal");
  const nameInput = document.getElementById("cat-name-input");
  const kindInput = document.getElementById("cat-kind-input");
  const colorInput = document.getElementById("cat-color-input");
  const errEl = document.getElementById("cat-form-error");
  nameInput.value = "";
  kindInput.value = ["expense", "income", "transfer"].includes(defaultKind) ? defaultKind : "expense";
  colorInput.value = nextUnusedColor();
  errEl.classList.add("hidden");
  modal.classList.remove("hidden");
  setTimeout(() => nameInput.focus(), 0);
}

function closeNewCategoryModal(cancelled = false) {
  const modal = document.getElementById("category-modal");
  if (modal.classList.contains("hidden")) return;
  modal.classList.add("hidden");
  const cb = catModalCallbacks;
  catModalCallbacks = null;
  if (cancelled && cb?.onCancel) cb.onCancel();
}

function fmtCents(cents, showPlus = false) {
  const neg = cents < 0;
  const abs = Math.abs(cents);
  const formatted = "$" + (abs / 100).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  if (neg) return "-" + formatted;
  if (showPlus && cents > 0) return "+" + formatted;
  return formatted;
}

function esc(str) {
  return String(str ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function toast(msg) {
  const el = document.getElementById("toast");
  el.textContent = msg;
  el.classList.remove("hidden");
  clearTimeout(window._toastTimer);
  window._toastTimer = setTimeout(() => el.classList.add("hidden"), 3500);
}

async function api(path, opts = {}) {
  const headers = Object.assign({ "Content-Type": "application/json" }, opts.headers || {});
  if (opts.method && opts.method !== "GET") {
    headers["X-SpendBox-CSRF"] = state.csrfToken;
  }
  const resp = await fetch(path, { ...opts, headers });
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Error(data.error || `HTTP ${resp.status}`);
  return data;
}

function catById(id) {
  return state.categories.find((c) => c.id === id);
}

function switchTab(tabName) {
  document.querySelectorAll(".tab").forEach((b) => b.classList.toggle("active", b.dataset.tab === tabName));
  document.querySelectorAll(".tab-panel").forEach((p) => p.classList.toggle("active", p.id === `tab-${tabName}`));
  if (tabName === "label") loadLabelQueue();
  if (tabName === "transactions") loadTransactions();
  if (tabName === "statements") loadStatements();
  if (tabName === "rules") loadRules();
}

function isUpdateOpDismissed(at) {
  if (!at) return false;
  try { return localStorage.getItem(DISMISSED_UPDATE_KEY) === at; } catch { return false; }
}

function dismissUpdateOp(at) {
  if (!at) return;
  try { localStorage.setItem(DISMISSED_UPDATE_KEY, at); } catch {}
}

function clearDismissedUpdateOp() {
  try { localStorage.removeItem(DISMISSED_UPDATE_KEY); } catch {}
}

function stopUpdatePolling() {
  if (state.updatePollTimer) {
    clearInterval(state.updatePollTimer);
    state.updatePollTimer = null;
  }
}

function startUpdatePolling(prevVersion, targetVersion) {
  if (state.updatePollTimer) return;
  state.updatePollPrevVer = prevVersion || state.version || "";
  state.updatePollTarget = targetVersion || "";
  state.updatePollStartedAt = Date.now();

  const pollOnce = async () => {
    if (Date.now() - state.updatePollStartedAt > 90000) {
      stopUpdatePolling();
      const base = Object.assign({}, state.updateStatus || {}, {
        current_version: state.version,
        last_op_state: "failed",
        last_op_message: "Timed out waiting for update — check journalctl -u spendbox-updater.service",
        last_op_at: new Date().toISOString(),
      });
      renderUpdateBanner(base);
      toast("Update status check timed out");
      return;
    }

    try {
      const resp = await fetch("/api/update/status", { cache: "no-store" });
      if (resp.status === 401) {
        // Fallback when upgrading across a non-persisted session restart: check unauthenticated /healthz.
        const hResp = await fetch("/healthz", { cache: "no-store" });
        if (hResp.ok) {
          const h = await hResp.json().catch(() => ({}));
          if (h.version && state.updatePollPrevVer && h.version !== state.updatePollPrevVer) {
            stopUpdatePolling();
            state.version = h.version;
            state.justUpdated = true;
            document.getElementById("version-tag").textContent = h.version;
            clearDismissedUpdateOp();
            renderUpdateBanner({
              current_version: h.version,
              update_available: false,
              last_op_state: "succeeded",
              last_op_message: `Updated to ${h.version} (reload and sign in to continue)`,
              last_op_at: new Date().toISOString(),
            });
            toast(`Updated to ${h.version}!`);
          }
        }
        return;
      }
      if (!resp.ok) {
        document.getElementById("update-op-msg").textContent = " · Restarting SpendBox service…";
        return;
      }
      const st = await resp.json();
      if (st.current_version && st.current_version !== state.version) {
        state.version = st.current_version;
        document.getElementById("version-tag").textContent = st.current_version;
      }
      if (st.last_op_state === "succeeded") {
        stopUpdatePolling();
        state.justUpdated = true;
        clearDismissedUpdateOp();
        renderUpdateBanner(st);
        toast(`Updated to ${st.current_version}!`);
        return;
      }
      if (st.last_op_state === "failed") {
        stopUpdatePolling();
        clearDismissedUpdateOp();
        renderUpdateBanner(st);
        toast(`Update failed: ${st.last_op_message || "check logs"}`);
        return;
      }
      if (state.updatePollTarget && st.current_version === state.updatePollTarget &&
          st.last_op_state !== "queued" && st.last_op_state !== "applying") {
        stopUpdatePolling();
        state.justUpdated = true;
        clearDismissedUpdateOp();
        renderUpdateBanner(Object.assign({}, st, {
          last_op_state: "succeeded",
          last_op_message: st.last_op_message || `Updated to ${st.current_version}`,
          last_op_at: st.last_op_at || new Date().toISOString(),
        }));
        toast(`Updated to ${st.current_version}!`);
        return;
      }
      renderUpdateBanner(st);
    } catch {
      document.getElementById("update-op-msg").textContent = " · Restarting SpendBox service…";
    }
  };

  state.updatePollTimer = setInterval(pollOnce, 1500);
}

function renderUpdateBanner(u) {
  state.updateStatus = u;
  const banner = document.getElementById("update-banner");
  const titleEl = document.getElementById("update-banner-title");
  const verEl = document.getElementById("update-ver-label");
  const msgEl = document.getElementById("update-op-msg");
  const link = document.getElementById("update-release-link");
  const btnTrigger = document.getElementById("btn-trigger-update");
  const btnReload = document.getElementById("btn-reload-ui");
  const btnDismiss = document.getElementById("btn-dismiss-update");

  banner.classList.remove("is-updating", "is-success", "is-error");

  if (!u) {
    banner.classList.add("hidden");
    return;
  }

  const op = u.last_op_state || "";
  const opAt = u.last_op_at || "";
  const dismissed = isUpdateOpDismissed(opAt);
  const recentSuccess = op === "succeeded" && (state.justUpdated || (opAt && (Date.now() - new Date(opAt).getTime()) < 24 * 60 * 60 * 1000));

  if (op === "queued" || op === "applying") {
    banner.classList.remove("hidden");
    banner.classList.add("is-updating");
    titleEl.textContent = "Updating SpendBox:";
    const target = u.latest_version || state.updatePollTarget;
    verEl.textContent = target && target !== u.current_version ? `${u.current_version} → ${target}` : u.current_version;
    msgEl.textContent = u.last_op_message ? ` · ${u.last_op_message}` : " · In progress…";
    btnTrigger.classList.remove("hidden");
    btnTrigger.disabled = true;
    btnTrigger.textContent = "Updating…";
    btnReload.classList.add("hidden");
    btnDismiss.classList.add("hidden");
    link.classList.toggle("hidden", !u.release_url);
    if (u.release_url) link.href = u.release_url;
    startUpdatePolling(u.current_version, target);
    return;
  }

  if (op === "failed" && !dismissed) {
    banner.classList.remove("hidden");
    banner.classList.add("is-error");
    titleEl.textContent = "Update failed:";
    verEl.textContent = u.latest_version && u.update_available ? `${u.current_version} → ${u.latest_version}` : u.current_version;
    msgEl.textContent = u.last_op_message ? ` · ${u.last_op_message}` : " · Inspect journalctl -u spendbox-updater.service";
    btnTrigger.classList.toggle("hidden", !u.update_available);
    btnTrigger.disabled = false;
    btnTrigger.textContent = "Retry Update";
    btnReload.classList.add("hidden");
    btnDismiss.classList.remove("hidden");
    link.classList.toggle("hidden", !u.release_url);
    if (u.release_url) link.href = u.release_url;
    return;
  }

  if (u.update_available) {
    banner.classList.remove("hidden");
    titleEl.textContent = "Update available:";
    verEl.textContent = u.latest_version ? `${u.current_version} → ${u.latest_version}` : u.current_version;
    msgEl.textContent = "";
    btnTrigger.classList.remove("hidden");
    btnTrigger.disabled = false;
    btnTrigger.textContent = "Update Now";
    btnReload.classList.add("hidden");
    btnDismiss.classList.add("hidden");
    link.classList.toggle("hidden", !u.release_url);
    if (u.release_url) link.href = u.release_url;
    return;
  }

  if (recentSuccess && !dismissed) {
    banner.classList.remove("hidden");
    banner.classList.add("is-success");
    titleEl.textContent = "Update succeeded:";
    verEl.textContent = `Now running ${u.current_version}`;
    msgEl.textContent = u.last_op_message ? ` · ${u.last_op_message}` : "";
    btnTrigger.classList.add("hidden");
    btnReload.classList.toggle("hidden", !state.justUpdated);
    btnDismiss.classList.remove("hidden");
    link.classList.toggle("hidden", !u.release_url);
    if (u.release_url) link.href = u.release_url;
    return;
  }

  banner.classList.add("hidden");
}

function renderSyncBanner(sync) {
  const banner = document.getElementById("sync-banner");
  const msg = document.getElementById("sync-banner-msg");
  if (!sync || !sync.state) {
    banner.classList.add("hidden");
    return;
  }
  const updated = sync.updated_at ? new Date(sync.updated_at) : null;
  const stale = updated && (Date.now() - updated.getTime()) > 24 * 60 * 60 * 1000;
  if (sync.state === "failed" || sync.state === "warning") {
    const fallback = sync.state === "failed" ? "Last sync failed" : "Last sync completed with warnings";
    msg.textContent = `${sync.message || fallback} (${updated ? updated.toLocaleString() : "unknown time"})`;
    banner.classList.remove("hidden");
  } else if (stale) {
    msg.textContent = `Last sync was over 24 hours ago (${updated.toLocaleString()})`;
    banner.classList.remove("hidden");
  } else {
    banner.classList.add("hidden");
  }
}

async function bootstrap() {
  const auth = await api("/api/auth/status");
  if (auth.auth_enabled && !auth.authenticated) {
    document.getElementById("login-modal").classList.remove("hidden");
    document.getElementById("login-password").focus();
    return;
  }
  document.getElementById("login-modal").classList.add("hidden");

  const data = await api("/api/bootstrap");
  state.csrfToken = data.csrf_token;
  state.version = data.version;
  state.accounts = data.accounts || [];
  state.categories = data.categories || [];
  document.getElementById("version-tag").textContent = data.version;
  document.getElementById("btn-logout").classList.toggle("hidden", !data.auth_enabled);

  const badgeRev = document.getElementById("badge-review");
  if (data.needs_review > 0) {
    badgeRev.textContent = data.needs_review;
    badgeRev.classList.remove("hidden");
  } else {
    badgeRev.classList.add("hidden");
  }

  populateSelects();
  renderUpdateBanner(data.update);
  renderSyncBanner(data.sync_status);
  await loadSummary();
}

function populateSelects() {
  const catFilter = document.getElementById("tx-cat-filter");
  const prevFilter = catFilter.value || state.txFilters.category || "all";
  catFilter.innerHTML = `<option value="all">All Categories</option><option value="uncategorized">Uncategorized</option>` +
    state.categories.map((c) => `<option value="${esc(c.id)}">${esc(c.name)}</option>`).join("");
  if (prevFilter === "all" || prevFilter === "uncategorized" || catById(prevFilter)) {
    catFilter.value = prevFilter;
  }

  const acctFilter = document.getElementById("tx-acct-filter");
  const prevAcct = acctFilter.value || state.txFilters.account || "all";
  acctFilter.innerHTML = `<option value="all">All Accounts</option>` +
    state.accounts.map((a) => `<option value="${esc(a.slug)}">${esc(a.name)}</option>`).join("");
  if (prevAcct === "all" || state.accounts.some((a) => a.slug === prevAcct)) {
    acctFilter.value = prevAcct;
  }

  const ruleCat = document.getElementById("rule-category");
  const prevRuleCat = ruleCat.value && ruleCat.value !== NEW_CAT_VALUE ? ruleCat.value : "";
  ruleCat.innerHTML = buildCategoryOptions({ includeKind: true });
  if (prevRuleCat && catById(prevRuleCat)) {
    ruleCat.value = prevRuleCat;
  }
  ruleCat.dataset.prev = ruleCat.value;
}

async function loadSummary() {
  const q = new URLSearchParams({ granularity: state.granularity, period: state.period });
  const s = await api(`/api/summary?${q.toString()}`);
  state.summary = s;

  // Populate period dropdown
  const sel = document.getElementById("period-select");
  sel.innerHTML = `<option value="all">All Periods</option>` +
    (s.available_periods || []).map((p) => `<option value="${esc(p)}">${esc(p)}</option>`).join("");
  if ((s.available_periods || []).includes(state.period)) {
    sel.value = state.period;
  } else {
    state.period = "all";
    sel.value = "all";
  }

  document.getElementById("kpi-income").textContent = fmtCents(s.total_income_cents);
  document.getElementById("kpi-spend").textContent = fmtCents(s.total_spend_cents);
  const savEl = document.getElementById("kpi-savings");
  savEl.textContent = fmtCents(s.net_savings_cents, true);
  savEl.className = "kpi-value " + (s.net_savings_cents >= 0 ? "positive" : "warn");
  document.getElementById("kpi-savings-rate").textContent = `${s.savings_rate_pct.toFixed(1)}% savings rate`;
  const netExt = s.net_external_transfers_cents || 0;
  const extIn = s.external_transfers_in_cents || 0;
  const extOut = s.external_transfers_out_cents || 0;
  const extEl = document.getElementById("kpi-ext-transfers");
  extEl.textContent = fmtCents(netExt, netExt !== 0);
  extEl.className = "kpi-value" + (netExt > 0 ? " positive" : "");
  document.getElementById("kpi-ext-transfers-sub").textContent = (extIn || extOut)
    ? `${fmtCents(extIn, true)} in · -${fmtCents(extOut)} out`
    : "No unpaired transfers";
  document.getElementById("kpi-period-label").textContent = s.selected_period === "all" ? `All (${s.statement_count} statements)` : s.selected_period;
  document.getElementById("kpi-tx-count").textContent = `${s.transaction_count} transactions`;
  document.getElementById("kpi-uncat").textContent = s.uncategorized_count;

  const badgeUncat = document.getElementById("badge-uncat");
  if (s.uncategorized_count > 0) {
    badgeUncat.textContent = s.uncategorized_count;
    badgeUncat.classList.remove("hidden");
  } else {
    badgeUncat.classList.add("hidden");
  }

  renderTrendChart(s.periods || []);
  renderCategories(s.categories || []);
}

function renderTrendChart(periods) {
  const box = document.getElementById("trend-chart");
  if (!periods.length) {
    box.innerHTML = `<div class="muted small" style="padding:40px 0;text-align:center;">No statements ingested yet. Drop PDFs in sync/Inbox/ and click Scan Inbox.</div>`;
    return;
  }
  const W = 620, H = 240, padL = 56, padR = 16, padT = 18, padB = 34;
  const chartW = W - padL - padR;
  const chartH = H - padT - padB;
  const maxVal = Math.max(100, ...periods.flatMap((p) => [p.income_cents, p.net_spend_cents]));
  const slotW = chartW / periods.length;
  const barW = Math.min(28, Math.max(8, slotW * 0.34));

  let grid = "";
  for (let i = 0; i <= 4; i++) {
    const y = padT + chartH - (chartH * i) / 4;
    const val = (maxVal * i) / 4;
    grid += `<line x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}" stroke="#2a3142" stroke-dasharray="3,3" />`;
    grid += `<text x="${padL - 6}" y="${y + 4}" text-anchor="end" fill="#8b95a8" font-size="10">$${Math.round(val / 100).toLocaleString()}</text>`;
  }

  let bars = "";
  periods.forEach((p, idx) => {
    const cx = padL + slotW * idx + slotW / 2;
    const incH = (Math.max(0, p.income_cents) / maxVal) * chartH;
    const spdH = (Math.max(0, p.net_spend_cents) / maxVal) * chartH;
    const selected = state.period === p.period;
    const spendColor = selected ? "#818cf8" : "#6366f1";
    const extLine = (p.external_transfers_in_cents || p.external_transfers_out_cents)
      ? `&#10;Ext Transfers: ${fmtCents(p.net_external_transfers_cents || 0, true)} (+${fmtCents(p.external_transfers_in_cents || 0)} in / -${fmtCents(p.external_transfers_out_cents || 0)} out)`
      : "";
    bars += `<g class="bar-group" data-period="${esc(p.period)}">
      <title>${esc(p.period)}&#10;Income: ${fmtCents(p.income_cents)}&#10;Spend: ${fmtCents(p.net_spend_cents)}&#10;Savings: ${fmtCents(p.net_savings_cents, true)}${extLine}</title>
      <rect x="${cx - barW - 2}" y="${padT + chartH - incH}" width="${barW}" height="${incH}" rx="3" fill="#10b981" opacity="${selected ? 1 : 0.78}" />
      <rect class="spend-bar" x="${cx + 2}" y="${padT + chartH - spdH}" width="${barW}" height="${spdH}" rx="3" fill="${spendColor}" />
      <text x="${cx}" y="${H - 12}" text-anchor="middle" fill="${selected ? "#e6eaf2" : "#8b95a8"}" font-size="10" font-weight="${selected ? "700" : "400"}">${esc(p.period)}</text>
    </g>`;
  });

  const legend = `<g transform="translate(${W - 165}, 4)">
    <rect width="10" height="10" rx="2" fill="#10b981"/><text x="14" y="9" fill="#8b95a8" font-size="10">Income</text>
    <rect x="66" width="10" height="10" rx="2" fill="#6366f1"/><text x="80" y="9" fill="#8b95a8" font-size="10">Net Spend</text>
  </g>`;

  box.innerHTML = `<svg viewBox="0 0 ${W} ${H}">${grid}${bars}${legend}</svg>`;
  box.querySelectorAll(".bar-group").forEach((g) => {
    g.addEventListener("click", () => {
      const p = g.dataset.period;
      state.period = state.period === p ? "all" : p;
      loadSummary();
    });
  });
}

function renderCategories(cats) {
  const box = document.getElementById("category-breakdown");
  if (!cats.length) {
    box.innerHTML = `<div class="muted small">No spending in this period.</div>`;
    return;
  }
  const maxCents = Math.max(1, ...cats.map((c) => Math.max(0, c.net_spend_cents)));
  box.innerHTML = cats.map((c) => {
    const pct = Math.max(0, Math.min(100, (c.net_spend_cents / maxCents) * 100));
    const col = safeColor(c.color);
    return `<div class="cat-row" data-cat="${esc(c.category_id)}">
      <div class="cat-top">
        <span class="cat-name"><span class="cat-dot" style="background:${col}"></span>${esc(c.name)} <span class="muted small">(${c.tx_count})</span></span>
        <span class="num"><strong>${fmtCents(c.net_spend_cents)}</strong> <span class="muted small">${c.share_pct.toFixed(1)}%</span></span>
      </div>
      <div class="cat-bar-bg"><div class="cat-bar-fill" style="width:${pct.toFixed(1)}%;background:${col}"></div></div>
    </div>`;
  }).join("");

  box.querySelectorAll(".cat-row").forEach((row) => {
    row.addEventListener("click", () => {
      state.txFilters.category = row.dataset.cat;
      document.getElementById("tx-cat-filter").value = row.dataset.cat;
      switchTab("transactions");
    });
  });
}

async function loadLabelQueue() {
  const data = await api("/api/transactions?uncategorized=true");
  const list = document.getElementById("label-queue-list");
  document.getElementById("label-queue-count").textContent = `${data.count} uncategorized`;
  if (!data.transactions.length) {
    list.innerHTML = `<div class="muted small" style="padding:18px 0;">All caught up! Every transaction is categorized.</div>`;
    return;
  }
  const catOptions = buildCategoryOptions();
  list.innerHTML = data.transactions.map((tx) => {
    const isCheck = /^CHECK(?:\s*#?\s*\d+)?$/i.test(tx.merchant_key || "");
    return `
    <div class="queue-item" data-id="${esc(tx.id)}" data-amt="${tx.amount_cents}" data-check="${isCheck ? "1" : "0"}">
      <div>
        <div class="queue-meta">
          <span>${esc(tx.date)}</span>
          <span>${esc(tx.account_slug)}</span>
          <strong class="${tx.amount_cents >= 0 ? "positive" : ""}">${fmtCents(tx.amount_cents, true)}</strong>
        </div>
        <div class="queue-desc">${esc(tx.description)}</div>
        <div class="muted small">${isCheck ? `Check key: <code>${esc(tx.merchant_key)}</code> · per-check payee (label individually)` : `Rule key: <code>${esc(tx.merchant_key)}</code>`}</div>
      </div>
      <div class="queue-controls">
        <select class="q-cat">${catOptions}</select>
        ${isCheck ? `
          <button class="btn btn-primary btn-sm q-once">Label Check</button>
        ` : `
          <input class="input q-pattern" type="text" value="${esc(tx.merchant_key)}" title="Pattern saved if clicking Label & Save Rule" style="width:170px;">
          <button class="btn btn-ghost btn-sm q-once">Label Once</button>
          <button class="btn btn-primary btn-sm q-rule">Label &amp; Save Rule</button>
        `}
      </div>
    </div>
  `;
  }).join("");

  list.querySelectorAll(".queue-item").forEach((item) => {
    const txId = item.dataset.id;
    const amt = Number(item.dataset.amt || 0);
    const sel = item.querySelector(".q-cat");
    const pat = item.querySelector(".q-pattern");
    sel.dataset.prev = sel.value;
    sel.addEventListener("change", () => {
      if (sel.value === NEW_CAT_VALUE) {
        const fallback = sel.dataset.prev || (state.categories[0]?.id || "");
        openNewCategoryModal({
          defaultKind: amt > 0 ? "income" : "expense",
          onCreated: (cat) => {
            sel.value = cat.id;
            sel.dataset.prev = cat.id;
            toast(`Created category "${cat.name}"`);
          },
          onCancel: () => { sel.value = fallback; },
        });
        return;
      }
      sel.dataset.prev = sel.value;
    });
    item.querySelector(".q-once").addEventListener("click", async () => {
      if (!sel.value || sel.value === NEW_CAT_VALUE) return;
      await api("/api/label", { method: "POST", body: JSON.stringify({ transaction_id: txId, category_id: sel.value, save_rule: false }) });
      toast("Transaction labeled");
      await Promise.all([loadLabelQueue(), loadSummary()]);
    });
    const ruleBtn = item.querySelector(".q-rule");
    if (ruleBtn) {
      ruleBtn.addEventListener("click", async () => {
        if (!sel.value || sel.value === NEW_CAT_VALUE) return;
        await api("/api/label", { method: "POST", body: JSON.stringify({ transaction_id: txId, category_id: sel.value, save_rule: true, rule_pattern: pat.value }) });
        toast(`Saved rule "${pat.value}" → ${sel.value}`);
        await Promise.all([loadLabelQueue(), loadSummary()]);
      });
    }
  });
}

async function loadTransactions() {
  const q = new URLSearchParams({
    granularity: state.granularity,
    period: state.period,
    category: state.txFilters.category,
    account: state.txFilters.account,
    q: state.txFilters.q,
  });
  const data = await api(`/api/transactions?${q.toString()}`);
  document.getElementById("tx-result-count").textContent = `${data.count} rows (${state.period})`;
  const tbody = document.getElementById("tx-tbody");
  const catOptions = buildCategoryOptions({ includeUncat: true });

  tbody.innerHTML = data.transactions.map((tx) => {
    const isExtTransfer = !tx.transfer_pair_id && catById(tx.category_id)?.kind === "transfer";
    return `
    <tr>
      <td>${esc(tx.date)}</td>
      <td><span class="pill">${esc(tx.account_slug)}</span></td>
      <td>
        <div>${esc(tx.description)}</div>
        ${tx.transfer_pair_id ? `<div class="muted small">Paired transfer (${esc(tx.transfer_pair_id)})</div>` : (isExtTransfer ? `<div class="muted small">External / unpaired transfer</div>` : "")}
      </td>
      <td>
        <select class="tx-inline-cat" data-id="${esc(tx.id)}">${catOptions}</select>
        ${tx.category_source ? `<span class="muted small" style="margin-left:4px;">${esc(tx.category_source)}</span>` : ""}
      </td>
      <td class="num ${tx.amount_cents >= 0 ? "positive" : ""}">${fmtCents(tx.amount_cents, true)}</td>
    </tr>
  `;
  }).join("");

  tbody.querySelectorAll(".tx-inline-cat").forEach((sel, idx) => {
    const tx = data.transactions[idx];
    sel.value = tx.category_id || "";
    sel.dataset.prev = sel.value;
    sel.addEventListener("change", async () => {
      if (sel.value === NEW_CAT_VALUE) {
        const fallback = sel.dataset.prev || "";
        openNewCategoryModal({
          defaultKind: tx.amount_cents > 0 ? "income" : "expense",
          onCreated: async (cat) => {
            sel.value = cat.id;
            sel.dataset.prev = cat.id;
            await api("/api/label", { method: "POST", body: JSON.stringify({ transaction_id: sel.dataset.id, category_id: cat.id, save_rule: false }) });
            toast(`Created "${cat.name}" & labeled transaction`);
            await loadSummary();
          },
          onCancel: () => { sel.value = fallback; },
        });
        return;
      }
      if (!sel.value) {
        sel.value = sel.dataset.prev || "";
        return;
      }
      sel.dataset.prev = sel.value;
      await api("/api/label", { method: "POST", body: JSON.stringify({ transaction_id: sel.dataset.id, category_id: sel.value, save_rule: false }) });
      toast("Category updated");
      await loadSummary();
    });
  });
}

async function loadStatements() {
  const [stmts, rev] = await Promise.all([api("/api/statements"), api("/api/needs-review")]);
  const revCard = document.getElementById("needs-review-card");
  const revList = document.getElementById("needs-review-list");
  if (rev.items.length) {
    revCard.classList.remove("hidden");
    revList.innerHTML = rev.items.map((it) => `
      <div class="review-item">
        <div>
          <strong>${esc(it.filename)}</strong>
          ${it.account_slug ? `<span class="pill">${esc(it.account_slug)}</span>` : ""}
          <div class="small warn">${esc(it.reason)}</div>
        </div>
        <button class="btn btn-ghost btn-sm dismiss-rev" data-sha="${esc(it.sha256)}">Dismiss &amp; Allow Re-Ingest</button>
      </div>
    `).join("");
    revList.querySelectorAll(".dismiss-rev").forEach((btn) => {
      btn.addEventListener("click", async () => {
        await api("/api/needs-review/dismiss", { method: "POST", body: JSON.stringify({ sha256: btn.dataset.sha }) });
        toast("Dismissed review item");
        await Promise.all([loadStatements(), bootstrap()]);
      });
    });
  } else {
    revCard.classList.add("hidden");
  }

  const tbody = document.getElementById("stmt-tbody");
  tbody.innerHTML = stmts.statements.map((st) => `
    <tr>
      <td><strong>${esc(st.statement_month)}</strong></td>
      <td><span class="pill">${esc(st.account_slug)}</span></td>
      <td>${esc(st.closing_date)}</td>
      <td class="num">${st.transactions.length}</td>
      <td class="num">${fmtCents(st.reconciliation.parsed_debits_cents)}</td>
      <td class="num positive">${fmtCents(st.reconciliation.parsed_credits_cents)}</td>
      <td><span class="pill ${st.reconciliation.passed ? "pill-ok" : "pill-warn"}">${esc(st.reconciliation.message)}</span></td>
    </tr>
  `).join("");
}

async function loadRules() {
  const data = await api("/api/rules");
  const tbody = document.getElementById("rules-tbody");
  tbody.innerHTML = (data.rules || []).map((r) => {
    const cat = catById(r.category_id);
    const dirBadge = r.direction === "inflow"
      ? ` <span class="pill" title="Matches inflows (+)">inflow +</span>`
      : (r.direction === "outflow" ? ` <span class="pill" title="Matches outflows (-)">outflow −</span>` : "");
    return `<tr>
      <td><code>${esc(r.pattern)}</code>${dirBadge}</td>
      <td>${esc(cat ? cat.name : r.category_id)}</td>
      <td class="muted">${esc(r.source || "user")}</td>
      <td class="num"><button class="btn btn-danger btn-sm del-rule" data-id="${esc(r.id)}">Delete</button></td>
    </tr>`;
  }).join("");
  tbody.querySelectorAll(".del-rule").forEach((btn) => {
    btn.addEventListener("click", async () => {
      await api(`/api/rules/${encodeURIComponent(btn.dataset.id)}`, { method: "DELETE" });
      toast("Rule deleted");
      await Promise.all([loadRules(), loadSummary()]);
    });
  });
}

// Wire up UI events
document.querySelectorAll("#nav-tabs .tab").forEach((btn) => {
  btn.addEventListener("click", () => switchTab(btn.dataset.tab));
});
document.querySelectorAll("#granularity-picker .seg").forEach((btn) => {
  btn.addEventListener("click", () => {
    document.querySelectorAll("#granularity-picker .seg").forEach((b) => b.classList.remove("active"));
    btn.classList.add("active");
    state.granularity = btn.dataset.g;
    state.period = "all";
    loadSummary();
  });
});
document.getElementById("period-select").addEventListener("change", (e) => {
  state.period = e.target.value;
  loadSummary();
});
document.getElementById("kpi-uncat-card").addEventListener("click", () => switchTab("label"));
document.getElementById("kpi-ext-transfers-card").addEventListener("click", () => {
  const xferCat = state.categories.find((c) => c.kind === "transfer")?.id || "transfer";
  state.txFilters.category = xferCat;
  document.getElementById("tx-cat-filter").value = xferCat;
  switchTab("transactions");
});

document.getElementById("tx-search").addEventListener("input", (e) => { state.txFilters.q = e.target.value; loadTransactions(); });
document.getElementById("tx-cat-filter").addEventListener("change", (e) => { state.txFilters.category = e.target.value; loadTransactions(); });
document.getElementById("tx-acct-filter").addEventListener("change", (e) => { state.txFilters.account = e.target.value; loadTransactions(); });
document.getElementById("tx-clear-filters").addEventListener("click", () => {
  state.txFilters = { category: "all", account: "all", q: "" };
  document.getElementById("tx-search").value = "";
  document.getElementById("tx-cat-filter").value = "all";
  document.getElementById("tx-acct-filter").value = "all";
  loadTransactions();
});

document.getElementById("rule-category").addEventListener("change", (e) => {
  const sel = e.target;
  if (sel.value === NEW_CAT_VALUE) {
    const fallback = sel.dataset.prev || (state.categories[0]?.id || "");
    openNewCategoryModal({
      defaultKind: "expense",
      onCreated: (cat) => {
        sel.value = cat.id;
        sel.dataset.prev = cat.id;
        toast(`Created category "${cat.name}"`);
      },
      onCancel: () => { sel.value = fallback; },
    });
    return;
  }
  sel.dataset.prev = sel.value;
});

document.getElementById("btn-new-category").addEventListener("click", () => {
  openNewCategoryModal({
    defaultKind: "expense",
    onCreated: (cat) => toast(`Created category "${cat.name}"`),
  });
});

document.getElementById("cat-modal-cancel").addEventListener("click", () => closeNewCategoryModal(true));
document.getElementById("category-modal").addEventListener("click", (e) => {
  if (e.target.id === "category-modal") closeNewCategoryModal(true);
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") closeNewCategoryModal(true);
});

document.getElementById("category-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const name = document.getElementById("cat-name-input").value.trim();
  const kind = document.getElementById("cat-kind-input").value;
  const color = document.getElementById("cat-color-input").value;
  const errEl = document.getElementById("cat-form-error");
  errEl.classList.add("hidden");
  if (!name) return;
  try {
    const res = await api("/api/categories", {
      method: "POST",
      body: JSON.stringify({ name, kind, color }),
    });
    state.categories.push(res.category);
    refreshAllCategorySelects();
    const cb = catModalCallbacks;
    closeNewCategoryModal(false);
    if (cb?.onCreated) {
      await cb.onCreated(res.category);
    }
  } catch (err) {
    errEl.textContent = err.message;
    errEl.classList.remove("hidden");
  }
});

document.getElementById("rule-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const pattern = document.getElementById("rule-pattern").value.trim();
  const category_id = document.getElementById("rule-category").value;
  if (!pattern || !category_id || category_id === NEW_CAT_VALUE) return;
  await api("/api/rules", { method: "POST", body: JSON.stringify({ pattern, category_id }) });
  document.getElementById("rule-pattern").value = "";
  toast("Rule added");
  await Promise.all([loadRules(), loadSummary()]);
});

document.getElementById("btn-scan").addEventListener("click", async () => {
  try {
    const res = await api("/api/scan", { method: "POST" });
    toast(`Scan done: ${res.ingested} ingested, ${res.needs_review} needs review, ${res.skipped} skipped`);
    await bootstrap();
  } catch (e) { toast(`Scan failed: ${e.message}`); }
});

document.getElementById("btn-check-update").addEventListener("click", async () => {
  try {
    const st = await api("/api/update/check", { method: "POST" });
    renderUpdateBanner(st);
    toast(st.update_available ? `Update available: ${st.latest_version}` : (st.configured ? `Up to date (${st.current_version})` : "GitHub repo not configured yet"));
  } catch (e) { toast(`Update check failed: ${e.message}`); }
});

document.getElementById("btn-trigger-update").addEventListener("click", () => {
  document.getElementById("modal-target-ver").textContent = state.updateStatus?.latest_version || "";
  document.getElementById("update-modal").classList.remove("hidden");
});
document.getElementById("modal-cancel").addEventListener("click", () => document.getElementById("update-modal").classList.add("hidden"));
document.getElementById("modal-confirm").addEventListener("click", async () => {
  document.getElementById("update-modal").classList.add("hidden");
  const prevVersion = state.version;
  const targetVersion = state.updateStatus?.latest_version || "";
  try {
    clearDismissedUpdateOp();
    const res = await api("/api/update/trigger", { method: "POST", body: JSON.stringify({ version: targetVersion }) });
    renderUpdateBanner(res.status);
    startUpdatePolling(prevVersion, targetVersion);
    toast(`Updating to ${targetVersion || "latest"}…`);
  } catch (e) { toast(`Update failed: ${e.message}`); }
});

document.getElementById("btn-reload-ui").addEventListener("click", () => location.reload());
document.getElementById("btn-dismiss-update").addEventListener("click", () => {
  dismissUpdateOp(state.updateStatus?.last_op_at || "");
  state.justUpdated = false;
  renderUpdateBanner(state.updateStatus);
});

document.getElementById("login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const pw = document.getElementById("login-password").value;
  const errEl = document.getElementById("login-error");
  errEl.classList.add("hidden");
  try {
    await api("/api/auth/login", { method: "POST", body: JSON.stringify({ password: pw }) });
    document.getElementById("login-password").value = "";
    await bootstrap();
  } catch (err) {
    errEl.textContent = err.message;
    errEl.classList.remove("hidden");
  }
});

document.getElementById("btn-logout").addEventListener("click", async () => {
  await api("/api/auth/logout", { method: "POST" });
  location.reload();
});

bootstrap().catch((e) => toast(`Init error: ${e.message}`));
