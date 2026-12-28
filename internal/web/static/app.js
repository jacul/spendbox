const TABS = ["overview", "label", "transactions", "statements", "rules"];
const NO_FILTERS = { category: "all", account: "all", q: "" };
const TX_PAGE_SIZE = 100;

const state = {
  csrfToken: "",
  version: "",
  accounts: [],
  categories: [],
  tab: "overview",
  granularity: "monthly",
  period: "all",
  summary: null,
  updateStatus: null,
  updatePollTimer: null,
  updatePollTarget: "",
  updatePollPrevVer: "",
  updatePollStartedAt: 0,
  justUpdated: false,
  txFilters: { ...NO_FILTERS },
  txSort: "newest",
  txRows: [],
  txShown: TX_PAGE_SIZE,
  queueGroups: [],
  queueDrafts: new Map(), // merchant key -> choices that are not saved yet
  rules: [],
};

const $ = (id) => document.getElementById(id);

const DISMISSED_UPDATE_KEY = "spendbox_dismissed_update_at";
const NEW_CAT_VALUE = "__new__";
const AUTO_CAT_VALUE = "__auto__";
const CAT_PALETTE = [
  "#3b82f6", "#a855f7", "#14b8a6", "#f43f5e", "#eab308", "#06b6d4",
  "#ec4899", "#84cc16", "#f97316", "#6366f1", "#10b981", "#64748b",
];
let catModalCallback = null;

/* ---------- Formatting ---------- */

function safeColor(c) {
  return /^#[0-9a-fA-F]{6}$/.test(c || "") ? c : "#6366f1";
}

