import { state } from "./state.js";
import { onClick } from "./actions.js";
import { toast, keepFocus, escapeHtml, platformBadgeClass, safeUrl, timeAgo } from "./utils.js";
import { startSyncApi, fetchGlobalSearch, fetchRecent } from "./api.js";
import { initVideoHoverPreviews, openOverviewSlide } from "./gallery.js";
import { toastSyncError } from "./settings.js";
import { platforms, platformLabel } from "./platforms.js";
import { createFeed, feedOf } from "./feed.js";

let searchAbort = null;
let recentAbort = null;

export function computeCountdown() {
  if (state.autoSyncInterval <= 0 || !state.lastSyncTime) return null;
  const next = new Date(state.lastSyncTime).getTime() + state.autoSyncInterval * 3600000;
  const diff = next - Date.now();
  if (diff <= 0) return { due: true };
  const totalMin = Math.floor(diff / 60000);
  return { hours: Math.floor(totalMin / 60), minutes: totalMin % 60 };
}

export function updateAutoUpdateStatus() {
  const dot = document.getElementById("autoupdate-dot");
  const text = document.getElementById("autoupdate-text");
  if (!dot || !text) return;
  if (state.autoSyncInterval > 0) {
    dot.className = "w-2 h-2 bg-emerald-500 rounded-full animate-pulse";
    const cd = computeCountdown();
    text.textContent = cd === null ? `Every ${state.autoSyncInterval}h` : (cd.due ? "Syncing…" : `Next: ${cd.hours > 0 ? cd.hours + "h " : ""}${cd.minutes}m`);
  } else {
    dot.className = "w-2 h-2 bg-slate-400 rounded-full";
    text.textContent = "Auto-Sync: Off";
  }
}

export function startCountdownTicker() {
  if (state.countdownTicker) return;
  state.countdownTicker = setInterval(updateAutoUpdateStatus, 30000);
}

export function updateGlobalSyncBadge() {
  const badge = document.getElementById("global-sync-status");
  const dot = document.getElementById("global-status-dot");
  const text = document.getElementById("global-status-text");
  const dockDot = document.getElementById("dock-status-dot");
  if (!badge || !dot || !text) return;
  const running = state.cachedProgress.filter(t => t.status === "running" || t.status === "queued").length;
  const dotClass = running > 0 ? "w-2 h-2 rounded-full bg-[#ff9900] animate-pulse" : "w-2 h-2 rounded-full bg-emerald-500";
  dot.className = dotClass;
  if (dockDot) dockDot.className = dotClass;
  text.textContent = running > 0 ? `Syncing: ${running} active` : "Idle";
  badge.classList.toggle("text-brand", running > 0);
  badge.classList.toggle("border-[#ff9900]/30", running > 0);
}

export async function syncAll() {
  try {
    await startSyncApi("all");
    toast("Sync started for all targets.", "success", 2500);
  } catch (err) {
    toastSyncError(err, syncAll);
  }
}

async function syncPlatform(platform) {
  const targets = state.cachedProgress.filter(t => t.platform === platform && !t.paused);
  const results = await Promise.allSettled(targets.map(t => startSyncApi(t.username, false, platform)));
  const failed = results.find(r => r.status === "rejected");
  if (failed) toastSyncError(failed.reason, () => syncPlatform(platform));
  else toast(`Sync started for ${platformLabel(platform)}`, "success", 2500);
}

onClick({
  "sync-all": () => syncAll(),
  "sync-platform": (el) => syncPlatform(el.dataset.platform),
  "retry-search": () => renderGlobalSearchResults(state.query),
  "retry-overview": () => renderOverviewDashboard()
});

const PLATFORM_DOTS = { instagram: "bg-pink-400", twitter: "bg-sky-400", tiktok: "bg-zinc-200", youtube: "bg-red-400" };

