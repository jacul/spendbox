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
  insights: null,
  trend: "spend", // Chart on the Overview: "spend" or "income"
  needsReview: 0,
  reviewItems: [], // Files that SpendBox did not import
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
const THEME_KEY = "spendbox_theme"; // index.html also reads it, before the first paint
const NEW_CAT_VALUE = "__new__";
const AUTO_CAT_VALUE = "__auto__";
const CAT_PALETTE = [
  "#3b82f6", "#a855f7", "#14b8a6", "#f43f5e", "#eab308", "#06b6d4",
  "#ec4899", "#84cc16", "#f97316", "#6366f1", "#10b981", "#64748b",
];
let catModalCallback = null;
let newCategoryColor = CAT_PALETTE[0]; // The icon of the new category uses the hue of this color.

/* ---------- Formatting ---------- */

function esc(str) {
  return String(str ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function fmtCents(cents, showPlus = false) {
  const formatted = "$" + (Math.abs(cents) / 100).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  if (cents < 0) return "-" + formatted;
  if (showPlus && cents > 0) return "+" + formatted;
  return formatted;
}

// Most amounts are costs, so only money that comes in has a sign.
function fmtMoney(cents) {
  return cents > 0 ? fmtCents(cents, true) : fmtCents(-cents);
}

// Whole dollars are enough for a comparison. Lists of transactions show the cents.
function fmtWhole(cents, showSign = false) {
  const n = Math.round(Math.abs(cents) / 100);
  const sign = !n ? "" : cents < 0 ? "−" : showSign ? "+" : "";
  return `${sign}$${n.toLocaleString("en-US")}`;
}

// "NETFLIX.COM" -> "Netflix.com". Bank text is hard to read in capitals. Short codes stay as they are.
const CAPITALS = new Set(["AMC", "ATM", "BMW", "CVS", "HBO", "IKEA", "IRS", "KFC", "LLC", "NYC", "PG&E", "AT&T", "UPS", "USA", "USPS"]);
function prettyMerchant(text) {
  if (text.startsWith("CHECK $")) return `Check for ${text.slice(6)}`;
  if (/[a-z]/.test(text)) return text;
  const name = text.replace(/\s*\*\s*/g, " ").replace(/\s+(?=\S*\d)(?=\S*[A-Z])[A-Z0-9]{4,}$/, ""); // an order code, such as HMQX2
  return name.split(/([ /])/).map((w) => (CAPITALS.has(w) || /\d/.test(w) || !/[AEIOUY]/.test(w) ? w
    : w.toLowerCase().replace(/(^|[^a-z.'’])([a-z])/g, (_, before, c) => before + c.toUpperCase()))).join("");
}

function plural(n, one, many = one + "s") {
  return `${n.toLocaleString("en-US")} ${n === 1 ? one : many}`;
}

const dayFormat = new Intl.DateTimeFormat("en-US", { month: "short", day: "numeric", year: "numeric" });
const shortDay = new Intl.DateTimeFormat("en-US", { month: "short", day: "numeric" });
const monthFormat = new Intl.DateTimeFormat("en-US", { month: "short", year: "numeric" });

const monthYearLong = new Intl.DateTimeFormat("en-US", { month: "long", year: "numeric" });

// Dates come as YYYY-MM-DD without a time zone, so build them as local dates.
function fmtDate(iso) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(iso || "");
  return m ? dayFormat.format(new Date(+m[1], +m[2] - 1, +m[3])) : iso || "";
}

// "2026-11" -> "Nov 2026" or "November 2026", "2026-Q4" -> "Q4 2026", "2026" -> "2026"
function fmtPeriod(p, long = false) {
  if (p === "all") return "All periods";
  const month = /^(\d{4})-(\d{2})$/.exec(p);
  if (month) return (long ? monthYearLong : monthFormat).format(new Date(+month[1], +month[2] - 1, 1));
  const quarter = /^(\d{4})-(Q\d)$/.exec(p);
  return quarter ? `${quarter[2]} ${quarter[1]}` : p;
}

// Finds the period of another type that belongs to p: Nov 2026 -> Q4 2026 -> 2026, and 2026 -> Dec 2026.
// If that period has no data, loadSummary selects the default period.
function convertPeriod(p, granularity) {
  const m = /^(\d{4})(?:-(?:(\d{2})|Q(\d)))?$/.exec(p);
  if (!m) return "all";
  const month = m[2] ? +m[2] : m[3] ? m[3] * 3 : 12; // the last month of the period
  if (granularity === "yearly") return m[1];
  if (granularity === "quarterly") return `${m[1]}-Q${Math.ceil(month / 3)}`;
  return `${m[1]}-${String(month).padStart(2, "0")}`;
}

function catById(id) {
  return state.categories.find((c) => c.id === id);
}

function catName(id) {
  return catById(id)?.name || id;
}

/* ---------- Icons ---------- */

// Each category that SpendBox makes has a hue and a drawing. The hues stay away from the orange that means "more than usual".
const CATEGORY_ICONS = {
  groceries: [140, "M4 10h16l-1.6 9H5.6zM8.5 10 11 4.5M15.5 10 13 4.5"],
  dining: [22, "M5 9.5h11v4.5a4 4 0 0 1-4 4H9a4 4 0 0 1-4-4zM16 11h1.3a2 2 0 0 1 0 4H16M8.5 4v2.5M12.5 4v2.5"],
  housing: [280, "M4 11.5 12 5l8 6.5M6.5 10v9h11v-9M10.5 19v-5h3v5"],
  utilities: [225, "M13 3.5 6 13.5h5l-.5 7 7.5-10h-5z"],
  transport: [100, "M4 16v-3.5L6 7h12l2 5.5V16zM4.5 12.5h15M7 16v2.5M17 16v2.5"],
  shopping: [350, "M6 8.5h12l1 11.5H5zM9 11V7.5a3 3 0 0 1 6 0V11"],
  travel: [305, "M20.5 3.5l-17 7 6.5 3.5 3.5 6.5zM10 14l4.5-4.5"],
  subscriptions: [190, "M5 12a7 7 0 0 1 12-5l2 2M19 12a7 7 0 0 1-12 5l-2-2M19 5v4h-4M5 19v-4h4"],
  health: [5, "M12 19.5S4.5 15 4.5 9.7A3.9 3.9 0 0 1 12 8a3.9 3.9 0 0 1 7.5 1.7C19.5 15 12 19.5 12 19.5z"],
  entertainment: [328, "M4 7.5h16v2.8a1.8 1.8 0 0 0 0 3.400v2.8H4v-2.8a1.8 1.8 0 0 0 0-3.400zM14 7.5v9"],
  taxes: [80, "M7 4h10v16l-2.5-1.5L12 20l-2.5-1.5L7 20zM10 9h4M10 13h4"],
  misc: [null, "M6.5 12h.01M12 12h.01M17.5 12h.01"],
  income: [160, "M12 4v10M8 10.5l4 4 4-4M5 19h14"],
  interest: [160, "M5 17l5-5 3 3 6-7M15 8h4v4"],
  transfer: [null, "M5 9h13M15 6l3 3-3 3M19 15H6M9 12l-3 3 3 3"],
};
const NO_CATEGORY_ICON = "M9.3 9.5a2.8 2.8 0 1 1 4 2.5c-.9.5-1.3 1-1.3 2M12 17.5h.01";
const NOTICE_ICONS = {
  file: "M7 4h7l4 4v12H7zM14 4v4h4M12.5 11.5v3M12.5 17.200h.01",
  duplicate: "M9 9h10v10H9zM15 9V5H5v10h4",
  up: "M12 19V6M6.5 11 12 5.5l5.5 5.5",
  down: "M12 5v13M6.5 13l5.5 5.5 5.5-5.5",
  new_repeating: "M12 6v12M6 12h12",
  stopped: "M6 12h12",
  new_merchant: "M12 4.5l2.2 4.7 5 .6-3.7 3.5 1 5-4.5-2.6-4.5 2.6 1-5L4.8 9.8l5-.6z",
  label: "M4.5 4.5h7l8 8-7 7-8-8zM8.5 8.5h.01",
};

const drawing = (path) => `<svg viewBox="0 0 24 24"><path d="${path}" /></svg>`;

// Gives the hue of a saved color such as "#3b82f6", as an angle in the OKLCH color space.
function hueOf(hex) {
  if (!/^#[0-9a-f]{6}$/i.test(hex || "")) return null;
  const [r, g, b] = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255).map((v) => (v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4));
  const l = Math.cbrt(0.4122 * r + 0.5363 * g + 0.0515 * b);
  const m = Math.cbrt(0.2119 * r + 0.6807 * g + 0.1074 * b);
  const n = Math.cbrt(0.0883 * r + 0.2817 * g + 0.63 * b);
  return Math.round((Math.atan2(0.0259 * l + 0.7828 * m - 0.8087 * n, 1.978 * l - 2.4286 * m + 0.4506 * n) * 180) / Math.PI + 360) % 360;
}

// The name of the category is always next to the icon, so a screen reader can skip the icon.
function categoryIcon(id) {
  const cat = catById(id);
  const [hue, path] = CATEGORY_ICONS[id] || (cat ? [hueOf(cat.color)] : [null, NO_CATEGORY_ICON]);
  const content = path ? drawing(path) : esc([...cat.name.trim()][0]?.toUpperCase() || "?");
  return `<span class="icon${hue === null ? " icon-plain" : ""}${cat ? "" : " icon-none"}"${hue === null ? "" : ` style="--hue:${hue}"`} aria-hidden="true">${content}</span>`;
}

function noticeIcon(kind, tone) {
  return `<span class="icon icon-${tone}" aria-hidden="true">${drawing(NOTICE_ICONS[kind])}</span>`;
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
  overview: () => loadInsights(),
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
  $("tx-period").innerHTML = `<option value="all">All periods</option>` +
    periods.map((p) => `<option value="${esc(p)}">${esc(fmtPeriod(p))}</option>`).join("");
  $("tx-period").value = state.period;

  const f = state.txFilters;
  $("tx-cat-filter").innerHTML = `<option value="all">All categories</option><option value="uncategorized">No category</option>` +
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
  newCategoryColor = CAT_PALETTE.find((c) => !used.has(c)) || CAT_PALETTE[state.categories.length % CAT_PALETTE.length];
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
        document.getElementById("update-op-msg").textContent = " Restarting SpendBox…";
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
      document.getElementById("update-op-msg").textContent = " Restarting SpendBox…";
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
    msgEl.textContent = u.last_op_message ? ` ${u.last_op_message}` : " In progress…";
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
    msgEl.textContent = u.last_op_message ? ` ${u.last_op_message}` : " Inspect journalctl -u spendbox-updater.service";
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
    msgEl.textContent = u.last_op_message ? ` ${u.last_op_message}` : "";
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
  setNeedsReview(data.needs_review);

  fillCategorySelect($("rule-category"));
  renderUpdateBanner(data.update);
  renderSyncBanner(data.sync_status);
  await render();
}

function setNeedsReview(items) {
  state.reviewItems = items;
  state.needsReview = items.length;
  setBadge("badge-review", items.length);
}

function setBadge(id, n) {
  $(id).textContent = n;
  $(id).classList.toggle("hidden", !n);
}

/* ---------- Overview ---------- */

// The summary gives the list of periods and the number of transactions without a category.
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
  // The count includes all periods, because the "To label" page shows all periods.
  setBadge("badge-uncat", (s.periods || []).reduce((n, p) => n + p.uncategorized_count, 0));
}

// On the Overview, "all" means that the user did not choose a period. The server then selects the latest complete one.
async function loadInsights() {
  const q = new URLSearchParams({ granularity: state.granularity, period: state.period === "all" ? "" : state.period });
  const data = await fetchLatest("insights", `/api/insights?${q}`);
  if (!data) return;
  state.insights = data;
  renderOverview();
}

function shownPeriod() {
  return state.period === "all" ? state.insights?.period || "all" : state.period;
}

const monthLong = new Intl.DateTimeFormat("en-US", { month: "long" });
const monthDate = (m) => new Date(+m.slice(0, 4), +m.slice(5, 7) - 1, 1);

// "in November", "in Q4 2026 so far", or "in 2025". Always names the period that the user selected.
function periodPhrase(ins) {
  const newest = ins.periods[ins.periods.length - 1].period;
  const soFar = !ins.complete && ins.period === newest ? " so far" : "";
  if (ins.granularity !== "monthly") return `in ${fmtPeriod(ins.period).replace(" ", "\u00a0")}${soFar}`; // keeps "Q3 2026" on one line
  const year = ins.period.slice(0, 4);
  return `in ${monthLong.format(monthDate(ins.period))}${year === newest.slice(0, 4) ? "" : " " + year}${soFar}`;
}

// "October", "October and November", or "January to November"
function monthsText(months) {
  const names = months.map((m) => monthLong.format(monthDate(m)));
  const inOrder = months.every((m, i) => +m.slice(5) === +months[0].slice(5) + i);
  return names.length > 2 && inOrder ? `${names[0]} to ${names[names.length - 1]}` : listText(names);
}

const isDifferent = (c) => ["higher", "lower", "occasional"].includes(c.status) && c.category_id !== "uncategorized";
const toneOf = (status) => (status === "higher" ? "is-more" : status === "lower" ? "is-less" : "");

function listText(names) {
  return names.length < 2 ? names.join("") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

// The earlier year, or the same part of it if this year is in progress.
function beforeText(ins) {
  return `${ins.complete ? "" : "same months of "}${+ins.period - 1}`;
}

function headline(ins) {
  const { cents, usual, status } = ins.spend;
  const start = `You spent ${fmtWhole(cents)} ${periodPhrase(ins)}`;
  if (!usual) return `${start}.`;
  const diff = fmtWhole(Math.abs(cents - usual.typical_cents));
  if (ins.granularity === "yearly") {
    const than = ins.complete ? `in ${+ins.period - 1}` : `in the ${beforeText(ins)}`;
    if (status === "usual") return `${start}, about the same as ${than}.`;
    return `${start}, ${diff} ${status === "lower" ? "less" : "more"} than ${than}.`;
  }
  if (status === "usual") return `${start}, which is normal for you.`;
  return `${start}, ${diff} ${status === "lower" ? "less" : "more"} than usual.`;
}

function reason(ins) {
  const { cents, usual, status } = ins.spend;
  if (!usual) {
    if (!ins.complete) return "";
    return ins.granularity === "monthly"
      ? "SpendBox needs three complete months before this one to know what is usual for you."
      : "There are not enough earlier periods for a comparison.";
  }
  const changes = ins.categories.filter(isDifferent);
  const total = cents - usual.typical_cents;
  const same = changes.filter((c) => Math.sign(c.diff_cents) === Math.sign(total));
  if (status !== "usual") {
    if (!same.length) return "No single category explains the difference.";
    if (same[0].diff_cents / total >= 0.6) return `${same[0].name} explains most of the difference.`;
    return `The largest ${same.length > 1 ? "differences are" : "difference is"} in ${listText(same.slice(0, 2).map((c) => c.name))}.`;
  }
  if (!changes.length) return "No category changed much.";
  const names = listText(changes.slice(0, 2).map((c) => c.name));
  if (changes.length > 2) return `There are ${changes.length} exceptions, mostly ${names}.`;
  return changes.length === 2 ? `The exceptions are ${names}.` : `The exception is ${names}.`;
}

// "first month" or "first 2 months" of a quarter in progress
function quarterPart(ins) {
  const fromStart = ins.months.every((m, i) => (+m.slice(5) - 1) % 3 === i);
  return !fromStart ? "same part" : ins.months.length === 1 ? "first month" : `first ${ins.months.length} months`;
}

// Says which months a period in progress counts, and why the next month does not count yet.
function partialNote(ins) {
  if (ins.complete) return "";
  const until = listText(ins.missing.map((m) => `${acctName(m.account_slug)} has statements to ${fmtDate(m.covered_to)}`));
  if (ins.granularity === "monthly") {
    return until ? `This month is not complete: ${until}.` : "The statements do not cover all of this month.";
  }
  const month = ins.missing_month && monthLong.format(monthDate(ins.missing_month));
  const why = month ? ` ${month} is not complete${until ? `: ${until}` : ""}.` : "";
  const compare = ins.granularity === "quarterly" && ins.spend.usual ? `, and compares ${ins.months.length === 1 ? "it" : "them"} with the ${quarterPart(ins)} of earlier quarters` : "";
  return `SpendBox counts ${ins.months.length === 1 ? "only " : ""}${monthsText(ins.months)}${compare}.${why}`;
}

function renderOverview() {
  const ins = state.insights;
  const has = Boolean(ins.period);
  $("ov-empty").classList.toggle("hidden", has);
  $("ov-body").classList.toggle("hidden", !has);
  $("ov-hero").classList.toggle("hidden", !has);
  if (!has) return;

  const periods = state.summary?.available_periods || []; // newest first
  $("ov-period").innerHTML = periods.map((p) => `<option value="${esc(p)}">${esc(fmtPeriod(p, true))}</option>`).join("");
  $("ov-period").value = ins.period;
  const at = periods.indexOf(ins.period);
  $("period-prev").disabled = at === periods.length - 1;
  $("period-next").disabled = at <= 0;

  $("ov-hero").dataset.tone = !ins.spend.usual ? "unknown" : toneOf(ins.spend.status) || "usual";
  $("ov-headline").textContent = headline(ins);
  renderGauge(ins);
  $("ov-why").textContent = reason(ins);
  $("ov-why").classList.toggle("hidden", !reason(ins));
  $("ov-partial").textContent = partialNote(ins);
  $("ov-partial").classList.toggle("hidden", ins.complete);

  renderTrendChart();
  renderChanges(ins);
  renderNotices(ins);
  renderSplit(ins);
}

// Shows this period on a line with the usual range. The place of the dot is the proof for the sentence next to it.
function renderGauge(ins) {
  const box = $("ov-gauge");
  const { cents, usual } = ins.spend;
  box.classList.toggle("hidden", !usual);
  if (!usual) return;
  const { typical_cents: mid, low_cents: low, high_cents: high } = usual;
  const span = Math.max(high, cents) - Math.min(low, cents) || 1;
  const at = (v) => (((v - Math.min(low, cents) + span * 0.23) * 100) / (span * 1.46)).toFixed(2);
  const yearly = ins.granularity === "yearly";
  const unit = ins.granularity === "monthly" ? "a month" : ins.complete ? "a quarter" : `the ${quarterPart(ins)} of a quarter`;
  const text = yearly ? `The line is the ${beforeText(ins)}`.replace("the 2", "2") : `Your usual range for ${unit}`;
  box.innerHTML = `<div class="gauge-track" aria-hidden="true">
      ${yearly ? `<i class="gauge-line" style="left:${at(mid)}%"></i>` : `<i class="gauge-band" style="left:${at(low)}%;right:${(100 - at(high)).toFixed(2)}%"></i>`}
      <i class="gauge-dot" style="left:${at(cents)}%"></i>
    </div>
    <div class="gauge-ends" aria-hidden="true">${yearly
      ? `<span class="gauge-mid" style="left:${at(mid)}%">${fmtWhole(mid)}</span>`
      : `<span class="gauge-low" style="right:${(100 - at(low)).toFixed(2)}%">${fmtWhole(low)}</span><span style="left:${at(high)}%">${fmtWhole(high)}</span>`}</div>
    <p>${esc(text)}<span class="sr-only">: ${yearly ? fmtWhole(mid) : `${fmtWhole(low)} to ${fmtWhole(high)}`}</span></p>`;
}

// Opens the transactions behind a number on the Overview.
function openTransactions(filters, { allPeriods = false } = {}) {
  go({ tab: "transactions", period: allPeriods ? "all" : state.insights.period, txSort: "newest", txFilters: { ...NO_FILTERS, ...filters } });
}

/* The strip shows the usual range as a band, the middle value as a line, and this period as a dot. */
function strip(f) {
  if (!f.usual) return `<span></span>`;
  const { typical_cents: mid, low_cents: low, high_cents: high } = f.usual;
  const min = Math.min(0, low, f.cents);
  const max = Math.max(high, f.cents, 1);
  const x = (v) => (6 + (120 * (v - min)) / (max - min)).toFixed(1);
  const width = Math.max(2, x(high) - x(low));
  return `<svg class="strip" viewBox="0 0 132 20" aria-hidden="true">
    <line class="axis" x1="0" x2="132" y1="10" y2="10" />
    ${high > low ? `<rect class="band" x="${x(low)}" y="4" width="${width}" height="12" rx="2" />` : ""}
    <line class="mid" x1="${x(mid)}" x2="${x(mid)}" y1="4" y2="16" />
    <circle class="dot ${toneOf(f.status)}" cx="${x(f.cents)}" cy="10" r="5.5" />
  </svg>`;
}

function rangeText(f) {
  if (!f.usual) return "";
  if (state.insights.granularity === "yearly") return `last year ${fmtWhole(f.usual.typical_cents)}`;
  const { low_cents: low, high_cents: high } = f.usual;
  return fmtWhole(low) === fmtWhole(high) ? `usually ${fmtWhole(low)}` : `usually ${fmtWhole(low)} to ${fmtWhole(high)}`;
}

// A year has only one earlier year to compare with.
const usualWord = () => (state.insights.granularity === "yearly" ? "last year" : "usually");

function driverText(d) {
  const name = prettyMerchant(d.merchant);
  const twice = state.insights.notices.some((n) => n.kind === "duplicate" && n.merchant === d.merchant) ? ", possibly charged twice" : "";
  const usually = usualWord();
  if (!d.cents) return `Nothing at ${name}, ${usually} ${fmtWhole(d.usual_cents)}.`;
  if (d.usual_cents) return `${name}: ${fmtWhole(d.cents)}, ${usually} ${fmtWhole(d.usual_cents)}${twice}.`;
  if (!d.last_before) return `${name}: ${fmtWhole(d.cents)}, for the first time${twice}.`;
  const [year, month] = d.last_before.split("-").map(Number);
  const last = state.insights.months[0].split("-").map(Number);
  if (last[0] * 12 + last[1] - (year * 12 + month) <= 3) return `${name}: ${fmtWhole(d.cents)}, not in most ${{ monthly: "months", quarterly: "quarters", yearly: "years" }[state.insights.granularity]}.`;
  return `${name}: ${fmtWhole(d.cents)}, last time in ${monthFormat.format(monthDate(d.last_before))}.`;
}

function changeReason(c) {
  if (c.drivers.length) return c.drivers.map(driverText).join(" ");
  if (c.tx_count !== c.usual_tx_count) return `${plural(c.tx_count, "purchase")}, ${usualWord()} ${c.usual_tx_count}.`;
  return `The same number of purchases, but other amounts.`;
}

function renderChanges(ins) {
  const known = Boolean(ins.spend.usual);
  const yearly = ins.granularity === "yearly";
  const byAmount = (a, b) => b.cents - a.cents;
  const changes = ins.categories.filter(isDifferent);
  const others = ins.categories.filter((c) => !isDifferent(c)).sort(byAmount);
  $("changes-title").textContent = known ? "What was different" : "Where it went";
  $("changes-key").innerHTML = known && ins.categories.length
    ? `<i class="${yearly ? "key-mid" : "key-band"}"></i>${yearly ? esc(beforeText(ins)) : "usual range"} <i class="key-dot"></i>${esc(ins.granularity === "monthly" ? "this month" : ins.granularity === "quarterly" ? "this quarter" : "this year")}` : "";

  const plainRow = (c) => `<button type="button" class="row-link rest-row" data-cat="${esc(c.category_id)}" aria-label="${esc(`${c.name}: ${fmtCents(c.cents)}. ${rangeText(c)}`)}">
      ${categoryIcon(c.category_id)}<span>${esc(c.name)}</span>${strip(c)}<span class="num">${fmtWhole(c.cents)}</span>
    </button>`;

  if (!known) {
    $("changes-list").innerHTML = others.map(plainRow).join("");
  } else if (!changes.length) {
    $("changes-list").innerHTML = `<p class="notice-none">No category changed much.</p>`;
  } else {
    $("changes-list").innerHTML = changes.map((c) => `<button type="button" class="row-link change" data-cat="${esc(c.category_id)}">
      ${categoryIcon(c.category_id)}
      <span><span class="change-name">${esc(c.name)}</span><span class="change-why">${esc(changeReason(c))}</span></span>
      ${strip(c)}
      <span class="num"><span class="change-sum">${fmtWhole(c.cents)}</span><span class="change-diff ${toneOf(c.status)}">${fmtWhole(c.diff_cents, true)}</span></span>
    </button>`).join("");
  }

  $("rest").classList.toggle("hidden", !known || !others.length);
  if (known) {
    $("rest-title").textContent = `${plural(others.length, changes.length ? "other category" : "category", changes.length ? "other categories" : "categories")}${changes.length ? " without a large change" : ""}`;
    $("rest-total").textContent = fmtWhole(others.reduce((n, c) => n + c.cents, 0));
    $("rest-list").innerHTML = others.map(plainRow).join("");
  }
  document.querySelectorAll(".changes [data-cat]").forEach((row) => {
    row.addEventListener("click", () => openTransactions({ category: row.dataset.cat }));
  });
}

// Checks with one amount are one payee, but the bank text has only the check number.
const searchText = (merchant) => (merchant.startsWith("CHECK $") ? "CHECK" : merchant);

const NOTICE_LIMIT = 4;

function noticeItems(ins) {
  const day = (iso) => shortDay.format(new Date(iso + "T00:00:00"));
  const show = (n, opts) => () => openTransactions({ q: searchText(n.merchant) }, opts);
  const items = ins.notices.map((n) => {
    const name = prettyMerchant(n.merchant);
    const yearly = fmtWhole(Math.abs(n.cents - (n.before_cents || 0)) * 12);
    switch (n.kind) {
      case "duplicate":
        return [`${name} charged you twice?`, `${fmtCents(n.cents)} on ${n.date === n.other_date ? `${day(n.date)}, two times` : `${day(n.date)} and again on ${day(n.other_date)}`}.`, show(n), noticeIcon("duplicate", "more")];
      case "price_change":
        return [`${name} went ${n.cents > n.before_cents ? "up" : "down"} to ${fmtCents(n.cents)}`, `It was ${fmtCents(n.before_cents)}. That is ${yearly} ${n.cents > n.before_cents ? "more" : "less"} in a year.`, show(n, { allPeriods: true }), n.cents > n.before_cents ? noticeIcon("up", "more") : noticeIcon("down", "less")];
      case "new_repeating":
        return [`${name} is a new repeating bill`, `About ${fmtCents(n.cents)} each month since ${monthLong.format(monthDate(n.date))}, or ${yearly} in a year.`, show(n, { allPeriods: true }), noticeIcon("new_repeating", "spend")];
      case "stopped":
        return [`No bill from ${name}`, `The last one was ${fmtCents(n.before_cents)} on ${day(n.date)}.`, show(n, { allPeriods: true }), noticeIcon("stopped", "plain")];
      default:
        return [`First purchase at ${name}`, `${fmtCents(n.cents)} from ${day(n.date)}.`, show(n), noticeIcon("new_merchant", "spend")];
    }
  });
  // Show a file only with the period that it belongs to. The newest period also shows files of an unknown or later month.
  const newest = ins.period === state.summary?.available_periods?.[0];
  const files = state.reviewItems.filter((it) => {
    const own = it.statement_month && convertPeriod(it.statement_month, ins.granularity);
    return own === ins.period || (newest && !(state.summary?.available_periods || []).includes(own));
  });
  if (files.length) {
    const which = files.map((it) => [it.account_slug && acctName(it.account_slug), it.statement_month && fmtPeriod(it.statement_month, true)].filter(Boolean).join(", ") || it.filename);
    items.unshift([`${plural(files.length, "statement")} not imported`, `${listText(which.slice(0, 2))}. SpendBox does not count ${files.length === 1 ? "it" : "them"} yet.`, () => go({ tab: "statements" }), noticeIcon("file", "bad")]);
  }
  if (ins.unlabeled_count) {
    items.push([`${plural(ins.unlabeled_count, "transaction")} without a category`, `Together ${fmtWhole(ins.unlabeled_cents)}. Give them a category for a better comparison.`, () => go({ tab: "label" }), noticeIcon("label", "plain")]);
  }
  return items;
}

function renderNotices(ins, all = false) {
  const items = noticeItems(ins);
  const box = $("notice-list");
  if (!items.length) {
    box.innerHTML = `<p class="notice-none">Nothing. No new bills, price changes, or double charges.</p>`;
    return;
  }
  const shown = all ? items : items.slice(0, NOTICE_LIMIT);
  box.innerHTML = shown.map(([title, text, , icon]) => `<button type="button" class="row-link notice">${icon}<strong>${esc(title)}</strong><span class="notice-text">${esc(text)}</span></button>`).join("") +
    (shown.length < items.length ? `<button type="button" class="btn btn-quiet notice-more">Show ${items.length - shown.length} more</button>` : "");
  box.querySelectorAll(".notice").forEach((b, i) => b.addEventListener("click", items[i][2]));
  box.querySelector(".notice-more")?.addEventListener("click", () => {
    renderNotices(ins, true);
    box.querySelectorAll(".notice")[NOTICE_LIMIT]?.focus();
  });
}

// Divides the income into repeating bills, other spending, and the part that is left.
function renderSplit(ins) {
  const { income, kept, repeating, flexible } = ins;
  const over = kept.cents < 0;
  $("split-title").textContent = income.cents > 0 ? `Your ${fmtWhole(income.cents)} of income` : "No income in this period";
  const usually = (f) => (!f.usual ? "" : ins.granularity === "yearly" ? ` ${fmtWhole(f.usual.typical_cents)} in the ${beforeText(ins)}.`.replace("in the 2", "in 2")
    : ` Usually ${fmtWhole(f.usual.typical_cents)}.`);
  const share = income.cents > 0 && !over ? `${Math.round((kept.cents * 100) / income.cents)}% of income.` : "";
  const parts = [
    [1, "Repeating bills", repeating, usually(repeating).trim()],
    [2, "All other spending", flexible, `The part that is easier to change.${usually(flexible)}`],
    over ? [0, "More than your income", { cents: -kept.cents }, kept.usual?.typical_cents > 0 && ins.granularity !== "yearly" ? `Usually you keep ${fmtWhole(kept.usual.typical_cents)}.` : ""] : [3, "Kept", kept, `${share}${usually(kept)}`.trim()],
  ];
  const bar = parts.filter(([n, , f]) => n && f.cents > 0);
  let moved = "";
  if (ins.external_out_cents || ins.external_in_cents) {
    const out = ins.external_out_cents ? `${fmtWhole(ins.external_out_cents)} to` : "";
    const into = ins.external_in_cents ? `${fmtWhole(ins.external_in_cents)} from` : "";
    moved = `<p class="caption split-foot">You also moved ${[out, into].filter(Boolean).join(" and ")} accounts that are not in SpendBox. That is not spending.</p>`;
  }
  const bills = ins.bills.length ? `<details class="bills"><summary>Show ${plural(ins.bills.length, "bill")}</summary>${ins.bills.map((b, i) =>
    `<button type="button" class="row-link bill" data-bill="${i}">${categoryIcon(b.category_id)}<span>${esc(prettyMerchant(b.merchant))}</span><span class="num">${fmtWhole(b.cents)}</span></button>`).join("")}</details>` : "";
  $("split-body").innerHTML = `<div class="split-bar" aria-hidden="true">${bar.map(([n, , f]) => `<span class="part-${n}" style="flex:${f.cents}"></span>`).join("")}</div>` +
    (over && income.cents > 0 ? `<div class="split-over" style="width:${((-kept.cents * 100) / (income.cents - kept.cents)).toFixed(1)}%"></div>` : "") +
    parts.map(([n, name, f, text]) => `<div class="split-row"><i class="part-${n}"></i><span>${esc(name)}</span><strong class="num">${fmtWhole(f.cents)}</strong><span class="caption">${esc(text)}</span>${n === 1 ? bills : ""}</div>`).join("") + moved;
  $("split-body").querySelectorAll("[data-bill]").forEach((b) => b.addEventListener("click", () => openTransactions({ q: searchText(ins.bills[+b.dataset.bill].merchant) })));
}

/* ---------- Chart ---------- */

function keptText(p) {
  const kept = p.income_cents - p.spend_cents;
  return kept < 0 ? `${fmtWhole(-kept)} over` : `kept ${fmtWhole(kept)}`;
}

// The months of an earlier period that the comparison uses, for example July for Q3 if this quarter has only October.
function comparedMonths(ins, period) {
  const quarter = /Q(\d)$/.exec(period);
  return ins.months.map((m) => {
    const month = quarter ? (quarter[1] - 1) * 3 + ((+m.slice(5) - 1) % 3) + 1 : +m.slice(5);
    return `${period.slice(0, 4)}-${String(month).padStart(2, "0")}`;
  });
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

// Each view answers one question. "spend": is this period normal? "income": did I save money?
function renderTrendChart() {
  const ins = state.insights;
  const box = $("trend-chart");
  const periods = ins.periods;
  const withIncome = state.trend === "income";
  const unit = { monthly: "month", quarterly: "quarter", yearly: "year" }[ins.granularity];
  document.querySelectorAll("#trend-picker .seg").forEach((b) => {
    b.classList.toggle("active", b.dataset.view === state.trend);
    b.setAttribute("aria-pressed", String(b.dataset.view === state.trend));
  });
  const usual = ins.spend.usual;
  const band = !withIncome && usual && ins.granularity !== "yearly" ? usual : null;
  $("trend-title").textContent = withIncome ? `Income and spending by ${unit}` : `Spending by ${unit}`;
  $("trend-note").innerHTML = withIncome
    ? `<span class="strip-key"><i class="key-spend"></i>spent <i class="key-keep"></i>kept${periods.some((p) => p.spend_cents > p.income_cents) ? ` <i class="key-over"></i>more than your income` : ""}</span>`
    : band ? `<span class="strip-key"><i class="key-band"></i>usual range</span>, from ${periods.filter((p) => p.in_basis).length} earlier ${unit}s.` : "";
  const part = !withIncome && periods.some((p) => p.compared_cents);
  if (part) $("trend-note").innerHTML += ` The solid part of an earlier bar is ${ins.granularity === "yearly" ? esc(monthsText(ins.months)) : `the ${quarterPart(ins)} of that quarter`}.`;

  const H = 210, padL = 46, padR = 4, padT = 18, padB = 40, minSlot = 9;
  const W = Math.max(box.clientWidth, padL + padR + periods.length * minSlot);
  const chartW = W - padL - padR;
  const chartH = H - padT - padB;
  const top = Math.max(100, ...periods.flatMap((p) => [withIncome ? p.income_cents : 0, p.spend_cents]), band ? band.high_cents : 0) / 100;
  const step = niceStep(top / 2);
  const ticks = [];
  for (let v = 0; v <= top; v += step) ticks.push(v);
  const maxVal = Math.max(top, ticks[ticks.length - 1]) * 100;
  const y = (cents) => padT + chartH * (1 - Math.max(0, cents) / maxVal);
  const slotW = Math.min(chartW / periods.length, 96);
  const barW = Math.min(24, slotW * 0.6);

  const grid = ticks.map((v) => `<line x1="${padL}" x2="${W - padR}" y1="${y(v * 100)}" y2="${y(v * 100)}" class="grid-line" />
    <text x="0" y="${y(v * 100) + 4}">$${v && top >= 10000 ? (v / 1000).toLocaleString("en-US") + "k" : v.toLocaleString("en-US")}</text>`).join("");

  // Label regular positions in the year (for example Jan, Apr, Jul, Oct), and only as many as fit.
  const labels = periods.map((p) => axisLabel(p.period));
  const every = { monthly: [1, 2, 3, 6, 12], quarterly: [1, 2, 4], yearly: [1, 2, 5, 10] }[ins.granularity]
    .find((n, i, all) => n * slotW >= 50 || i === all.length - 1);
  const selected = periods.findIndex((p) => p.period === ins.period);
  const labeled = labels.map((l, i) => i === selected || (l.pos % every === 0 && Math.abs(i - selected) * slotW >= 44));
  const firstLabeled = labeled.indexOf(true);
  const axisText = (i, cx) => {
    if (!labeled[i]) return "";
    const { text, year, pos } = labels[i];
    const attrs = `x="${cx}" text-anchor="${cx > W - 18 ? "end" : "middle"}"${i === selected ? ` class="selected"` : ""}`;
    const showYear = year && (pos === 0 || i === firstLabeled || i === selected);
    return `<text ${attrs} y="${H - 22}">${esc(text)}</text>` + (showYear ? `<text ${attrs} y="${H - 7}">${esc(year)}</text>` : "");
  };
  // Draws a bar between two amounts. Only the top part of a stack has round corners.
  const bar = (x, from, to, cls, top = true) => {
    const h = y(from) - y(to) - (from > 0 ? 2 : 0); // a small gap between the parts of a stack
    const r = top ? Math.min(3, barW / 2, h) : 0;
    return h > 0 ? `<path class="bar ${cls}" d="M${x},${y(to) + h}v${-(h - r)}q0,${-r} ${r},${-r}h${barW - 2 * r}q${r},0 ${r},${r}v${h - r}z" />` : "";
  };

  // Income has two parts: spent and kept. If you spent more than you earned, the part above the income has the warning color.
  const stack = (x, { spend_cents: spent, income_cents: income }) => {
    const both = Math.max(0, Math.min(spent, income));
    return bar(x, 0, both, "", spent === income) + (spent > income ? bar(x, both, spent, "is-over") : bar(x, both, income, "is-kept"));
  };

  // The band covers the periods that define it, and the selected period, so that the comparison is visible.
  let bandRect = "";
  if (band) {
    const from = periods.findIndex((p) => p.in_basis);
    const x1 = padL + slotW * from;
    const x2 = padL + slotW * (selected + 1);
    const yHigh = y(band.high_cents);
    const yLow = Math.max(yHigh + 2, y(band.low_cents));
    bandRect = `<rect class="band" x="${x1}" y="${yHigh}" width="${x2 - x1}" height="${yLow - yHigh}" />` +
      [yHigh, yLow].map((v) => `<line class="band-edge" x1="${x1}" x2="${x2}" y1="${v}" y2="${v}" />`).join("");
  }

  const heightOf = (p) => (withIncome ? Math.max(p.income_cents, p.spend_cents) : p.spend_cents);
  let amount = ""; // the text above the selected bar, on top of all other marks
  const groups = periods.map((p, i) => {
    const cx = padL + slotW * (i + 0.5);
    const on = i === selected;
    const cls = `bar-group${on ? " selected" : ""}${p.complete || p.period === ins.period ? "" : " partial"}`;
    const label = `${fmtPeriod(p.period)}: spent ${fmtWhole(p.spend_cents)}, income ${fmtWhole(p.income_cents)}${p.complete ? "" : ", not complete"}`;
    const half = withIncome ? 46 : 22;
    const valueX = Math.max(padL + half, Math.min(cx, W - padR - half));
    // The text can be wider than its bar. Then it goes above the taller bars next to it, and a line connects it to its own bar.
    const below = periods.filter((_, j) => Math.abs(padL + slotW * (j + 0.5) - valueX) < (withIncome ? 36 : 18) + barW / 2);
    const textY = Math.min(...below.map((q) => y(heightOf(q)))) - 7;
    const own = y(heightOf(p)) - 3;
    if (on) amount = `${own - textY > 12 ? `<line class="lead" x1="${cx}" x2="${cx}" y1="${textY + 4}" y2="${own}" />` : ""}<text class="selected value" x="${valueX}" y="${textY}" text-anchor="middle">${withIncome ? keptText(p) : fmtWhole(p.spend_cents)}</text>`;
    return `<g class="${cls}" data-i="${i}" role="button" tabindex="${on ? 0 : -1}" aria-pressed="${on}" aria-label="${esc(label)}">
      <rect class="hit" x="${cx - slotW / 2}" y="${padT - 14}" width="${slotW}" height="${chartH + padB + 14}" rx="4" />
      ${withIncome ? stack(cx - barW / 2, p) : bar(cx - barW / 2, 0, p.spend_cents, on ? toneOf(ins.spend.status) : part && p.compared_cents ? "is-rest" : "")}
      ${part && p.compared_cents ? bar(cx - barW / 2, 0, p.compared_cents, "") : ""}
      ${axisText(i, cx)}
    </g>`;
  }).join("");

  const hadFocus = box.contains(document.activeElement);
  box.innerHTML = `<div class="chart-scroll"><svg width="${W}" height="${H}" role="group" aria-label="${esc($("trend-title").textContent)}">${grid}${groups}${bandRect}${amount}</svg></div><div class="chart-tip hidden"></div>`;
  const scroll = box.firstElementChild;
  scroll.scrollLeft = padL + slotW * (selected + 1) - scroll.clientWidth + padR;

  const nodes = [...box.querySelectorAll(".bar-group")];
  const tip = box.querySelector(".chart-tip");
  const showTip = (i) => {
    const p = periods[i];
    const row = (name, value) => {
      const div = document.createElement("div");
      const label = document.createElement("span");
      label.textContent = name;
      const strong = document.createElement("strong");
      strong.textContent = value;
      div.append(label, strong);
      return div;
    };
    const title = document.createElement("div");
    title.className = "tip-title";
    title.textContent = fmtPeriod(p.period) + (p.complete ? "" : ", not complete");
    tip.replaceChildren(title, row("Spent", fmtWhole(p.spend_cents)), ...(p.compared_cents ? [row(monthsText(comparedMonths(ins, p.period)), fmtWhole(p.compared_cents))] : []), row("Income", fmtWhole(p.income_cents)), row("Kept", fmtWhole(p.income_cents - p.spend_cents)));
    tip.classList.remove("hidden");
    const cx = padL + slotW * (i + 0.5) - scroll.scrollLeft;
    const right = cx + slotW / 2 + 8;
    const left = right + tip.offsetWidth <= box.clientWidth ? right : cx - slotW / 2 - 8 - tip.offsetWidth;
    tip.style.left = `${Math.max(0, Math.min(left, box.clientWidth - tip.offsetWidth))}px`;
  };
  const hideTip = () => tip.classList.add("hidden");
  const pick = (i) => go({ period: periods[i].period });
  nodes.forEach((g, i) => {
    g.addEventListener("click", () => pick(i));
    g.addEventListener("pointerenter", (e) => { if (e.pointerType !== "touch") showTip(i); });
    g.addEventListener("pointerleave", hideTip);
    g.addEventListener("focus", () => { if (g.matches(":focus-visible")) showTip(i); });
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
  if (hadFocus) nodes[selected]?.focus({ preventScroll: true });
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

// Counts the merchants that hold most of the money, so that the user can stop after a few labels.
function importantCount(groups) {
  const total = groups.reduce((n, g) => n + Math.abs(g.total), 0);
  let sum = 0;
  const n = groups.findIndex((g) => (sum += Math.abs(g.total)) >= total * 0.8) + 1;
  return { n, share: total ? Math.round((sum * 100) / total) : 0 };
}

function renderLabelQueue() {
  const sort = $("queue-sort").value;
  const groups = state.queueGroups.sort(QUEUE_SORTS[sort]);
  const count = groups.reduce((n, g) => n + g.txs.length, 0);
  const list = $("label-queue-list");
  $("queue-sort").parentElement.classList.toggle("hidden", !groups.length);
  if (!groups.length) {
    $("queue-title").textContent = "Each transaction has a category";
    $("queue-sub").textContent = "New merchants from future statements appear here.";
    list.innerHTML = "";
    return;
  }
  const top = importantCount([...groups].sort(QUEUE_SORTS.amount));
  const split = sort === "amount" && top.n < groups.length ? top.n : 0;
  $("queue-title").textContent = split
    ? `Label ${top.n === 1 ? "one merchant" : `these ${top.n} merchants`} first`
    : `${plural(groups.length, "merchant")} without a category`;
  $("queue-sub").textContent = split
    ? `They hold ${top.share}% of the money without a category. In total, ${plural(count, "transaction")} from ${plural(groups.length, "merchant")} ${count === 1 ? "has" : "have"} no category.`
    : `${plural(count, "transaction")} in total. A saved rule also labels future statements.`;

  const largest = Math.max(1, ...groups.map((g) => Math.abs(g.total)));
  list.innerHTML = groups.map((g, i) => {
    const n = g.txs.length;
    const first = g.txs[0];
    const dates = n === 1 || g.txs[n - 1].date === first.date ? fmtDate(first.date) : `${fmtDate(g.txs[n - 1].date)} to ${fmtDate(first.date)}`;
    const accounts = [...new Set(g.txs.map((tx) => acctName(tx.account_slug)))].join(", ");
    const check = isCheck(g.key);
    const text = n === 1 ? first.description : g.key;
    return `${split && i === split ? `<h3 class="queue-split">Smaller amounts</h3>` : ""}<div class="queue-item" data-i="${i}" role="group" aria-label="${esc(text)}">
      <span class="q-icon"></span>
      <div>
        <div class="queue-desc" title="${esc(text)}">${esc(prettyMerchant(text))}</div>
        ${n > 1 ? "" : `<div class="caption">${esc(dates)}, ${esc(accounts)}</div>`}
      </div>
      <div class="queue-sum num">${fmtMoney(g.total)}<span class="queue-share${g.total > 0 ? " is-in" : ""}" style="width:${((Math.abs(g.total) * 100) / largest).toFixed(1)}%"></span></div>
      <select class="cat-select q-cat" data-placeholder="Choose a category…" aria-label="Category for ${esc(text)}"></select>
      <div class="queue-actions hidden">
        ${check ? `<span class="caption">Each check can have a different payee, so SpendBox does not save a rule.</span>`
          : `<label class="caption">Rule: description contains <input class="input q-pattern" type="text" autocomplete="off"></label>`}
        <button class="btn ${check ? "btn-primary" : ""} q-once">${n > 1 ? `Label only these ${n}` : "Label only this one"}</button>
        ${check ? "" : `<button class="btn btn-primary q-rule">Label and save rule</button>`}
      </div>
      ${n > 1 ? `<details class="queue-extra"><summary title="Label the transactions one at a time">${plural(n, "transaction")}, ${esc(dates)}, ${esc(accounts)}</summary><div class="queue-rows"></div></details>` : ""}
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
    item.querySelector(".queue-actions").classList.toggle("hidden", !draft.cat);
    item.querySelector(".q-icon").innerHTML = categoryIcon(draft.cat);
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
    const at = +item.dataset.i;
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
      <span class="grow">${esc(prettyMerchant(tx.description))}</span>
      <span class="num">${fmtMoney(tx.amount_cents)}</span>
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
  name: (a, b) => (a.merchant_key || a.description).localeCompare(b.merchant_key || b.description) || byNewest(a, b),
};
const SOURCE_LABELS = {
  override: "You chose this category",
  rule: "A rule chose this category",
  llm: "The local AI model chose this category",
  transfer: "SpendBox found the same amount in another account",
};

async function loadTransactions() {
  const q = new URLSearchParams({ granularity: state.granularity, period: state.period, ...state.txFilters });
  const data = await fetchLatest("transactions", `/api/transactions?${q}`);
  if (!data) return;
  state.txRows = data.transactions;
  renderTransactions();
}

// Adds spending and income. Transfers between accounts are not spending.
function cashflow(rows) {
  const sum = { spent: 0, income: 0, moved: 0 };
  for (const tx of rows) {
    const kind = catById(tx.category_id)?.kind || "expense";
    if (kind === "expense") sum.spent -= tx.amount_cents;
    else if (kind === "income") sum.income += tx.amount_cents;
    else sum.moved += 1;
  }
  return sum;
}

function cashflowText({ spent, income }) {
  const parts = [];
  if (spent) parts.push(spent > 0 ? `${fmtCents(spent)} spent` : `${fmtCents(-spent)} refunded`);
  if (income) parts.push(`${fmtCents(income)} income`);
  return parts;
}

function transactionsTitle() {
  const f = state.txFilters;
  const what = f.category === "uncategorized" ? "Transactions without a category" : f.category !== "all" ? catName(f.category) : f.q ? prettyMerchant(f.q) : "All transactions";
  return `${what}${state.period === "all" ? "" : ` in ${fmtPeriod(state.period, true)}`}`;
}

function renderTransactions() {
  const rows = state.txRows.sort(TX_SORTS[state.txSort]);
  $("tx-title").textContent = transactionsTitle();
  const flow = cashflow(rows);
  const parts = cashflowText(flow);
  $("tx-totals").textContent = [
    parts.join(" and "), `${parts.length ? "in " : ""}${plural(rows.length, "transaction")}`,
  ].filter(Boolean).join(" ") + (flow.moved && parts.length ? `. ${plural(flow.moved, "transfer")} not counted.` : ".");
  $("tx-empty").classList.toggle("hidden", rows.length > 0);
  document.querySelector(".tx-table").classList.toggle("hidden", !rows.length);

  // With a date order, each month has a heading with its own sum.
  const byDate = state.txSort === "newest" || state.txSort === "oldest";
  const months = new Map();
  if (byDate) {
    for (const tx of rows) {
      const m = tx.date.slice(0, 7);
      if (!months.has(m)) months.set(m, []);
      months.get(m).push(tx);
    }
  }
  const shown = rows.slice(0, state.txShown);
  const byId = new Map(rows.map((tx) => [tx.id, tx]));
  const tbody = $("tx-tbody");
  tbody.innerHTML = shown.map((tx, i) => {
    let note = "";
    const transfer = catById(tx.category_id)?.kind === "transfer";
    if (tx.transfer_pair_id) {
      const pair = byId.get(tx.transfer_pair_id);
      note = pair ? `Paired with ${acctName(pair.account_slug)}, ${shortDay.format(new Date(pair.date + "T00:00:00"))}` : "Paired transfer between your accounts";
    } else if (transfer) {
      note = "Transfer to or from an account that is not in SpendBox";
    } else if (tx.category_source === "llm") {
      note = "The local AI model chose the category";
    }
    const month = tx.date.slice(0, 7);
    const heading = months.size > 1 && month !== shown[i - 1]?.date.slice(0, 7)
      ? `<tr class="month"><td colspan="5">${esc(fmtPeriod(month, true))}<span>${esc(cashflowText(cashflow(months.get(month))).join(", "))}</span></td></tr>` : "";
    return `${heading}<tr class="${transfer ? "is-transfer" : ""}">
      <td class="tx-date">${esc(months.size ? shortDay.format(new Date(tx.date + "T00:00:00")) : fmtDate(tx.date))}</td>
      <td class="tx-desc" title="${esc(tx.description)}"><div class="tx-who">${categoryIcon(tx.category_id)}<div>${esc(prettyMerchant(tx.merchant_key || tx.description))}${note ? `<div class="caption">${esc(note)}</div>` : ""}</div></div></td>
      <td class="tx-cat"><select class="cat-select ${tx.category_id ? "" : "unset"}" ${tx.category_id ? "" : `data-placeholder="Choose a category…"`} ${tx.category_source === "override" ? `data-auto="1"` : ""}
        title="${esc(SOURCE_LABELS[tx.category_source] || "")}" aria-label="Category for ${esc(tx.description)}, ${esc(fmtDate(tx.date))}"></select></td>
      <td class="tx-acct">${esc(acctName(tx.account_slug))}</td>
      <td class="tx-amt num ${tx.amount_cents > 0 && !transfer ? "tx-in" : ""}">${fmtMoney(tx.amount_cents)}</td>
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
  toast(`${prettyMerchant(tx.merchant_key || tx.description)} is now ${catName(categoryId)}`, { actions });
}

function otherChanges(n) {
  return n ? `${plural(n, "other transaction")} changed.` : "No other transactions changed.";
}

/* ---------- Statements ---------- */

// Says in plain words why SpendBox did not import a file. The full message is in the tooltip.
function reviewReason(it) {
  const r = it.reconciliation;
  const part = (what, read, diff) => `SpendBox read ${fmtCents(read)} of ${what}, but the bank printed ${fmtCents(read - diff)}. ${fmtCents(Math.abs(diff))} is ${diff < 0 ? "missing" : "too much"}.`;
  const parts = [];
  if (r?.debit_diff_cents) parts.push(part("charges", r.parsed_debits_cents, r.debit_diff_cents));
  if (r?.credit_diff_cents) parts.push(part("payments and credits", r.parsed_credits_cents, r.credit_diff_cents));
  if (!parts.length && r?.balance_diff_cents) parts.push(`The balance at the end differs by ${fmtCents(Math.abs(r.balance_diff_cents))} from the balance that the bank printed.`);
  return parts.join(" ") || it.reason;
}

async function loadStatements() {
  const [data, rev] = await Promise.all([api("/api/statements"), api("/api/needs-review")]);
  setNeedsReview(rev.items);
  $("needs-review-card").classList.toggle("hidden", !rev.items.length);
  const revList = $("needs-review-list");
  revList.innerHTML = rev.items.map((it) => `<div class="review-item">
      <div>
        <strong>${esc([it.account_slug && acctName(it.account_slug), it.statement_month && fmtPeriod(it.statement_month, true)].filter(Boolean).join(", ") || it.filename)}</strong>
        <div>${esc(reviewReason(it))}</div>
        <div class="caption" title="${esc(it.reason)}">File: ${esc(it.filename)}</div>
      </div>
      <button class="btn dismiss-rev" data-sha="${esc(it.sha256)}">Remove from this list</button>
    </div>`).join("");
  revList.querySelectorAll(".dismiss-rev").forEach((btn) => {
    btn.addEventListener("click", () => attempt(async () => {
      await send("POST", "/api/needs-review/dismiss", { sha256: btn.dataset.sha });
      await refresh();
      toast("Removed. To try again, put the PDF in the inbox folder.");
    }, btn));
  });
  renderStatements(data.statements || []);
}

const needsCheck = (st) => !st.reconciliation.passed || Boolean(st.reconciliation.warning);

function renderStatements(statements) {
  const gaps = renderCoverage(statements);
  const bad = statements.filter(needsCheck).length;
  const problems = [
    state.needsReview && `${plural(state.needsReview, "statement")} not imported`,
    bad && `${plural(bad, "statement")} to check`,
    gaps && `${plural(gaps, "statement")} missing`,
  ].filter(Boolean);
  $("stmt-title").textContent = problems.length ? listText(problems)
    : statements.length ? `All ${statements.length} statements are complete` : "No statements yet";
  $("stmt-sub").textContent = !statements.length ? "Put PDF statements in the sync/Inbox folder. Then scan the inbox."
    : `The rows of ${bad ? `${statements.length - bad} of ${statements.length}` : `${problems.length ? "the other" : "all"} ${statements.length}`} statements agree with the totals that the bank printed.`;

  $("stmt-tbody").innerHTML = statements.map((st) => {
    const r = st.reconciliation;
    return `<tr>
      <td>${esc(fmtPeriod(st.statement_month))}</td>
      <td>${esc(acctName(st.account_slug))}</td>
      <td>${esc(fmtDate(st.closing_date))}</td>
      <td class="num">${(st.transactions || []).length}</td>
      <td class="num">${fmtCents(r.parsed_debits_cents)}</td>
      <td class="num">${fmtCents(r.parsed_credits_cents)}</td>
      <td title="${esc(r.message)}">${needsCheck(st) ? `<span class="stmt-bad">${esc(r.warning || r.message)}</span>` : "Agree"}</td>
    </tr>`;
  }).join("");
}

// Draws one square for each month and account, and returns the number of months without a statement.
function renderCoverage(statements) {
  const box = $("stmt-grid");
  if (!statements.length) {
    box.innerHTML = "";
    return 0;
  }
  const byAccount = new Map();
  for (const st of statements) {
    if (!byAccount.has(st.account_slug)) byAccount.set(st.account_slug, new Map());
    byAccount.get(st.account_slug).set(st.statement_month, st);
  }
  const months = statements.map((st) => st.statement_month).sort();
  const years = [];
  for (let y = +months[0].slice(0, 4); y <= +months[months.length - 1].slice(0, 4); y++) years.push(y);
  let gaps = 0;
  const rows = [...byAccount].map(([slug, have]) => {
    const own = [...have.keys()].sort();
    const missing = [];
    const cells = years.map((y) => `<div class="cover-cells">${Array.from({ length: 12 }, (_, i) => {
      const m = `${y}-${String(i + 1).padStart(2, "0")}`;
      const st = have.get(m);
      const failed = !st && state.reviewItems.some((it) => it.account_slug === slug && it.statement_month === m);
      const gap = !st && !failed && m > own[0] && m < own[own.length - 1];
      if (gap) missing.push(fmtPeriod(m));
      const text = st ? (needsCheck(st) ? "check the totals" : "totals agree") : failed ? "not imported" : gap ? "no statement" : "";
      return `<span class="cell ${st ? (needsCheck(st) ? "check" : "") : failed ? "check" : gap ? "gap" : "none"}"${text ? ` title="${esc(`${fmtPeriod(m)}: ${text}`)}"` : ""}></span>`;
    }).join("")}</div>`).join("");
    gaps += missing.length;
    return `<div class="cover-name">${esc(acctName(slug))}<span class="sr-only">: ${plural(own.length, "statement")}${missing.length ? `, missing ${esc(missing.join(", "))}` : ", none missing"}</span></div>${cells}`;
  }).join("");
  const bad = statements.some(needsCheck) || state.reviewItems.some((it) => it.account_slug && it.statement_month);
  box.innerHTML = `<div class="cover" style="grid-template-columns: auto repeat(${years.length}, max-content)">
      <span></span>${years.map((y) => `<span class="cover-year">${y}</span>`).join("")}${rows}</div>
    <p class="caption cover-key"><span><i class="cell"></i>Totals agree</span>${bad ? `<span><i class="cell check"></i>Not imported, or needs a check</span>` : ""}${gaps ? `<span><i class="cell gap"></i>No statement</span>` : ""}<span>One square for each month, January to December</span></p>`;
  // The newest months are the interesting ones on a narrow screen.
  box.firstElementChild.scrollLeft = box.firstElementChild.scrollWidth;
  return gaps;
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
      <td><code>${esc(r.pattern)}</code>${limits.map((l) => ` <span class="rule-limit">${esc(l)}</span>`).join("")}</td>
      <td><div class="rule-cat">${categoryIcon(r.category_id)}${esc(catName(r.category_id))}</div></td>
      <td class="rule-source">${esc(RULE_SOURCES[r.source] || r.source)}</td>
      <td class="num"><button class="btn btn-quiet del-rule" data-id="${esc(r.id)}" aria-label="Delete rule ${esc(r.pattern)}">Delete</button></td>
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
  btn.addEventListener("click", () => {
    if (btn.dataset.g !== state.granularity) go({ granularity: btn.dataset.g, period: convertPeriod(shownPeriod(), btn.dataset.g) });
  });
});
document.querySelectorAll("#trend-picker .seg").forEach((btn) => {
  btn.addEventListener("click", () => {
    state.trend = btn.dataset.view;
    renderTrendChart();
  });
});
$("ov-period").addEventListener("change", (e) => go({ period: e.target.value }));
$("tx-period").addEventListener("change", (e) => go({ period: e.target.value }));
function stepPeriod(delta) {
  const periods = state.summary?.available_periods || []; // newest first
  const next = periods[periods.indexOf(shownPeriod()) + delta];
  if (next) go({ period: next });
}
$("period-prev").addEventListener("click", () => stepPeriod(1));
$("period-next").addEventListener("click", () => stepPeriod(-1));

let chartWidth = 0;
new ResizeObserver(([entry]) => {
  const width = Math.round(entry.contentRect.width);
  if (width && width !== chartWidth && state.insights?.period) renderTrendChart();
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

$("cat-modal-cancel").addEventListener("click", () => $("category-modal").close());
$("category-modal").addEventListener("close", () => { catModalCallback = null; });
$("category-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const errEl = $("cat-form-error");
  errEl.classList.add("hidden");
  try {
    const res = await send("POST", "/api/categories", {
      name: $("cat-name-input").value.trim(), kind: $("cat-kind-input").value, color: newCategoryColor,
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

document.querySelectorAll(".btn-scan").forEach((btn) => btn.addEventListener("click", () => {
  btn.textContent = "Scanning…";
  attempt(async () => {
    const res = await send("POST", "/api/scan");
    await bootstrap();
    const parts = [`${plural(res.ingested, "new statement")}`];
    if (res.needs_review) parts.push(`${plural(res.needs_review, "file")} not imported`);
    toast(`Scan complete: ${parts.join(", ")}`, {
      actions: res.needs_review ? [{ label: "Show", run: () => go({ tab: "statements" }) }] : [],
    });
  }, btn).finally(() => { btn.textContent = "Scan inbox"; });
}));

const menu = $("more-menu");
document.addEventListener("click", (e) => {
  // The menu stays open after a choice of the appearance, so that the user can compare.
  const stays = [menu.querySelector("summary"), $("theme-picker")];
  if (menu.open && !(e.target instanceof Node && stays.some((el) => el.contains(e.target)))) menu.open = false;
});
menu.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && menu.open) {
    menu.open = false;
    menu.querySelector("summary").focus();
  }
});
// Each browser keeps its own choice. "system" follows the device, and CSS does the rest.
function setTheme(choice) {
  const theme = ["light", "dark"].includes(choice) ? choice : "system";
  document.documentElement.dataset.theme = theme;
  $("theme-picker").querySelectorAll(".seg").forEach((b) => {
    b.classList.toggle("active", b.dataset.themeChoice === theme);
    b.setAttribute("aria-pressed", String(b.dataset.themeChoice === theme));
  });
  return theme;
}
setTheme(document.documentElement.dataset.theme);
$("theme-picker").querySelectorAll(".seg").forEach((b) => b.addEventListener("click", () => {
  const theme = setTheme(b.dataset.themeChoice);
  try { localStorage.setItem(THEME_KEY, theme); } catch {}
}));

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