function esc(str) {
  return String(str ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function fmtCents(cents, showPlus = false) {
  const formatted = "$" + (Math.abs(cents) / 100).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  if (cents < 0) return "-" + formatted;
  if (showPlus && cents > 0) return "+" + formatted;
  return formatted;
}

function plural(n, one, many = one + "s") {
  return `${n.toLocaleString("en-US")} ${n === 1 ? one : many}`;
}

const dayFormat = new Intl.DateTimeFormat("en-US", { month: "short", day: "numeric", year: "numeric" });
const monthFormat = new Intl.DateTimeFormat("en-US", { month: "short", year: "numeric" });

// Dates come as YYYY-MM-DD without a time zone, so build them as local dates.
function fmtDate(iso) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(iso || "");
  return m ? dayFormat.format(new Date(+m[1], +m[2] - 1, +m[3])) : iso || "";
}

// "2026-11" -> "Nov 2026", "2026-Q4" -> "Q4 2026", "2026" -> "2026"
function fmtPeriod(p) {
  if (p === "all") return "All periods";
  const month = /^(\d{4})-(\d{2})$/.exec(p);
  if (month) return monthFormat.format(new Date(+month[1], +month[2] - 1, 1));
  const quarter = /^(\d{4})-(Q\d)$/.exec(p);
  return quarter ? `${quarter[2]} ${quarter[1]}` : p;
}

// Finds the wider period that contains p, for example Nov 2026 -> Q4 2026. Returns "all" if there is none.
function widenPeriod(p, granularity) {
  const m = /^(\d{4})-(?:(\d{2})|(Q\d))$/.exec(p);
  if (!m) return "all";
  if (granularity === "yearly") return m[1];
  if (granularity === "quarterly") return m[3] ? p : `${m[1]}-Q${Math.ceil(+m[2] / 3)}`;
  return m[2] ? p : "all";
}

function catById(id) {
  return state.categories.find((c) => c.id === id);
}

function catName(id) {
  return catById(id)?.name || id;
}

function acctName(slug) {
  return state.accounts.find((a) => a.slug === slug)?.name || slug;
}

function isCheck(merchantKey) {
  return /^CHECK(?:\s*#?\s*\d+)?$/i.test(merchantKey || "");
}

/* ---------- Server calls and messages ---------- */

class SignInNeeded extends Error {}

async function api(path, opts = {}) {
  const headers = Object.assign({ "Content-Type": "application/json" }, opts.headers || {});
  if (opts.method && opts.method !== "GET") {
    headers["X-SpendBox-CSRF"] = state.csrfToken;
  }
  let resp;
  try {
    resp = await fetch(path, { ...opts, headers });
  } catch {
    throw new Error("SpendBox does not respond. Make sure that the server runs, then try again.");
  }
  const data = await resp.json().catch(() => ({}));
  if (resp.status === 401 && path !== "/api/auth/login") {
    showLogin();
    throw new SignInNeeded("Sign in to continue.");
  }
  if (!resp.ok) {
    const wait = data.retry_after ? ` (${data.retry_after})` : "";
    throw new Error((data.error || `HTTP ${resp.status}`) + wait);
  }
  return data;
}

const send = (method, path, body) => api(path, { method, body: body ? JSON.stringify(body) : undefined });

// Returns null when a newer request with the same key started, so that old results never replace new ones.
const latest = {};
async function fetchLatest(key, path) {
  const id = (latest[key] = (latest[key] || 0) + 1);
  const data = await api(path);
  return latest[key] === id ? data : null;
}

let toastTimer = null;

function hideToast() {
  clearTimeout(toastTimer);
  $("toast-region").replaceChildren();
}

function toast(msg, { actions = [], error = false } = {}) {
  hideToast();
  const box = document.createElement("div");
  box.className = "toast" + (error ? " toast-error" : "");
  if (error) box.setAttribute("role", "alert");
  const text = document.createElement("span");
  text.textContent = msg;
  box.append(text);
  for (const a of actions) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "toast-action";
    b.textContent = a.label;
    b.addEventListener("click", () => { hideToast(); attempt(a.run); });
    box.append(b);
  }
  const close = document.createElement("button");
  close.type = "button";
  close.className = "toast-close";
  close.setAttribute("aria-label", "Close message");
  close.textContent = "×";
  close.addEventListener("click", hideToast);
  box.append(close);

  // The message stays while the pointer or the keyboard focus is on it.
  const ms = actions.length || error ? 10000 : 4000;
  const start = () => { clearTimeout(toastTimer); toastTimer = setTimeout(hideToast, ms); };
  const stop = () => clearTimeout(toastTimer);
  box.addEventListener("pointerenter", stop);
  box.addEventListener("pointerleave", start);
  box.addEventListener("focusin", stop);
  box.addEventListener("focusout", start);
  $("toast-region").append(box);
  start();
}

// Runs an action and shows a message if it fails. Returns true on success.
async function attempt(fn, btn = null) {
  if (btn) btn.disabled = true;
  try {
    await fn();
    return true;
  } catch (e) {
    if (!(e instanceof SignInNeeded)) toast(e.message, { error: true });
    return false;
  } finally {
    if (btn) btn.disabled = false;
  }
}

function undoAction(token) {
  return {
    label: "Undo",
    run: async () => {
      await send("POST", "/api/undo", { token });
      await refresh();
      toast("Change undone");
    },
  };
}

/* ---------- Address bar and navigation ---------- */

// The address holds the view, so that reload, bookmarks, and the Back button work.
function viewUrl(tab = state.tab) {
  const p = new URLSearchParams();
  if (tab === "overview" || tab === "transactions") {
    if (state.granularity !== "monthly") p.set("by", state.granularity);
    if (state.period !== "all") p.set("period", state.period);
  }
  if (tab === "transactions") {
    if (state.txFilters.category !== "all") p.set("category", state.txFilters.category);
    if (state.txFilters.account !== "all") p.set("account", state.txFilters.account);
    if (state.txFilters.q) p.set("q", state.txFilters.q);
    if (state.txSort !== "newest") p.set("sort", state.txSort);
  }
  const query = p.toString();
  return `#${tab}${query ? "?" + query : ""}`;
}

function readUrl() {
  const [tab, query = ""] = location.hash.slice(1).split("?");
  const p = new URLSearchParams(query);
  state.tab = TABS.includes(tab) ? tab : "overview";
  if (state.tab === "overview" || state.tab === "transactions") {
    const by = p.get("by");
    state.granularity = ["quarterly", "yearly"].includes(by) ? by : "monthly";
    state.period = p.get("period") || "all";
  }
  if (state.tab === "transactions") {
    state.txFilters = { category: p.get("category") || "all", account: p.get("account") || "all", q: p.get("q") || "" };
    const sort = p.get("sort");
    state.txSort = sort in TX_SORTS ? sort : "newest";
    state.txShown = TX_PAGE_SIZE;
  }
}

function writeUrl({ replace = false } = {}) {
  const url = viewUrl();
  if (location.hash !== url) history[replace ? "replaceState" : "pushState"](null, "", url);
}

function go(changes = {}, opts = {}) {
  const tabChanged = changes.tab && changes.tab !== state.tab;
  Object.assign(state, changes);
  state.txShown = TX_PAGE_SIZE;
  writeUrl(opts);
  if (tabChanged) window.scrollTo(0, 0);
  return attempt(render);
}

const TAB_LOADERS = {
  label: () => loadLabelQueue(),
  transactions: () => loadTransactions(),
  statements: () => loadStatements(),
  rules: () => loadRules(),
};

async function render() {
  document.querySelectorAll("#nav-tabs .tab").forEach((a) => {
    if (a.dataset.tab === state.tab) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  });
  // On a phone, the tab row scrolls. Keep the open tab visible.
  const nav = $("nav-tabs");
  const current = nav.querySelector("[aria-current]");
  nav.scrollLeft = current.offsetLeft - nav.offsetLeft - (nav.clientWidth - current.offsetWidth) / 2;
  document.querySelectorAll(".tab-panel").forEach((p) => p.classList.toggle("active", p.id === `tab-${state.tab}`));
  await refresh();
}

// Loads the counts and the open tab again. The summary comes first, because it corrects a period without data.
async function refresh() {
  await loadSummary();
  syncControls();
  await TAB_LOADERS[state.tab]?.();
}

// Puts the current state into the filters and the tab links.
function syncControls() {
  document.querySelectorAll("#nav-tabs .tab").forEach((a) => { a.href = viewUrl(a.dataset.tab); });
  document.querySelectorAll("#granularity-picker .seg").forEach((b) => {
    b.classList.toggle("active", b.dataset.g === state.granularity);
    b.setAttribute("aria-pressed", String(b.dataset.g === state.granularity));
  });

  const periods = state.summary?.available_periods || []; // newest first
  document.querySelectorAll(".period-select").forEach((sel) => {
    sel.innerHTML = `<option value="all">All periods</option>` +
      periods.map((p) => `<option value="${esc(p)}">${esc(fmtPeriod(p))}</option>`).join("");
    sel.value = state.period;
  });
  const i = periods.indexOf(state.period);
  $("period-prev").disabled = !periods.length || i === periods.length - 1;
  $("period-next").disabled = i <= 0;

  const f = state.txFilters;
  $("tx-cat-filter").innerHTML = `<option value="all">All categories</option><option value="uncategorized">Uncategorized</option>` +
    state.categories.map((c) => `<option value="${esc(c.id)}">${esc(c.name)}</option>`).join("");
  $("tx-acct-filter").innerHTML = `<option value="all">All accounts</option>` +
    state.accounts.map((a) => `<option value="${esc(a.slug)}">${esc(a.name)}</option>`).join("");
  $("tx-cat-filter").value = f.category;
  $("tx-acct-filter").value = f.account;
  $("tx-sort").value = state.txSort;
  if ($("tx-search").value.trim() !== f.q) $("tx-search").value = f.q;
  const filtered = f.category !== "all" || f.account !== "all" || f.q || state.period !== "all";
  $("tx-clear-filters").classList.toggle("hidden", !filtered);
}

/* ---------- Category menus ---------- */

const KIND_LABELS = [["expense", "Expenses"], ["income", "Income"], ["transfer", "Transfers"]];

// data-placeholder adds an empty first option. data-auto adds "Remove my label".
function fillCategorySelect(sel, value = sel.value) {
  const groups = KIND_LABELS.map(([kind, label]) => {
    const cats = state.categories.filter((c) => c.kind === kind);
    return cats.length
      ? `<optgroup label="${label}">${cats.map((c) => `<option value="${esc(c.id)}">${esc(c.name)}</option>`).join("")}</optgroup>`
      : "";
  }).join("");
  sel.innerHTML = (sel.dataset.placeholder ? `<option value="">${esc(sel.dataset.placeholder)}</option>` : "") + groups +
    `<option value="${NEW_CAT_VALUE}">+ New category…</option>` +
    (sel.dataset.auto ? `<option value="${AUTO_CAT_VALUE}">Remove my label</option>` : "");
  sel.value = catById(value) ? value : "";
  sel.dataset.prev = sel.value;
}

// Calls onPick(newId, earlierId) after a choice, also when the user makes a new category for it.
function bindCategorySelect(sel, { kind = "expense", onPick = null } = {}) {
  sel.addEventListener("change", () => {
    const prev = sel.dataset.prev || "";
    if (sel.value === NEW_CAT_VALUE) {
      sel.value = prev;
      openNewCategoryModal({
        defaultKind: kind,
        onCreated: (cat) => {
          sel.value = cat.id;
          sel.dataset.prev = cat.id;
          onPick?.(cat.id, prev);
        },
      });
      return;
    }
    sel.dataset.prev = sel.value;
    onPick?.(sel.value, prev);
  });
}

function openNewCategoryModal({ defaultKind = "expense", onCreated = null } = {}) {
  catModalCallback = onCreated;
  $("cat-name-input").value = "";
  $("cat-kind-input").value = defaultKind;
  const used = new Set(state.categories.map((c) => (c.color || "").toLowerCase()));
  $("cat-color-input").value = CAT_PALETTE.find((c) => !used.has(c)) || CAT_PALETTE[state.categories.length % CAT_PALETTE.length];
  $("cat-form-error").classList.add("hidden");
  $("category-modal").showModal();
  $("cat-name-input").focus();
}

/* ---------- Update and sync banners ---------- */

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

/* ---------- Start and sign-in ---------- */

let loginNeeded = false;

function showLogin() {
  loginNeeded = true;
  const dlg = $("login-modal");
  if (dlg.open) return;
  document.querySelectorAll("dialog[open]").forEach((d) => d.close());
  dlg.showModal();
  $("login-password").focus();
}

async function bootstrap() {
  const auth = await api("/api/auth/status");
  if (auth.auth_enabled && !auth.authenticated) {
    showLogin();
    return;
  }
  const data = await api("/api/bootstrap");
  state.csrfToken = data.csrf_token;
  state.version = data.version;
  state.accounts = data.accounts || [];
  state.categories = data.categories || [];
  $("version-tag").textContent = data.version;
  $("btn-logout").classList.toggle("hidden", !data.auth_enabled);
  setBadge("badge-review", data.needs_review);

  fillCategorySelect($("rule-category"));
  renderUpdateBanner(data.update);
  renderSyncBanner(data.sync_status);
  await render();
}

function setBadge(id, n) {
  $(id).textContent = n;
  $(id).classList.toggle("hidden", !n);
}

/* ---------- Overview ---------- */

async function loadSummary() {
  const q = new URLSearchParams({ granularity: state.granularity, period: state.period });
  const s = await fetchLatest("summary", `/api/summary?${q}`);
  if (!s) return;
  if (state.period !== "all" && !(s.available_periods || []).includes(state.period)) {
    state.period = "all";
    writeUrl({ replace: true });
    return loadSummary();
  }
  state.summary = s;

  $("kpi-income").textContent = fmtCents(s.total_income_cents);
  $("kpi-spend").textContent = fmtCents(s.total_spend_cents);
  $("kpi-savings").textContent = fmtCents(s.net_savings_cents, true);
  $("kpi-savings").className = "kpi-value " + (s.net_savings_cents >= 0 ? "positive" : "warn");
  $("kpi-savings-rate").textContent = s.total_income_cents > 0 ? `${s.savings_rate_pct.toFixed(1)}% of income` : "No income in this period";

  const netExt = s.net_external_transfers_cents || 0;
  const extIn = s.external_transfers_in_cents || 0;
  const extOut = s.external_transfers_out_cents || 0;
  $("kpi-ext-transfers").textContent = fmtCents(netExt, true);
  $("kpi-ext-transfers").className = "kpi-value" + (netExt > 0 ? " positive" : "");
  $("kpi-ext-transfers-sub").textContent = extIn || extOut
    ? `${fmtCents(extIn)} in · ${fmtCents(extOut)} out`
    : "No unpaired transfers";

  const all = state.period === "all";
  $("kpi-period-label").textContent = all ? `All periods · ${plural(s.statement_count, "statement")}` : fmtPeriod(state.period);
  $("kpi-tx-count").textContent = plural(s.transaction_count, "transaction");
  $("cat-period").textContent = fmtPeriod(state.period);

  // The badge counts all periods, because the Label Queue shows all periods.
  const totalUncat = (s.periods || []).reduce((n, p) => n + p.uncategorized_count, 0);
  setBadge("badge-uncat", totalUncat);
  $("kpi-uncat").textContent = s.uncategorized_count.toLocaleString("en-US");
  $("kpi-uncat").className = "kpi-value" + (s.uncategorized_count ? " warn" : "");
  $("kpi-uncat-sub").textContent = !totalUncat ? "All transactions have a category"
    : all ? "Open the Label Queue" : `${totalUncat.toLocaleString("en-US")} in all periods`;

  if (state.tab === "overview") {
    renderTrendChart(s.periods || []);
    renderCategories(s.categories || []);
  }
}

// Rounds the axis step up to 1, 2, 2.5, or 5 times a power of ten.
function niceStep(raw) {
  const pow = 10 ** Math.floor(Math.log10(raw));
  return [1, 2, 2.5, 5, 10].find((m) => m * pow >= raw) * pow;
}

// Splits a period into its axis label, its year, and its position in the year (0 = January or Q1).
function axisLabel(p) {
  const m = /^(\d{4})-(?:(\d{2})|(Q(\d)))$/.exec(p);
  if (!m) return { text: p, year: "", pos: Number(p) || 0 };
  if (m[3]) return { text: m[3], year: m[1], pos: +m[4] - 1 };
  return { text: monthFormat.format(new Date(+m[1], +m[2] - 1, 1)).split(" ")[0], year: m[1], pos: +m[2] - 1 };
}

// One bar for each period shows spending, and a short line shows income.
// With this form, two or three years stay readable, because each period has only one bar.
function renderTrendChart(periods) {
  const box = $("trend-chart");
  if (!periods.length) {
    box.innerHTML = `<div class="empty">No statements yet. Put PDF statements in the sync/Inbox folder, then select <strong>Scan Inbox</strong>.</div>`;
    return;
  }
  const H = 260, padL = 52, padR = 20, padT = 10, padB = 40, minSlot = 9;
  const W = Math.max(box.clientWidth, padL + padR + periods.length * minSlot);
  const chartW = W - padL - padR;
  const chartH = H - padT - padB;
  const top = Math.max(100, ...periods.flatMap((p) => [p.income_cents, p.net_spend_cents])) / 100;
  const step = niceStep(top / 3);
  const ticks = [];
  for (let v = 0; ; v += step) {
    ticks.push(v);
    if (v >= top) break;
  }
  const maxVal = ticks[ticks.length - 1] * 100;
  const y = (cents) => padT + chartH * (1 - Math.max(0, cents) / maxVal);
  const slotW = chartW / periods.length;
  const barW = Math.min(24, slotW * 0.55);
  const lineW = Math.min(slotW - 2, barW + 14);

  const grid = ticks.map((v) => `<line x1="${padL}" x2="${W - padR}" y1="${y(v * 100)}" y2="${y(v * 100)}" class="grid-line" />
    <text x="${padL - 8}" y="${y(v * 100) + 4}" text-anchor="end">$${v && maxVal >= 1000000 ? (v / 1000).toLocaleString("en-US") + "k" : v.toLocaleString("en-US")}</text>`).join("");

  // Label regular positions in the year (for example Jan, Apr, Jul, Oct), and only as many as fit.
  const labels = periods.map((p) => axisLabel(p.period));
  const every = { monthly: [1, 2, 3, 6, 12], quarterly: [1, 2, 4], yearly: [1, 2, 5, 10] }[state.granularity]
    .find((n, i, all) => n * slotW >= 50 || i === all.length - 1);
  const selected = periods.findIndex((p) => p.period === state.period);
  const anchor = selected >= 0 ? selected : periods.length - 1; // The Tab key stops here.
  const labeled = labels.map((l, i) => i === selected ||
    (l.pos % every === 0 && (selected < 0 || Math.abs(i - selected) * slotW >= 44)));
  const firstLabeled = labeled.indexOf(true);
  const axisText = (i, cx) => {
    if (!labeled[i]) return "";
    const { text, year, pos } = labels[i];
    const attrs = `x="${cx}" text-anchor="middle"${i === selected ? ` class="selected"` : ""}`;
    const showYear = year && (pos === 0 || i === firstLabeled || i === selected);
    return `<text ${attrs} y="${H - 22}">${esc(text)}</text>` + (showYear ? `<text ${attrs} y="${H - 7}">${esc(year)}</text>` : "");
  };
  const bar = (x, cents, cls) => {
    const h = padT + chartH - y(cents);
    const r = Math.min(4, barW / 2, h);
    return h > 0 ? `<path class="${cls}" d="M${x},${padT + chartH}v${-(h - r)}q0,${-r} ${r},${-r}h${barW - 2 * r}q${r},0 ${r},${r}v${h - r}z" />` : "";
  };
  const groups = periods.map((p, i) => {
    const cx = padL + slotW * (i + 0.5);
    const label = `${fmtPeriod(p.period)}: income ${fmtCents(p.income_cents)}, net spending ${fmtCents(p.net_spend_cents)}, net savings ${fmtCents(p.net_savings_cents)}`;
    const dim = selected >= 0 && selected !== i ? " dim" : "";
    return `<g class="bar-group${dim}" data-i="${i}" role="button" tabindex="${i === anchor ? 0 : -1}" aria-pressed="${i === selected}" aria-label="${esc(label)}">
      <rect class="hit" x="${cx - slotW / 2}" y="${padT}" width="${slotW}" height="${chartH + padB}" rx="4" />
      ${bar(cx - barW / 2, p.net_spend_cents, "bar-spend")}
      ${p.income_cents > 0 ? `<rect class="income-line" x="${cx - lineW / 2}" y="${y(p.income_cents) - 1.5}" width="${lineW}" height="3" rx="1.5" />` : ""}
      ${axisText(i, cx)}
    </g>`;
  }).join("");

  const hadFocus = box.contains(document.activeElement);
  box.innerHTML = `<div class="chart-scroll"><svg width="${W}" height="${H}" role="group" aria-label="Income and net spending by period">${grid}${groups}</svg></div><div class="chart-tip hidden"></div>`;
  const scroll = box.firstElementChild;
  scroll.scrollLeft = padL + slotW * (anchor + 1) - scroll.clientWidth + padR;

  const nodes = [...box.querySelectorAll(".bar-group")];
  const tip = box.querySelector(".chart-tip");
  const showTip = (i) => {
    const p = periods[i];
    const row = (name, value, cls = "") => {
      const div = document.createElement("div");
      const label = document.createElement("span");
      label.textContent = name;
      if (cls) label.className = "tip-key " + cls;
      const strong = document.createElement("strong");
      strong.textContent = value;
      div.append(label, strong);
      return div;
    };
    const title = document.createElement("div");
    title.className = "tip-title";
    title.textContent = fmtPeriod(p.period);
    const rows = [
      row("Income", fmtCents(p.income_cents), "key-income"),
      row("Net spending", fmtCents(p.net_spend_cents), "key-spend"),
      row("Net savings", fmtCents(p.net_savings_cents, true)),
    ];
    if (p.external_transfers_in_cents || p.external_transfers_out_cents) {
      rows.push(row("External transfers", fmtCents(p.net_external_transfers_cents, true)));
    }
    tip.replaceChildren(title, ...rows);
    tip.classList.remove("hidden");
    const cx = padL + slotW * (i + 0.5) - scroll.scrollLeft;
    const right = cx + slotW / 2 + 8;
    const left = right + tip.offsetWidth <= box.clientWidth ? right : cx - slotW / 2 - 8 - tip.offsetWidth;
    tip.style.left = `${Math.max(0, Math.min(left, box.clientWidth - tip.offsetWidth))}px`;
  };
  const hideTip = () => tip.classList.add("hidden");
  const pick = (i) => go({ period: state.period === periods[i].period ? "all" : periods[i].period });
  nodes.forEach((g, i) => {
    g.addEventListener("click", () => pick(i));
    g.addEventListener("pointerenter", () => showTip(i));
    g.addEventListener("pointerleave", hideTip);
    g.addEventListener("focus", () => showTip(i));
    g.addEventListener("blur", hideTip);
    g.addEventListener("keydown", (e) => {
      const to = { ArrowLeft: i - 1, ArrowRight: i + 1, Home: 0, End: nodes.length - 1 }[e.key];
      if (nodes[to]) {
        e.preventDefault();
        g.tabIndex = -1;
        nodes[to].tabIndex = 0;
        nodes[to].focus();
      } else if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        pick(i);
      }
    });
  });
  if (hadFocus) nodes[anchor].focus({ preventScroll: true });
}