// mediaCard is a tile from any target: the @handle, the one thing a tile can't show otherwise, gets the full width.
function mediaCard(f, { showCaption = true } = {}) {
  const fileUrl = escapeHtml(safeUrl(f.url));
  const thumbUrl = escapeHtml(safeUrl(f.thumbnail_url));
  const isVideo = f.type === "video";
  const captioned = showCaption && f.caption;
  return `
    <div class="group relative flex flex-col overflow-hidden rounded-xl border border-slate-200 dark:border-zinc-800/80 bg-white dark:bg-zinc-900 shadow-xs hover:border-[#ff9900]/50 transition-colors">
      <a class="gallery-item pswp-item block w-full relative aspect-square overflow-hidden bg-slate-100 dark:bg-zinc-950 video-preview-tile" href="${fileUrl}" title="${escapeHtml(f.filename)}"
         data-account="${escapeHtml(`${f.platform}/${f.username}`)}" data-filename="${escapeHtml(f.filename)}" data-date="${escapeHtml(f.date)}" data-caption="${escapeHtml(f.caption)}"
         ${isVideo ? `data-pswp-type="video" data-video-src="${fileUrl}"` : ""}>
        <img src="${thumbUrl}" alt="${escapeHtml(f.filename)}" loading="lazy" decoding="async" class="w-full h-full object-cover group-hover:scale-103 transition-transform duration-200 block"/>
        ${isVideo ? `<span class="absolute ${captioned ? "bottom-2" : "top-2"} right-2 z-20 w-6 h-6 rounded-full bg-black/65 text-white flex items-center justify-center" aria-label="Video"><svg viewBox="0 0 24 24" fill="currentColor" class="w-3 h-3"><path d="M8 5v14l11-7z"></path></svg></span>` : ""}
      </a>
      <a href="/?t=${encodeURIComponent(`${f.platform}/${f.username}`)}" data-action="select-target" data-username="${escapeHtml(f.username)}" data-platform="${escapeHtml(f.platform)}"
         class="absolute inset-x-0 ${captioned ? "top-0 bg-linear-to-b pt-2 pb-5" : "bottom-0 bg-linear-to-t pt-5 pb-2"} from-black/75 to-transparent px-2 z-20 flex items-center gap-1.5 text-xs font-semibold text-white hover:text-[#ff9900]">
        <span class="w-1.5 h-1.5 rounded-full flex-shrink-0 ${PLATFORM_DOTS[f.platform] || PLATFORM_DOTS.tiktok}"></span>
        <span class="truncate">@${escapeHtml(f.username)}</span>
      </a>
      ${captioned ? `<p class="p-2 border-t border-slate-100 dark:border-zinc-800/60 text-xs text-slate-600 dark:text-zinc-400 line-clamp-2 leading-relaxed">${escapeHtml(f.caption)}</p>` : ""}
    </div>`;
}

export async function renderGlobalSearchResults(query) {
  const container = document.getElementById("dashboard-empty");
  const q = (query || "").trim();
  if (!container || !q) return;

  container.innerHTML = `
    <div class="flex flex-col gap-4 py-8 items-center justify-center text-center">
      <div class="animate-spin rounded-full h-8 w-8 border-2 border-slate-200 dark:border-zinc-800 border-t-[#ff9900]"></div>
      <p class="text-xs font-semibold text-slate-500 dark:text-zinc-400">Searching the library for “${escapeHtml(q)}”…</p>
    </div>`;

  if (searchAbort) searchAbort.abort();
  searchAbort = new AbortController();
  try {
    const data = await fetchGlobalSearch(q, searchAbort.signal);
    const files = data.files || [];
    if (files.length === 0) {
      container.innerHTML = `
        <div class="flex flex-col items-center justify-center py-20 gap-3 text-slate-500 dark:text-zinc-400 text-center">
          <h3 class="text-sm font-bold text-slate-800 dark:text-zinc-200">Nothing matches “${escapeHtml(q)}”</h3>
          <p class="text-xs max-w-sm">${q.length < 2 ? "Type at least two characters." : "No file names, dates, captions or hashtags matched across your targets."}</p>
          <button data-action="clear-search" class="btn-link mt-2">Clear search</button>
        </div>`;
      openOverviewSlide();
      return;
    }
    const total = data.total_files || files.length;
    container.innerHTML = `
      <div class="flex flex-col gap-4">
        <div class="card flex justify-between items-center p-3.5">
          <div>
            <h2 class="text-xs font-bold uppercase tracking-wider">Search results</h2>
            <p class="text-xs text-slate-500 dark:text-zinc-400">${total > files.length ? `Showing newest <strong>${files.length}</strong> of ${total.toLocaleString()}` : `<strong>${files.length}</strong> files`} matching “<span class="text-brand font-semibold">${escapeHtml(q)}</span>”</p>
          </div>
          <button data-action="clear-search" class="tap text-xs font-bold text-rose-700 dark:text-rose-400 hover:underline px-3 py-1.5 cursor-pointer">Clear</button>
        </div>
        <div id="global-search-grid" class="pswp-gallery grid grid-cols-[repeat(auto-fill,minmax(min(10rem,42vw),1fr))] gap-3.5">
          ${files.map(f => mediaCard(f)).join("")}
        </div>
      </div>`;
    initVideoHoverPreviews(container);
    openOverviewSlide();
  } catch (err) {
    if (err.name === "AbortError") return;
    container.innerHTML = `<div class="py-12 text-center text-xs font-semibold text-rose-700 dark:text-rose-400">Search failed: ${escapeHtml(err.message)} <button data-action="retry-search" class="btn-link ml-1">Retry</button></div>`;
  }
}