function renderCategories(cats) {
  const box = $("category-breakdown");
  if (!cats.length) {
    box.innerHTML = `<div class="empty">No spending in this period.</div>`;
    return;
  }
  const maxCents = Math.max(1, ...cats.map((c) => c.net_spend_cents));
  box.innerHTML = cats.map((c) => {
    const pct = Math.max(0, (c.net_spend_cents / maxCents) * 100);
    const col = safeColor(c.color);
    return `<button type="button" class="cat-row" data-cat="${esc(c.category_id)}">
      <span class="cat-top">
        <span class="cat-name"><span class="cat-dot" style="background:${col}"></span>${esc(c.name)} <span class="muted small">${plural(c.tx_count, "transaction")}</span></span>
        <span class="num"><strong>${fmtCents(c.net_spend_cents)}</strong> <span class="muted small">${c.share_pct.toFixed(1)}%</span></span>
      </span>
      <span class="cat-bar-bg"><span class="cat-bar-fill" style="width:${pct.toFixed(1)}%;background:${col}"></span></span>
    </button>`;
  }).join("");
  box.querySelectorAll(".cat-row").forEach((row) => {
    row.addEventListener("click", () => go({ tab: "transactions", txFilters: { ...NO_FILTERS, category: row.dataset.cat } }));
  });
}