// cookieHealth summarises a platform's saved session for the overview; platforms without targets are skipped.
export function cookieHealth(platform) {
  return cookieHealthFor(platform, state.cookieStatus?.[platform]);
}

export function cookieHealthFor(platform, st) {
  if (!st) return null;
  if (!st.set) return { tone: "muted", text: "No cookies saved" };
  if (st.error) return { tone: "bad", text: "Unreadable cookie file" };
  if (st.missing?.length) return { tone: "bad", text: `Missing ${st.missing.join(", ")}` };
  if (st.expired) return { tone: "bad", text: `Expired ${new Date(st.expires).toLocaleDateString()}` };
  if (st.expires) {
    const days = Math.floor((new Date(st.expires) - Date.now()) / 86400000);
    return { tone: days < 14 ? "warn" : "ok", text: `Valid until ${new Date(st.expires).toLocaleDateString()}` };
  }
  return { tone: "ok", text: `${st.count} cookies saved` };
}

// sessionPills shows one pill per platform in use: just the name while the session is fine, the problem when it isn't.
function sessionPills() {
  const used = platforms.map(p => p.name).filter(p => state.cachedProgress.some(t => t.platform === p));
  if (!used.length) return "";
  const tones = {
    ok: "bg-emerald-50 text-emerald-700 border-emerald-200 dark:bg-emerald-950/50 dark:text-emerald-300 dark:border-emerald-900",
    warn: "bg-amber-50 text-amber-700 border-amber-200 dark:bg-amber-950/50 dark:text-amber-300 dark:border-amber-900",
    bad: "bg-rose-50 text-rose-700 border-rose-200 dark:bg-rose-950/50 dark:text-rose-300 dark:border-rose-900",
    muted: "bg-slate-100 text-slate-600 border-slate-200 dark:bg-zinc-800 dark:text-zinc-400 dark:border-zinc-700"
  };
  const pills = used.map(p => {
    const h = cookieHealth(p) || { tone: "muted", text: "Loading…" };
    const authErrors = state.cachedProgress.filter(t => t.platform === p && t.auth_error).length;
    const tone = authErrors ? "bad" : h.tone;
    const text = authErrors ? `${authErrors} target${authErrors > 1 ? "s" : ""} without a session, update cookies` : h.text;
    const label = tone === "ok" ? platformLabel(p) : `${platformLabel(p)} · ${text}`;
    return `<button data-action="fix-cookies" data-platform="${p}" title="${escapeHtml(text)}" class="tap text-xs font-semibold px-2.5 py-1 rounded-full border cursor-pointer hover:brightness-110 ${tones[tone]}">${escapeHtml(label)}</button>`;
  }).join("");
  return `<div class="flex items-center gap-2 flex-wrap"><span class="text-xs font-semibold text-slate-500 dark:text-zinc-400">Sessions</span>${pills}</div>`;
}

// stalePlatforms lists the platforms where no target finished a sync for a day; a daily round may run a few hours late.
export function stalePlatforms(targets, intervalHours, now = Date.now()) {
  const limit = Math.max(24, intervalHours + 6) * 3600000;
  return platforms.flatMap(({ name }) => {
    const used = targets.filter(t => t.platform === name && !t.paused);
    const failed = used.find(t => t.auth_error) || used.find(t => t.error);
    const last = Math.max(0, ...used.map(t => new Date(t.last_success).getTime() || 0));
    if (!used.length || now - last < limit || (!failed && last === 0)) return [];
    return [{ name, last, auth: Boolean(failed?.auth_error), username: failed?.username || "", reason: failed?.error || "", syncing: used.some(t => t.status === "running" || t.status === "queued") }];
  });
}