/* ---------- Label queue ---------- */

function groupByMerchant(txs) {
  const groups = new Map();
  for (const tx of txs) { // newest first
    const key = tx.merchant_key || tx.description;
    if (!groups.has(key)) groups.set(key, { key, txs: [], total: 0 });
    const g = groups.get(key);
    g.txs.push(tx);
    g.total += tx.amount_cents;
  }
  return [...groups.values()];
}

const QUEUE_SORTS = {
  amount: (a, b) => Math.abs(b.total) - Math.abs(a.total),
  count: (a, b) => b.txs.length - a.txs.length || Math.abs(b.total) - Math.abs(a.total),
  date: (a, b) => b.txs[0].date.localeCompare(a.txs[0].date),
};

async function loadLabelQueue() {
  const data = await fetchLatest("queue", "/api/transactions?uncategorized=true");
  if (!data) return;
  state.queueGroups = groupByMerchant(data.transactions);
  renderLabelQueue();
}

function draftFor(key) {
  if (!state.queueDrafts.has(key)) state.queueDrafts.set(key, { cat: "", pattern: key, open: false });
  return state.queueDrafts.get(key);
}

function renderLabelQueue() {
  const groups = state.queueGroups.sort(QUEUE_SORTS[$("queue-sort").value]);
  const count = groups.reduce((n, g) => n + g.txs.length, 0);
  $("label-queue-count").textContent = groups.length
    ? `${plural(count, "transaction")} from ${plural(groups.length, "merchant")}`
    : "0 uncategorized";
  const list = $("label-queue-list");
  if (!groups.length) {
    list.innerHTML = `<div class="empty">All transactions have a category.</div>`;
    return;
  }

  list.innerHTML = groups.map((g, i) => {
    const n = g.txs.length;
    const first = g.txs[0];
    const dates = n === 1 || g.txs[n - 1].date === first.date ? fmtDate(first.date) : `${fmtDate(g.txs[n - 1].date)} – ${fmtDate(first.date)}`;
    const accounts = [...new Set(g.txs.map((tx) => acctName(tx.account_slug)))].join(", ");
    const check = isCheck(g.key);
    return `<div class="queue-item" data-i="${i}" role="group" aria-label="${esc(g.key)}">
      <div class="queue-info">
        <div class="queue-desc">${esc(n === 1 ? first.description : g.key)}</div>
        <div class="queue-meta">
          <strong class="${g.total >= 0 ? "positive" : ""}">${fmtCents(g.total, true)}</strong>
          ${n > 1 ? `<span>${plural(n, "transaction")}</span>` : ""}<span>${esc(dates)}</span><span>${esc(accounts)}</span>
        </div>
      </div>
      <div class="queue-controls">
        <select class="cat-select q-cat" data-placeholder="Choose a category…" aria-label="Category for ${esc(g.key)}"></select>
        ${check ? "" : `<button class="btn btn-primary btn-sm q-rule" disabled>Label &amp; save rule</button>`}
        <button class="btn ${check ? "btn-primary" : "btn-ghost"} btn-sm q-once" disabled>${n > 1 ? `Label only these ${n}` : "Label once"}</button>
      </div>
      ${check ? `<div class="queue-extra muted small">Each check can have a different payee, so SpendBox does not save a rule for it.</div>`
        : `<label class="queue-extra muted small">Rule: description contains <input class="input q-pattern" type="text" autocomplete="off"></label>`}
      ${n > 1 ? `<details class="queue-extra"><summary class="small">Label the ${n} transactions one at a time</summary><div class="queue-rows"></div></details>` : ""}
    </div>`;
  }).join("");

  list.querySelectorAll(".queue-item").forEach((item) => bindQueueItem(item, groups[+item.dataset.i]));
}