function staleNotices() {
  return stalePlatforms(state.cachedProgress, state.autoSyncInterval).map(s => {
    const label = escapeHtml(platformLabel(s.name));
    const since = s.last ? `has not synced since ${escapeHtml(new Date(s.last).toLocaleString())}` : "has never synced";
    const reason = s.reason || (s.auth ? "The platform rejected the saved session." : (state.autoSyncInterval > 0 ? "No sync has finished since then." : "Auto-sync is off."));
    const button = s.syncing
      ? '<button class="btn btn-secondary" disabled>Syncing…</button>'
      : s.auth
        ? `<button data-action="fix-cookies" data-platform="${s.name}" data-username="${escapeHtml(s.username)}" class="btn btn-primary">Update cookies</button>`
        : `<button data-action="sync-platform" data-platform="${s.name}" class="btn btn-primary">Sync now</button>`;
    return `
      <div role="status" class="card px-4 py-3 flex items-center justify-between gap-4 flex-wrap text-sm">
        <div class="min-w-0">
          <p class="font-semibold text-rose-700 dark:text-rose-400">${label} ${since}</p>
          <p class="text-xs text-slate-500 dark:text-zinc-400 break-words">${escapeHtml(reason)}</p>
        </div>
        ${button}
      </div>`;
  }).join("");
}

let lastRecentSig = "";

async function loadRecentStrip() {
  const grid = document.getElementById("recent-grid");
  if (!grid) return;
  const sig = state.cachedProgress.map(t => `${t.platform}/${t.username}:${t.media_count || 0}`).join("|");
  if (sig === lastRecentSig && grid.querySelector(".gallery-item")) return;
  if (recentAbort) recentAbort.abort();
  recentAbort = new AbortController();
  try {
    const { files } = await fetchRecent({ limit: 24 }, recentAbort.signal);
    if (!grid.isConnected) return;
    const section = document.getElementById("recent-section");
    if (!files.length) {
      lastRecentSig = sig;
      section?.classList.add("hidden");
      openOverviewSlide();
      return;
    }
    lastRecentSig = sig;
    grid.innerHTML = files.map(f => mediaCard(f, { showCaption: false })).join("");
    // two full rows, never a ragged third: the column count follows the window width
    const cols = getComputedStyle(grid).gridTemplateColumns.split(" ").length;
    [...grid.children].slice(cols * 2).forEach(el => el.remove());
    initVideoHoverPreviews(grid);
    openOverviewSlide();
  } catch (err) {
    if (err.name !== "AbortError") grid.innerHTML = `<p class="col-span-full text-xs text-rose-700 dark:text-rose-400">Could not load recent files: ${escapeHtml(err.message)} <button data-action="retry-overview" class="btn-link ml-1">Retry</button></p>`;
  }
}

const FEEDS = { new: "New from the last sync", recent: "Recently downloaded" };
const FEED_PAGE = 60;

const mediaCounts = () => state.cachedProgress.map(t => `${t.platform}/${t.username}:${t.media_count || 0}:${t.new_count || 0}`).join("|");
const feedItem = (f) => ({ ...f, html: mediaCard(f, { showCaption: false }) });

async function renderMediaFeed(container) {
  const kind = state.feed;
  const counts = mediaCounts();
  let grid = document.getElementById("media-feed");
  if (grid?.dataset.feed !== kind) {
    document.title = `${FEEDS[kind]} · IdolHub`;
    container.innerHTML = `
      <div class="flex items-center justify-between gap-3 flex-wrap">
        <h1 class="text-base font-bold">${FEEDS[kind]}</h1>
        <div class="seg" role="group" aria-label="Media list">
          <button data-action="open-feed" data-feed="new" aria-pressed="${kind === "new"}">New</button>
          <button data-action="open-feed" data-feed="recent" aria-pressed="${kind === "recent"}">Recent</button>
        </div>
      </div>
      <p id="media-feed-note" class="text-xs text-slate-600 dark:text-zinc-400" role="status">Loading media…</p>
      <div id="media-feed" data-feed="${kind}" class="pswp-gallery grid grid-cols-[repeat(auto-fill,minmax(min(10rem,42vw),1fr))] gap-3"></div>`;
    grid = document.getElementById("media-feed");
    createFeed(grid, { loadMore: () => loadFeedPage(grid), onDraw: initVideoHoverPreviews });
  } else if (grid.dataset.counts === counts || document.getElementById("workspace-scroll-area").scrollTop > 0) {
    return;
  }
  grid.dataset.counts = counts;
  const note = document.getElementById("media-feed-note");
  try {
    const { files, more } = await fetchRecent(feedParams(kind, 0));
    if (!grid.isConnected) return;
    feedOf(grid).set(files.map(feedItem), more);
    openOverviewSlide();
    note.textContent = files.length ? "" : (kind === "new" ? "The last sync added no files." : "Nothing downloaded yet.");
    note.classList.toggle("hidden", files.length > 0);
  } catch (err) {
    grid.dataset.counts = "";
    note.classList.remove("hidden");
    note.textContent = `Could not load media: ${err.message}`;
  }
}

const feedParams = (kind, offset) => ({ limit: FEED_PAGE, offset, ...(kind === "new" && { new: 1 }) });

async function loadFeedPage(grid) {
  const { items } = feedOf(grid);
  const seen = new Set(items.map(i => i.url));
  for (let offset = items.length; ; offset += FEED_PAGE) {
    const { files, more } = await fetchRecent(feedParams(grid.dataset.feed, offset));
    // a sync can shift the pages, so a file may come twice
    const fresh = files.filter(f => !seen.has(f.url));
    if (fresh.length || !more) return { items: fresh.map(feedItem), more };
  }
}

export function renderOverviewDashboard() {
  const container = document.getElementById("dashboard-empty");
  if (!container || state.target || state.query) return;

  if (state.cachedProgress.length === 0) {
    container.innerHTML = `
      <div class="flex-1 flex flex-col items-center justify-center py-24 gap-4 text-slate-500 dark:text-zinc-400 text-center">
        <h3 class="text-sm font-bold text-slate-800 dark:text-zinc-200">No Target Accounts Configured</h3>
        <p class="text-xs max-w-sm">Add ${escapeHtml(new Intl.ListFormat("en", { type: "disjunction" }).format(platforms.map(p => p.label)))} accounts to begin automatic media archiving.</p>
        <button data-action="open-add" class="btn btn-primary mt-2">Add First Target</button>
      </div>`;
    return;
  }

  if (state.feed) {
    renderMediaFeed(container);
    return;
  }

  const totalFiles = state.cachedProgress.reduce((sum, t) => sum + (t.media_count || 0), 0);
  const newFiles = state.cachedProgress.reduce((sum, t) => sum + (t.new_count || 0), 0);
  const failing = state.cachedProgress.filter(t => t.status === "failed" || t.auth_error).length;
  const cd = computeCountdown();
  const countdownText = cd === null ? "Disabled" : (cd.due ? "Running" : `${cd.hours > 0 ? cd.hours + "h " : ""}${cd.minutes}m`);
  const lastSyncStr = state.lastSyncTime && !state.lastSyncTime.startsWith("0001") ? timeAgo(state.lastSyncTime) || "just now" : "Never";

  const statusBadge = (t) => {
    const map = {
      running: ["RUNNING", "bg-amber-500/10 text-brand border-[#ff9900]/30"],
      queued: ["QUEUED", "bg-amber-500/10 text-amber-800 border-amber-500/30"],
      completed: ["DONE", "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400 border-emerald-500/30"],
      failed: ["FAILED", "bg-rose-500/10 text-rose-700 dark:text-rose-400 border-rose-500/30"]
    };
    const [label, cls] = map[t.status] || ["IDLE", "bg-slate-100 dark:bg-zinc-800 text-slate-600 dark:text-zinc-400 border-slate-200 dark:border-zinc-700"];
    const pct = t.status === "running" ? ` ${t.progress || 0}%` : "";
    const paused = t.paused ? `<span class="ml-1.5 text-xs font-mono font-bold tracking-wider px-2 py-0.5 rounded border bg-amber-500/10 text-amber-800 dark:text-amber-400 border-amber-500/30" title="Skipped by auto-sync">PAUSED</span>` : "";
    return `<span class="text-xs font-mono font-bold tracking-wider px-2 py-0.5 rounded border ${cls}">${label}${pct}</span>${paused}`;
  };

  const rows = state.cachedProgress.map(t => {
    const running = t.status === "running" || t.status === "queued";
    const u = escapeHtml(t.username);
    const p = escapeHtml(t.platform);
    return `
      <tr class="hover:bg-slate-100/80 dark:hover:bg-zinc-800/80 transition-colors">
        <td class="px-5 py-3 whitespace-nowrap">
          <a href="/?t=${encodeURIComponent(`${t.platform}/${t.username}`)}" data-action="select-target" data-username="${u}" data-platform="${p}" class="flex items-center gap-2.5 group pointer-coarse:min-h-11">
            <span class="text-xs font-bold uppercase px-1.5 py-0.5 rounded border ${platformBadgeClass(t.platform)}">${p}</span>
            <span class="text-xs font-bold group-hover:text-brand transition-colors">@${u}</span>
          </a>
        </td>
        <td class="px-5 py-3 whitespace-nowrap">
          ${statusBadge(t)}
          ${t.auth_error ? `<button data-action="fix-cookies" data-username="${u}" data-platform="${p}" class="tap ml-2 text-xs text-rose-700 dark:text-rose-400 font-bold hover:underline cursor-pointer">Fix cookies</button>` : ""}
        </td>
        <td class="px-5 py-3 whitespace-nowrap text-xs text-slate-500 dark:text-zinc-400 font-mono">${timeAgo(t.updated_at) || "Never"}</td>
        <td class="px-5 py-3 whitespace-nowrap text-xs font-mono font-bold">
          ${(t.media_count || 0).toLocaleString()}
          ${t.new_count > 0 ? `<a href="/?t=${encodeURIComponent(`${t.platform}/${t.username}`)}" data-action="select-target" data-username="${u}" data-platform="${p}" class="tap ml-1.5 text-xs text-emerald-700 dark:text-emerald-400 hover:underline">+${t.new_count} new</a>` : ""}
        </td>
        <td class="px-5 py-3 whitespace-nowrap text-right">
          <button data-action="quick-sync" data-username="${u}" data-platform="${p}" class="btn btn-secondary py-1" ${running ? "disabled" : ""}>${running ? "Syncing…" : "Sync"}</button>
        </td>
      </tr>`;
  }).join("");

  const stat = (value, label) => `<span><span class="text-xl font-semibold font-mono text-slate-900 dark:text-zinc-100">${value}</span> <span class="text-slate-500 dark:text-zinc-400">${label}</span></span>`;

  keepFocus(container, () => { container.innerHTML = `
    ${staleNotices()}
    <section aria-label="Library status" class="card px-4 py-3 flex items-center justify-between gap-4 flex-wrap text-sm">
      <div class="flex items-baseline gap-x-7 gap-y-1 flex-wrap">
        ${stat(state.cachedProgress.length, "targets")}
        ${failing ? `<span class="font-semibold text-rose-700 dark:text-rose-400">${failing} failing</span>` : ""}
        ${stat(totalFiles.toLocaleString(), "files")}
        ${newFiles ? `<a href="/?view=new" data-action="open-feed" data-feed="new" class="tap font-semibold text-emerald-700 dark:text-emerald-400 underline underline-offset-4">+${newFiles.toLocaleString()} new</a>` : ""}
        <span class="text-slate-500 dark:text-zinc-400">Last sync <span class="font-semibold text-slate-900 dark:text-zinc-100">${lastSyncStr}</span></span>
        <span class="text-slate-500 dark:text-zinc-400">Next auto-sync <span class="font-semibold text-slate-900 dark:text-zinc-100">${cd === null || cd.due ? countdownText : `in ${countdownText}`}</span></span>
      </div>
      ${sessionPills()}
    </section>

    <section id="recent-section" class="flex flex-col gap-3">
      <div class="flex items-center justify-between gap-3">
        <h2 class="text-sm font-bold">Recently downloaded</h2>
        <a href="/?view=recent" data-action="open-feed" data-feed="recent" class="btn-link tap">See all</a>
      </div>
      <div id="recent-grid" class="pswp-gallery grid grid-cols-[repeat(auto-fill,minmax(min(8rem,28vw),1fr))] gap-3">
        ${Array.from({ length: 6 }, () => '<div class="aspect-square rounded-xl bg-slate-200/60 dark:bg-zinc-900 animate-pulse"></div>').join("")}
      </div>
    </section>

    <div class="card overflow-hidden flex flex-col">
      <div class="px-5 py-3.5 border-b border-slate-200 dark:border-zinc-800 flex justify-between items-center gap-3">
        <h2 class="text-sm font-bold">Targets</h2>
        <button data-action="sync-all" class="btn btn-primary">Sync All</button>
      </div>
      <div class="overflow-x-auto">
        <table class="min-w-full text-left">
          <thead class="text-xs font-semibold text-slate-500 dark:text-zinc-400">
            <tr><th class="px-5 py-2.5">Target</th><th class="px-5 py-2.5">Status</th><th class="px-5 py-2.5">Updated</th><th class="px-5 py-2.5">Files</th><th class="px-5 py-2.5 text-right">Action</th></tr>
          </thead>
          <tbody class="divide-y divide-slate-100 dark:divide-zinc-800/60">${rows}</tbody>
        </table>
      </div>
    </div>`; });
  loadRecentStrip();
}