function bindQueueItem(item, g) {
  const draft = draftFor(g.key);
  const sel = item.querySelector(".q-cat");
  const pat = item.querySelector(".q-pattern");
  const once = item.querySelector(".q-once");
  const rule = item.querySelector(".q-rule");
  const kind = g.total > 0 ? "income" : "expense";
  const updateButtons = () => {
    once.disabled = !draft.cat;
    if (rule) rule.disabled = !draft.cat || !draft.pattern.trim();
  };

  fillCategorySelect(sel, draft.cat);
  bindCategorySelect(sel, { kind, onPick: (id) => { draft.cat = id; updateButtons(); } });
  if (pat) {
    pat.value = draft.pattern;
    pat.addEventListener("input", () => { draft.pattern = pat.value; updateButtons(); });
  }
  updateButtons();

  const label = async (body, message) => {
    const at = [...item.parentElement.children].indexOf(item);
    const res = await send("POST", "/api/label", { category_id: draft.cat, ...body });
    state.queueDrafts.delete(g.key);
    await refresh();
    toast(message(res), { actions: [undoAction(res.undo_token)] });
    // Move the focus to the item that took this place, for fast work with the keyboard.
    const items = $("label-queue-list").querySelectorAll(".q-cat");
    items[Math.min(at, items.length - 1)]?.focus();
  };
  const name = () => catName(draft.cat);
  once.addEventListener("click", () => {
    const cat = name();
    attempt(() => label({ transaction_ids: g.txs.map((tx) => tx.id) }, (res) => `${plural(res.changed_count, "transaction")} labeled ${cat}`), once);
  });
  rule?.addEventListener("click", () => {
    const cat = name();
    const pattern = draft.pattern.trim();
    attempt(() => label({ transaction_id: g.txs[0].id, save_rule: true, rule_pattern: pattern },
      (res) => `Rule saved: “${pattern}” is ${cat}. ${plural(res.changed_count, "transaction")} labeled.`), rule);
  });

  const details = item.querySelector("details");
  if (!details) return;
  const fillRows = () => {
    const rows = details.querySelector(".queue-rows");
    if (!details.open || rows.childElementCount) return;
    rows.innerHTML = g.txs.map((tx) => `<div class="queue-row">
      <span>${esc(fmtDate(tx.date))}</span>
      <span class="grow">${esc(tx.description)}</span>
      <span class="num ${tx.amount_cents >= 0 ? "positive" : ""}">${fmtCents(tx.amount_cents, true)}</span>
      <select class="cat-select" data-placeholder="Choose a category…" aria-label="Category for ${esc(tx.description)}, ${esc(fmtDate(tx.date))}"></select>
    </div>`).join("");
    rows.querySelectorAll("select").forEach((s, i) => {
      fillCategorySelect(s, "");
      bindCategorySelect(s, { kind, onPick: (id) => attempt(() => labelOne(g.txs[i], id)) });
    });
  };
  details.open = draft.open;
  fillRows();
  details.addEventListener("toggle", () => { draft.open = details.open; fillRows(); });
}

/* ---------- Transactions ---------- */

const byNewest = (a, b) => b.date.localeCompare(a.date);
const TX_SORTS = {
  newest: byNewest,
  oldest: (a, b) => a.date.localeCompare(b.date),
  out: (a, b) => a.amount_cents - b.amount_cents || byNewest(a, b),
  in: (a, b) => b.amount_cents - a.amount_cents || byNewest(a, b),
  name: (a, b) => a.description.localeCompare(b.description) || byNewest(a, b),
};
const SOURCE_LABELS = {
  override: ["by you", "You chose this category"],
  rule: ["by rule", "A rule chose this category"],
  llm: ["by AI", "The local AI model chose this category"],
  transfer: ["paired", "SpendBox found the same amount in another account"],
};

async function loadTransactions() {
  const q = new URLSearchParams({ granularity: state.granularity, period: state.period, ...state.txFilters });
  const data = await fetchLatest("transactions", `/api/transactions?${q}`);
  if (!data) return;
  state.txRows = data.transactions;
  renderTransactions();
}

function renderTransactions() {
  const rows = state.txRows.sort(TX_SORTS[state.txSort]);
  const sum = (test) => rows.reduce((n, tx) => (test(tx.amount_cents) ? n + tx.amount_cents : n), 0);
  const moneyIn = sum((c) => c > 0);
  const moneyOut = sum((c) => c < 0);
  $("tx-totals").textContent = [
    plural(rows.length, "transaction"), `${fmtCents(moneyIn)} in`, `${fmtCents(-moneyOut)} out`, `${fmtCents(moneyIn + moneyOut, true)} total`,
  ].join(" · ");
  $("tx-empty").classList.toggle("hidden", rows.length > 0);

  const shown = rows.slice(0, state.txShown);
  const byId = new Map(rows.map((tx) => [tx.id, tx]));
  const tbody = $("tx-tbody");
  tbody.innerHTML = shown.map((tx) => {
    let note = "";
    if (tx.transfer_pair_id) {
      const pair = byId.get(tx.transfer_pair_id);
      note = pair ? `Paired with ${acctName(pair.account_slug)}, ${fmtDate(pair.date)}` : "Paired transfer between your accounts";
    } else if (catById(tx.category_id)?.kind === "transfer") {
      note = "Transfer to or from an account that is not in SpendBox";
    }
    const [source, title] = SOURCE_LABELS[tx.category_source] || ["", ""];
    return `<tr>
      <td class="tx-date">${esc(fmtDate(tx.date))}</td>
      <td class="tx-acct"><span class="pill">${esc(acctName(tx.account_slug))}</span></td>
      <td class="tx-desc">${esc(tx.description)}${note ? `<div class="muted small">${esc(note)}</div>` : ""}</td>
      <td class="tx-cat"><select class="cat-select" ${tx.category_id ? "" : `data-placeholder="Choose a category…"`} ${tx.category_source === "override" ? `data-auto="1"` : ""}
        aria-label="Category for ${esc(tx.description)}, ${esc(fmtDate(tx.date))}"></select>
        ${source ? `<span class="muted small" title="${esc(title)}">${esc(source)}</span>` : ""}</td>
      <td class="tx-amt num ${tx.amount_cents >= 0 ? "positive" : ""}">${fmtCents(tx.amount_cents, true)}</td>
    </tr>`;
  }).join("");
  tbody.querySelectorAll(".cat-select").forEach((sel, i) => {
    const tx = shown[i];
    fillCategorySelect(sel, tx.category_id);
    bindCategorySelect(sel, {
      kind: tx.amount_cents > 0 ? "income" : "expense",
      onPick: async (id, prev) => {
        if (!(await attempt(() => labelOne(tx, id)))) {
          sel.value = prev;
          sel.dataset.prev = prev;
          return;
        }
        // The list is new now. Go back to the same transaction, or to the one that took its place.
        const at = state.txRows.findIndex((t) => t.id === tx.id);
        const next = $("tx-tbody").querySelectorAll(".cat-select");
        next[Math.min(at >= 0 ? at : i, next.length - 1)]?.focus({ preventScroll: true });
      },
    });
  });

  const left = rows.length - shown.length;
  $("tx-more").classList.toggle("hidden", left <= 0);
  $("tx-more").textContent = `Show ${Math.min(left, TX_PAGE_SIZE)} more (${left.toLocaleString("en-US")} left)`;
}

// Labels one transaction, or removes its label, and offers "Undo" and "Save as rule".
async function labelOne(tx, categoryId) {
  if (categoryId === AUTO_CAT_VALUE) {
    const res = await send("DELETE", `/api/label/${encodeURIComponent(tx.id)}`);
    await refresh();
    toast("Label removed. Rules now choose the category.", { actions: [undoAction(res.undo_token)] });
    return;
  }
  const res = await send("POST", "/api/label", { transaction_id: tx.id, category_id: categoryId });
  await refresh();
  const actions = [undoAction(res.undo_token)];
  if (tx.merchant_key && !isCheck(tx.merchant_key)) {
    actions.push({
      label: "Save as rule",
      run: async () => {
        const saved = await send("POST", "/api/rules", { pattern: tx.merchant_key, category_id: categoryId });
        await refresh();
        toast(`Rule saved: “${tx.merchant_key}” is ${catName(categoryId)}. ${otherChanges(saved.changed_count)}`, { actions: [undoAction(saved.undo_token)] });
      },
    });
  }
  toast(`${tx.description} is now ${catName(categoryId)}`, { actions });
}

function otherChanges(n) {
  return n ? `${plural(n, "other transaction")} changed.` : "No other transactions changed.";
}

/* ---------- Statements ---------- */

async function loadStatements() {
  const [stmts, rev] = await Promise.all([api("/api/statements"), api("/api/needs-review")]);
  setBadge("badge-review", rev.items.length);
  $("needs-review-card").classList.toggle("hidden", !rev.items.length);
  const revList = $("needs-review-list");
  revList.innerHTML = rev.items.map((it) => `
    <div class="review-item">
      <div>
        <strong>${esc(it.filename)}</strong>
        ${it.account_slug ? `<span class="pill">${esc(acctName(it.account_slug))}</span>` : ""}
        <div class="small warn">${esc(it.reason)}</div>
      </div>
      <button class="btn btn-ghost btn-sm dismiss-rev" data-sha="${esc(it.sha256)}">Dismiss</button>
    </div>
  `).join("");
  revList.querySelectorAll(".dismiss-rev").forEach((btn) => {
    btn.addEventListener("click", () => attempt(async () => {
      await send("POST", "/api/needs-review/dismiss", { sha256: btn.dataset.sha });
      await refresh();
      toast("Dismissed. You can put this PDF in the Inbox folder again.");
    }, btn));
  });

  $("stmt-tbody").innerHTML = stmts.statements.map((st) => {
    const r = st.reconciliation;
    return `<tr>
      <td><strong>${esc(fmtPeriod(st.statement_month))}</strong></td>
      <td><span class="pill">${esc(acctName(st.account_slug))}</span></td>
      <td>${esc(fmtDate(st.closing_date))}</td>
      <td class="num">${(st.transactions || []).length}</td>
      <td class="num">${fmtCents(r.parsed_debits_cents)}</td>
      <td class="num positive">${fmtCents(r.parsed_credits_cents)}</td>
      <td><span class="pill ${r.passed && !r.warning ? "pill-ok" : "pill-warn"}" title="${esc(r.message)}">${r.passed ? (r.warning ? "Check this" : "Exact match") : "Failed"}</span>
        ${r.warning || !r.passed ? `<div class="small warn">${esc(r.warning || r.message)}</div>` : ""}</td>
    </tr>`;
  }).join("") || `<tr><td colspan="7" class="empty">No statements yet.</td></tr>`;
}

/* ---------- Rules ---------- */

const RULE_SOURCES = { user: "You", default: "Starter", llm: "AI" };

async function loadRules() {
  const data = await fetchLatest("rules", "/api/rules");
  if (!data) return;
  // Same order as the server: your rules, then starter rules, then AI rules.
  const rank = { default: 1, llm: 2 };
  state.rules = (data.rules || []).map((r) => ({ ...r, source: r.source || "user" }))
    .sort((a, b) => (rank[a.source] || 0) - (rank[b.source] || 0));
  renderRules();
}

function renderRules() {
  const q = $("rule-search").value.trim().toLowerCase();
  const source = $("rule-source").value;
  const rules = state.rules.filter((r) => (source === "all" || r.source === source) &&
    (!q || r.pattern.toLowerCase().includes(q) || catName(r.category_id).toLowerCase().includes(q)));
  $("rules-count").textContent = rules.length === state.rules.length ? plural(rules.length, "rule") : `${rules.length} of ${plural(state.rules.length, "rule")}`;
  $("rules-empty").classList.toggle("hidden", rules.length > 0);
  const tbody = $("rules-tbody");
  tbody.innerHTML = rules.map((r) => {
    const limits = [
      r.direction === "inflow" ? "money in only" : r.direction === "outflow" ? "money out only" : "",
      r.account ? `${acctName(r.account)} only` : "",
    ].filter(Boolean);
    return `<tr>
      <td><code>${esc(r.pattern)}</code>${limits.map((l) => ` <span class="pill">${esc(l)}</span>`).join("")}</td>
      <td><span class="cat-name"><span class="cat-dot" style="background:${safeColor(catById(r.category_id)?.color)}"></span>${esc(catName(r.category_id))}</span></td>
      <td class="rule-source muted">${esc(RULE_SOURCES[r.source] || r.source)}</td>
      <td class="num"><button class="btn btn-ghost btn-sm del-rule" data-id="${esc(r.id)}" aria-label="Delete rule ${esc(r.pattern)}">Delete</button></td>
    </tr>`;
  }).join("");
  tbody.querySelectorAll(".del-rule").forEach((btn, i) => {
    btn.addEventListener("click", () => attempt(async () => {
      const res = await send("DELETE", `/api/rules/${encodeURIComponent(btn.dataset.id)}`);
      await refresh();
      toast(`Rule “${rules[i].pattern}” deleted. ${plural(res.changed_count, "transaction")} changed.`, { actions: [undoAction(res.undo_token)] });
    }, btn));
  });
}

/* ---------- Events ---------- */

window.addEventListener("popstate", () => { readUrl(); attempt(render); });

$("nav-tabs").addEventListener("click", (e) => {
  const a = e.target.closest(".tab");
  if (!a || e.metaKey || e.ctrlKey || e.shiftKey) return; // Let the browser open a new tab or window.
  e.preventDefault();
  go({ tab: a.dataset.tab });
});

document.querySelectorAll("#granularity-picker .seg").forEach((btn) => {
  btn.addEventListener("click", () => go({ granularity: btn.dataset.g, period: widenPeriod(state.period, btn.dataset.g) }));
});
document.querySelectorAll(".period-select").forEach((sel) => {
  sel.addEventListener("change", () => go({ period: sel.value }));
});
function stepPeriod(delta) {
  const periods = state.summary?.available_periods || []; // newest first
  const next = periods[state.period === "all" ? 0 : periods.indexOf(state.period) + delta];
  if (next) go({ period: next });
}
$("period-prev").addEventListener("click", () => stepPeriod(1));
$("period-next").addEventListener("click", () => stepPeriod(-1));

$("kpi-uncat-card").addEventListener("click", () => go({ tab: "label" }));
$("kpi-ext-transfers-card").addEventListener("click", () => {
  const category = state.categories.find((c) => c.kind === "transfer")?.id || "transfer";
  go({ tab: "transactions", txFilters: { ...NO_FILTERS, category } });
});

let chartWidth = 0;
new ResizeObserver(([entry]) => {
  const width = Math.round(entry.contentRect.width);
  if (width && width !== chartWidth && state.summary) renderTrendChart(state.summary.periods || []);
  chartWidth = width;
}).observe($("trend-chart"));

$("queue-sort").addEventListener("change", renderLabelQueue);

let searchTimer = null;
$("tx-search").addEventListener("input", (e) => {
  clearTimeout(searchTimer);
  searchTimer = setTimeout(() => go({ txFilters: { ...state.txFilters, q: e.target.value.trim() } }, { replace: true }), 200);
});
$("tx-cat-filter").addEventListener("change", (e) => go({ txFilters: { ...state.txFilters, category: e.target.value } }));
$("tx-acct-filter").addEventListener("change", (e) => go({ txFilters: { ...state.txFilters, account: e.target.value } }));
$("tx-sort").addEventListener("change", (e) => go({ txSort: e.target.value }, { replace: true }));
$("tx-clear-filters").addEventListener("click", () => {
  clearTimeout(searchTimer);
  go({ period: "all", txFilters: { ...NO_FILTERS } });
  $("tx-search").focus();
});
$("tx-more").addEventListener("click", () => {
  const first = state.txShown;
  state.txShown += TX_PAGE_SIZE;
  renderTransactions();
  $("tx-tbody").querySelectorAll(".cat-select")[first]?.focus({ preventScroll: true });
});

$("rule-search").addEventListener("input", renderRules);
$("rule-source").addEventListener("change", renderRules);
bindCategorySelect($("rule-category"));
$("rule-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const pattern = $("rule-pattern").value.trim();
  const category_id = $("rule-category").value;
  attempt(async () => {
    const res = await send("POST", "/api/rules", { pattern, category_id });
    $("rule-pattern").value = "";
    await refresh();
    toast(`Rule saved: “${pattern}” is ${catName(category_id)}. ${plural(res.changed_count, "transaction")} changed.`, { actions: [undoAction(res.undo_token)] });
  }, e.submitter);
});

$("btn-new-category").addEventListener("click", () => {
  openNewCategoryModal({ onCreated: (cat) => toast(`Category “${cat.name}” created`) });
});
$("cat-modal-cancel").addEventListener("click", () => $("category-modal").close());
$("category-modal").addEventListener("close", () => { catModalCallback = null; });
$("category-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const errEl = $("cat-form-error");
  errEl.classList.add("hidden");
  try {
    const res = await send("POST", "/api/categories", {
      name: $("cat-name-input").value.trim(), kind: $("cat-kind-input").value, color: $("cat-color-input").value,
    });
    state.categories.push(res.category);
    document.querySelectorAll(".cat-select").forEach((sel) => fillCategorySelect(sel));
    syncControls();
    const onCreated = catModalCallback;
    $("category-modal").close();
    onCreated?.(res.category);
  } catch (err) {
    errEl.textContent = err.message;
    errEl.classList.remove("hidden");
  }
});

$("btn-scan").addEventListener("click", (e) => {
  const btn = e.currentTarget;
  btn.textContent = "Scanning…";
  attempt(async () => {
    const res = await send("POST", "/api/scan");
    await bootstrap();
    const parts = [`${plural(res.ingested, "new statement")}`];
    if (res.needs_review) parts.push(`${plural(res.needs_review, "file")} to review`);
    toast(`Scan complete: ${parts.join(", ")}`, {
      actions: res.needs_review ? [{ label: "Review", run: () => go({ tab: "statements" }) }] : [],
    });
  }, btn).finally(() => { btn.textContent = "Scan Inbox"; });
});

const menu = $("more-menu");
document.addEventListener("click", (e) => {
  if (menu.open && !(e.target instanceof Node && menu.querySelector("summary").contains(e.target))) menu.open = false;
});
menu.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && menu.open) {
    menu.open = false;
    menu.querySelector("summary").focus();
  }
});
$("btn-check-update").addEventListener("click", () => attempt(async () => {
  toast("Checking for updates…");
  const st = await send("POST", "/api/update/check");
  renderUpdateBanner(st);
  toast(st.update_available ? `Update available: ${st.latest_version}` : (st.configured ? `SpendBox is up to date (${st.current_version})` : "Updates are not configured on this server"));
}));
$("btn-logout").addEventListener("click", () => attempt(async () => {
  await send("POST", "/api/auth/logout");
  location.reload();
}));

$("btn-trigger-update").addEventListener("click", () => {
  $("modal-target-ver").textContent = state.updateStatus?.latest_version || "";
  $("update-modal").showModal();
});
$("modal-cancel").addEventListener("click", () => $("update-modal").close());
$("modal-confirm").addEventListener("click", () => {
  $("update-modal").close();
  const prevVersion = state.version;
  const targetVersion = state.updateStatus?.latest_version || "";
  attempt(async () => {
    clearDismissedUpdateOp();
    const res = await send("POST", "/api/update/trigger", { version: targetVersion });
    renderUpdateBanner(res.status);
    startUpdatePolling(prevVersion, targetVersion);
    toast(`Updating to ${targetVersion || "latest"}…`);
  });
});
$("btn-reload-ui").addEventListener("click", () => location.reload());
$("btn-dismiss-update").addEventListener("click", () => {
  dismissUpdateOp(state.updateStatus?.last_op_at || "");
  state.justUpdated = false;
  renderUpdateBanner(state.updateStatus);
});

$("login-modal").addEventListener("close", () => {
  if (loginNeeded) showLogin(); // Escape must not close the sign-in dialog.
});
$("login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const errEl = $("login-error");
  errEl.classList.add("hidden");
  try {
    await send("POST", "/api/auth/login", { password: $("login-password").value });
  } catch (err) {
    errEl.textContent = err.message;
    errEl.classList.remove("hidden");
    $("login-password").select();
    return;
  }
  $("login-password").value = "";
  loginNeeded = false;
  $("login-modal").close();
  attempt(bootstrap);
});

readUrl();
attempt(bootstrap);
