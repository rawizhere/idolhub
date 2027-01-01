import { state, targetKey, findTarget, activeTarget, filtersDirty } from "./state.js";
import { onClick } from "./actions.js";
import { toast, toastError, escapeHtml, safeUrl, confirmDialog, withLoading } from "./utils.js";
import { fetchGalleryMeta, fetchGalleryNames, fetchHTML, deleteMediaApi, checkZip, mediaExists } from "./api.js";
import { syncUrl, slideFromHash, setSlideHash, dropSlideHash, leaveSlide, ownsSlideEntry, adoptSlideEntry } from "./router.js";
import { loadProgress } from "./sse.js";
import { renderTargetSettings, confirmLeave } from "./target-settings.js";
import PhotoSwipeLightbox from "/static/vendor/photoswipe-lightbox.esm.min.js";

const $ = (id) => document.getElementById(id);
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

let metaAbort = null;
let pageAbort = null;
// bumped on every full re-render so late infinite-scroll responses for an old filter set are dropped
let generation = 0;
// true while the tiles on screen belong to the previous render
let tilesStale = false;

/* ---------- target + rendering ---------- */

// showTarget switches the gallery to a target. route carries filters from the URL; without it a new target starts unfiltered.
export async function showTarget(target, route = null) {
  const changed = !state.target || targetKey(state.target) !== targetKey(target);
  state.target = { platform: target.platform, username: target.username };

  if (route) {
    state.view = route.view;
    state.filter = route.filter;
    state.query = route.query;
    state.sortAsc = route.sortAsc;
    state.years = new Set(route.years);
    state.months = new Set(route.months);
    state.tags = new Set(route.tags);
  } else if (changed) {
    resetFilterState();
  }

  if (changed || !state.galleryMeta) {
    setSelecting(false);
    state.galleryMeta = null;
    showGalleryState("loading");
    if (metaAbort) metaAbort.abort();
    metaAbort = new AbortController();
    try {
      state.galleryMeta = await fetchGalleryMeta(target.platform, target.username, metaAbort.signal);
    } catch (err) {
      if (err.name === "AbortError") return;
      if (state.view !== "settings") {
        syncFilterUI();
        showNotice(`Could not load this gallery: ${err.message}`, "retry-gallery", "Retry");
        return;
      }
    }
  }

  const meta = state.galleryMeta;
  if (state.view === "posts" && !meta.post_count) state.view = "grid";
  syncFilterUI();
  if (state.view === "settings") {
    await showTargetSettings();
    return;
  }
  if (!meta.file_count && !meta.post_count) {
    showNothingDownloaded();
    return;
  }
  await renderGallery();
}

async function showTargetSettings() {
  const target = state.target;
  showGalleryState("loading");
  try {
    await renderTargetSettings();
    if (state.target === target && state.view === "settings") showGalleryState("settings");
  } catch (err) {
    if (state.target === target && state.view === "settings") {
      showNotice(`Could not load the target settings: ${err.message}`, "retry-gallery", "Retry");
    }
  }
}

export async function refreshMeta() {
  if (!state.target) return;
  try {
    state.galleryMeta = await fetchGalleryMeta(state.target.platform, state.target.username);
    syncFilterUI();
  } catch (_) {}
}

function resetFilterState() {
  state.view = "grid";
  state.filter = "all";
  state.query = "";
  state.sortAsc = false;
  state.years = new Set();
  state.months = new Set();
  state.tags = new Set();
}

function showGalleryState(view) {
  const grid = $("lg-container");
  const posts = $("gallery-posts-list");
  const show = (el, on, display = "flex") => {
    el.classList.toggle("hidden", !on);
    if (display === "flex") el.classList.toggle("flex", on);
  };
  show($("target-settings"), view === "settings");
  show($("gallery-loading"), view === "loading");
  show($("gallery-empty"), view === "empty");
  grid.classList.toggle("hidden", !(view === "content" && state.view === "grid"));
  show(posts, view === "content" && state.view === "posts");
}

function showNotice(text, action, label) {
  $("gallery-empty-text").textContent = text;
  const btn = $("gallery-empty-action");
  btn.textContent = label;
  btn.dataset.action = action;
  btn.dataset.platform = state.target.platform;
  btn.dataset.username = state.target.username;
  showGalleryState("empty");
}

function showNothingDownloaded() {
  if (activeTarget()?.auth_error) showNotice("Nothing downloaded for this target yet. It has no working session.", "fix-cookies", "Fix cookies");
  else showNotice("Nothing downloaded for this target yet.", "sync-active", "Sync now");
}

const galleryBase = (t) => `/gallery/${encodeURIComponent(t.platform)}/${encodeURIComponent(t.username)}`;

function filterParams() {
  const p = new URLSearchParams({
    sort: state.sortAsc ? "asc" : "desc",
    q: state.query,
    year: state.years.size ? [...state.years].join(",") : "all",
    month: state.months.size ? [...state.months].join(",") : "all",
    tags: state.tags.size ? [...state.tags].join(",") : "all"
  });
  if (state.view !== "posts") p.set("filter", state.filter);
  return p;
}

function pageUrl(file) {
  const p = filterParams();
  if (file) p.set("file", file);
  return `${galleryBase(state.target)}${state.view === "posts" ? "/posts/page/1" : ""}?${p}`;
}

// renderGallery loads the first page, or every page up to the file that the URL links to or upTo names.
export async function renderGallery(upTo = "") {
  if (!state.target || !state.galleryMeta || state.view === "settings") return;
  generation++;
  tilesStale = true;
  if (selectionScope !== filterScope()) {
    selectionScope = filterScope();
    clearSelection();
  }
  const container = state.view === "grid" ? $("lg-container") : $("gallery-posts-list");
  if (pageAbort) pageAbort.abort();
  pageAbort = new AbortController();
  const gen = generation;
  try {
    const html = await fetchHTML(pageUrl(slideFromHash() || upTo), pageAbort.signal);
    if (gen !== generation) return;
    container.innerHTML = html;
    tilesStale = false;
    if (container.querySelector(".gallery-item, .post-card")) {
      showGalleryState("content");
      afterInsert(container);
    } else if (filtersDirty()) {
      showNotice("No media matches your filters.", "reset-filters", "Clear filters");
    } else {
      showNothingDownloaded();
    }
    openLinkedSlide(container);
  } catch (err) {
    if (err.name === "AbortError") return;
    container.replaceChildren();
    tilesStale = false;
    showNotice(`Could not load this gallery: ${err.message}`, "retry-gallery", "Retry");
  }
}

const dayLabel = new Intl.DateTimeFormat("en-US", { year: "numeric", month: "long", day: "numeric", timeZone: "UTC" });

// labelDays heads each run of same-day tiles with its date. When startFrom is passed (infinite scroll append),
// only newly inserted items are walked.
function labelDays(grid, startFrom = null) {
  if (!state.groupByDay) {
    grid.querySelectorAll(".day-header").forEach(h => h.remove());
    return;
  }
  grid.querySelectorAll(".day-header").forEach(h => {
    if (!h.nextElementSibling?.classList.contains("gallery-item")) h.remove();
  });
  let prev = null;
  let item = startFrom;
  if (item) {
    let cursor = item.previousElementSibling;
    while (cursor && !cursor.classList.contains("gallery-item")) cursor = cursor.previousElementSibling;
    if (cursor) prev = cursor.dataset.date || "";
  } else {
    item = grid.firstElementChild;
  }
  for (; item; item = item.nextElementSibling) {
    if (!item.classList.contains("gallery-item")) continue;
    const date = item.dataset.date || "";
    if (date !== prev && !item.previousElementSibling?.classList.contains("day-header")) {
      const d = new Date(`${date}T00:00:00Z`);
      const h = document.createElement("h3");
      h.className = "day-header col-span-full text-sm font-bold pt-3 pb-1.5 border-b border-slate-200 dark:border-zinc-800 first:pt-0";
      h.textContent = isNaN(d) ? "Undated" : dayLabel.format(d);
      item.before(h);
    }
    prev = date;
  }
}

function afterInsert(container, startFrom = null) {
  if (container.id === "lg-container") labelDays(container, startFrom);
  container.querySelectorAll("[data-next-url]").forEach(s => scrollObserver.observe(s));
  initVideoHoverPreviews(container);
  if (state.selecting) markSelected(container);
  const pswp = openViewer();
  if (pswp?.options.dataSource.gallery === container) extendViewer(pswp);
}

/* ---------- infinite scroll ---------- */

const scrollObserver = new IntersectionObserver((entries) => {
  entries.forEach(e => { if (e.isIntersecting) loadNext(e.target); });
}, { rootMargin: "800px 0px" });

function showLoadError(sentinel, message) {
  const [spinner, error, button] = sentinel.children;
  spinner.classList.toggle("hidden", Boolean(message));
  error.classList.toggle("hidden", !message);
  error.textContent = message;
  button.textContent = message ? "Retry" : "Load more";
}

const pageLoads = new WeakMap();

function loadNext(sentinel) {
  if (!pageLoads.has(sentinel)) pageLoads.set(sentinel, loadPage(sentinel));
  return pageLoads.get(sentinel);
}

async function loadPage(sentinel) {
  scrollObserver.unobserve(sentinel);
  showLoadError(sentinel, "");
  const gen = generation;
  try {
    const html = await fetchHTML(sentinel.dataset.nextUrl);
    if (gen !== generation || !sentinel.isConnected) {
      pageLoads.delete(sentinel);
      return "stale";
    }
    const parent = sentinel.parentElement;
    const tpl = document.createElement("template");
    tpl.innerHTML = html;
    const firstNew = tpl.content.firstElementChild;
    sentinel.replaceWith(tpl.content);
    afterInsert(parent, firstNew);
    return "loaded";
  } catch (err) {
    pageLoads.delete(sentinel);
    showLoadError(sentinel, `Could not load more: ${err.message}`);
    return "failed";
  }
}

/* ---------- filter UI ---------- */

function setPressed(el, on) {
  if (el) el.setAttribute("aria-pressed", on ? "true" : "false");
}

export function syncFilterUI() {
  const meta = state.galleryMeta || {};
  const isGrid = state.view === "grid";

  document.querySelectorAll("#gallery-view-tabs [data-view]").forEach(b => setPressed(b, b.dataset.view === state.view));
  $("tab-posts").classList.toggle("hidden", !meta.post_count);

  document.querySelectorAll("[data-gallery-only]").forEach(el => el.classList.toggle("hidden", state.view === "settings"));
  const typePills = $("media-type-pills");
  typePills.classList.toggle("hidden", !isGrid);
  typePills.querySelectorAll("[data-filter]").forEach(b => setPressed(b, b.dataset.filter === state.filter));

  // dates
  const dateCount = state.years.size + state.months.size;
  $("date-filter-label").textContent = dateCount ? `Dates (${dateCount})` : "Dates";
  setPressed($("btn-date-filter"), dateCount > 0);
  const years = meta.years || [];
  $("year-dropdown-list").innerHTML = years.length
    ? years.map(y => `<button type="button" class="pill" data-action="toggle-year" data-value="${escapeHtml(y)}" aria-pressed="${state.years.has(y)}">${escapeHtml(y)}</button>`).join("")
    : `<span class="text-xs text-slate-400">No dated media</span>`;
  $("month-dropdown-list").innerHTML = MONTHS.map((name, i) => {
    const v = String(i + 1).padStart(2, "0");
    return `<button type="button" class="pill justify-center" data-action="toggle-month" data-value="${v}" aria-pressed="${state.months.has(v)}">${name}</button>`;
  }).join("");

  // hashtags
  const tags = meta.hashtags || [];
  const tagBtn = $("btn-hashtag-filter");
  tagBtn.classList.toggle("hidden", tags.length === 0);
  $("hashtag-filter-label").textContent = state.tags.size ? `#tags (${state.tags.size})` : "#tags";
  setPressed(tagBtn, state.tags.size > 0);
  $("hashtag-dropdown").innerHTML = tags.map(t => `
    <button type="button" class="menu-item ${state.tags.has(t.tag) ? "bg-[#ff9900]/15" : ""}" data-action="toggle-tag" data-value="${escapeHtml(t.tag)}" aria-pressed="${state.tags.has(t.tag)}">
      <span class="w-3.5 h-3.5 rounded border flex items-center justify-center text-xs ${state.tags.has(t.tag) ? "bg-[#ff9900] border-[#ff9900] text-black" : "border-slate-300 dark:border-zinc-600"}">${state.tags.has(t.tag) ? "✓" : ""}</span>
      <span class="truncate flex-1">${escapeHtml(t.tag)}</span>
      <span class="text-xs bg-slate-100 dark:bg-zinc-800 text-slate-500 px-1.5 rounded-full">${t.count}</span>
    </button>`).join("");

  // sort
  $("sort-order-label").textContent = state.sortAsc ? "Oldest" : "Newest";
  $("sort-order-icon").style.transform = state.sortAsc ? "rotate(180deg)" : "";
  setPressed($("btn-sort-toggle"), state.sortAsc);

  $("btn-select-mode").classList.toggle("hidden", !isGrid);
  setPressed($("btn-select-mode"), state.selecting);
  setPressed($("btn-density-toggle"), state.gridDensity === "compact");
  setPressed($("btn-day-groups"), state.groupByDay);
  document.body.classList.toggle("show-tile-dates", !state.groupByDay);
  $("btn-reset-filters").classList.toggle("hidden", !filtersDirty());

  const grid = $("lg-container");
  grid.classList.toggle("density-compact", state.gridDensity === "compact");
  grid.classList.toggle("density-relaxed", state.gridDensity !== "compact");
}

// filtersChanged re-renders after any filter tweak and records it in the URL without a history entry.
function filtersChanged() {
  syncFilterUI();
  syncUrl();
  renderGallery();
}

export async function setView(view, { push = true } = {}) {
  if (view === state.view || (view === "posts" && !state.galleryMeta?.post_count)) return;
  if (state.view === "settings" && !(await confirmLeave())) return;
  state.view = view;
  if (view !== "grid") setSelecting(false);
  syncFilterUI();
  syncUrl({ push });
  if (view === "settings") {
    showTargetSettings();
    return;
  }
  if (!state.galleryMeta) {
    showTarget(state.target);
    return;
  }
  showGalleryState("loading");
  renderGallery();
}

export function setQuery(q) {
  state.query = q;
  filtersChanged();
}

function toggleIn(set, value) {
  if (set.has(value)) set.delete(value);
  else set.add(value);
}

function clearFilters() {
  const view = state.view;
  resetFilterState();
  state.view = view;
  const input = $("search-input");
  if (input) input.value = "";
  $("search-clear")?.classList.add("hidden");
}

export function resetFilters() {
  clearFilters();
  filtersChanged();
}

onClick({
  "view": (el) => {
    document.querySelectorAll("[popover]:popover-open").forEach(p => p.hidePopover());
    setView(el.dataset.view);
  },
  "type-filter": (el) => { state.filter = el.dataset.filter; filtersChanged(); },
  "toggle-sort": () => { state.sortAsc = !state.sortAsc; filtersChanged(); },
  "toggle-year": (el) => { toggleIn(state.years, el.dataset.value); filtersChanged(); },
  "toggle-month": (el) => { toggleIn(state.months, el.dataset.value); filtersChanged(); },
  "toggle-tag": (el) => { toggleIn(state.tags, el.dataset.value); filtersChanged(); },
  "clear-dates": () => { state.years.clear(); state.months.clear(); filtersChanged(); },
  "reset-filters": resetFilters,
  "retry-gallery": () => showTarget(state.target),
  "show-linked-file": () => {
    const file = slideFromHash();
    clearFilters();
    state.view = "grid";
    syncUrl();
    if (!slideFromHash()) setSlideHash(file);
    syncFilterUI();
    renderGallery();
  },
  "leave-linked-file": () => { dropSlideHash(); renderGallery(); },
  "toggle-density": () => {
    state.gridDensity = state.gridDensity === "relaxed" ? "compact" : "relaxed";
    try { localStorage.setItem("idolhub-density", state.gridDensity); } catch (_) {}
    syncFilterUI();
  },
  "toggle-day-groups": () => {
    state.groupByDay = !state.groupByDay;
    try { localStorage.setItem("idolhub-day-groups", state.groupByDay ? "on" : "off"); } catch (_) {}
    syncFilterUI();
    const grid = $("lg-container");
    if (grid) labelDays(grid);
  },
  "load-more": (el) => loadNext(el.closest("[data-next-url]")),
  "toggle-select": () => setSelecting(!state.selecting),
  "select-all": (el) => withLoading(el, selectAll),
  "download-selected": (el) => withLoading(el, downloadSelected),
  "delete-selected": (el) => withLoading(el, deleteSelected)
});

/* ---------- selection ---------- */

let anchorItem = null;
let selectionScope = "";

// the filters a selection was made under; the order does not change which files match
function filterScope() {
  const p = filterParams();
  p.delete("sort");
  return `${targetKey(state.target)}?${p}`;
}

function clearSelection() {
  state.selected.clear();
  anchorItem = null;
  markSelected($("lg-container"));
}

export function setSelecting(on) {
  state.selecting = on;
  if (on) stopHoverPreview(activePreview);
  $("lg-container").classList.toggle("selecting", on);
  if (on) markSelected($("lg-container"));
  else clearSelection();
  setPressed($("btn-select-mode"), on);
}

function markSelected(container) {
  container.querySelectorAll(".gallery-item").forEach(i => i.classList.toggle("is-selected", state.selected.has(i.dataset.filename)));
  const bar = $("selection-bar");
  bar.classList.toggle("hidden", !state.selecting);
  bar.classList.toggle("flex", state.selecting);
  $("selection-count").textContent = state.selected.size.toLocaleString();
}

function selectItem(item, range) {
  if (tilesStale) return;
  const items = [...$("lg-container").querySelectorAll(".gallery-item")];
  if (range && anchorItem && anchorItem.isConnected) {
    const [a, b] = [items.indexOf(anchorItem), items.indexOf(item)].sort((x, y) => x - y);
    items.slice(a, b + 1).forEach(i => state.selected.add(i.dataset.filename));
  } else {
    toggleIn(state.selected, item.dataset.filename);
    anchorItem = item;
  }
  markSelected($("lg-container"));
}

async function selectAll() {
  if (!state.selecting) return;
  const scope = filterScope();
  try {
    const files = await fetchGalleryNames(`${galleryBase(state.target)}/names?${filterParams()}`);
    if (!state.selecting || scope !== filterScope()) return;
    state.selected = new Set(files);
    markSelected($("lg-container"));
    toast(`Selected all ${countFiles(files.length)}${filtersDirty() ? " that match the filters" : ""}`, "info");
  } catch (err) {
    toastError(`Could not select all files: ${err.message}`, "Retry", selectAll);
  }
}

const countFiles = (n) => `${n.toLocaleString()} file${n === 1 ? "" : "s"}`;

async function downloadSelected() {
  const files = [...state.selected];
  if (!files.length) { toast("Select some files first", "info"); return; }
  await downloadFiles(state.target, files);
}

async function downloadFiles(target, files) {
  const fields = { ...target, files: files.join(",") };
  try {
    await checkZip(fields);
  } catch (err) {
    const unreadable = new Set(err.files);
    const rest = err.files ? files.filter(f => !unreadable.has(f)) : [];
    if (rest.length) toastError(err.message, "Download the rest", () => downloadFiles(target, rest));
    else toastError(`Could not prepare the ZIP: ${err.message}`, "Retry", () => downloadFiles(target, files));
    return;
  }
  const form = document.createElement("form");
  form.method = "POST";
  form.action = "/api/media/zip";
  form.hidden = true;
  for (const [name, value] of Object.entries(fields)) {
    const input = document.createElement("input");
    input.type = "hidden";
    input.name = name;
    input.value = value;
    form.appendChild(input);
  }
  document.body.appendChild(form);
  form.submit();
  form.remove();
  toast(`Preparing ZIP of ${countFiles(files.length)}…`, "info", 2500);
}

async function deleteSelected() {
  const files = [...state.selected];
  if (!files.length) { toast("Select some files first", "info"); return; }
  await confirmDelete(state.target, files);
}

async function confirmDelete(target, files) {
  const ok = await confirmDialog({
    title: `Delete ${countFiles(files.length)}`,
    message: `The selected files of @${target.username} and their thumbnails are removed from disk. A full resync may download them again.`,
    confirmText: `Delete ${countFiles(files.length)}`,
    tone: "danger"
  });
  if (ok) await deleteFiles(target, files);
  else if (ok === null) toastError(`${countFiles(files.length)} of @${target.username} not deleted: another confirmation was open.`, "Retry", () => retryDelete(target, files));
}

async function deleteFiles(target, files) {
  let problem = "";
  try {
    const res = await deleteMediaApi(target.platform, target.username, files);
    if (res.failed) problem = `${countFiles(res.failed)} could not be removed`;
    else toast(`Deleted ${countFiles(res.deleted)}`, "success");
  } catch (err) {
    problem = err.message;
  }
  if (problem) toastError(`Delete failed: ${problem}`, "Retry", () => retryDelete(target, files));
  loadProgress();
  dropDeletedTiles(target, problem ? await findDeletedFiles(target, files).catch(() => new Set()) : new Set(files));
}

async function retryDelete(target, files) {
  let gone;
  try {
    gone = await findDeletedFiles(target, files);
  } catch (err) {
    toastError(`Could not check which files are left: ${err.message}`, "Retry", () => retryDelete(target, files));
    return;
  }
  dropDeletedTiles(target, gone);
  const left = files.filter(f => !gone.has(f));
  if (left.length) await confirmDelete(target, left);
  else toast("These files are already deleted.", "info");
}

async function findDeletedFiles(target, files) {
  const left = new Set(await fetchGalleryNames(`${galleryBase(target)}/names`));
  return new Set(files.filter(f => !left.has(f)));
}

function dropDeletedTiles(target, gone) {
  if (!gone.size || !state.target || targetKey(state.target) !== targetKey(target)) return;
  gone.forEach(f => state.selected.delete(f));
  if (!state.selected.size) setSelecting(false);
  markSelected($("lg-container"));
  refreshMeta();
  const lastTile = [...$("lg-container").querySelectorAll(".gallery-item")].findLast(i => !gone.has(i.dataset.filename));
  renderGallery(lastTile?.dataset.filename);
}

/* ---------- lightbox ---------- */

const ICONS = {
  download: '<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/>',
  source: '<path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/><polyline points="15 3 21 3 21 9"/><line x1="10" y1="14" x2="21" y2="3"/>'
};
const toolbarIcon = (name) => `<svg viewBox="0 0 24 24" width="22" height="22" style="fill:none;stroke:#fff;stroke-width:2;stroke-linecap:round;stroke-linejoin:round">${ICONS[name]}</svg>`;

const lightbox = new PhotoSwipeLightbox({
  children: "a.pswp-item",
  showHideAnimationType: "none",
  bgOpacity: 0.92,
  pswpModule: () => import("/static/vendor/photoswipe.esm.min.js").catch(err => {
    leaveSlide();
    toastError("Could not load the viewer.", "Reload the page", () => location.reload());
    throw err;
  })
});

function addItemData(lb) {
  lb.addFilter("domItemData", (itemData, element, linkEl) => {
    const el = linkEl || element;
    const img = el.querySelector("img");
    if (img) {
      itemData.msrc = img.src;
      if (img.naturalWidth && img.naturalHeight) {
        itemData.w = img.naturalWidth * 2;
        itemData.h = img.naturalHeight * 2;
      }
    }
    if (!itemData.w || !itemData.h) {
      itemData.w = 1920;
      itemData.h = 1080;
    }
    itemData.slideId = slideId(el);
    itemData.caption = el.dataset.caption || "";
    itemData.date = el.dataset.date || "";
    itemData.source = safeUrl(el.dataset.source);
    return itemData;
  });

  lb.addFilter("itemData", (itemData) => {
    if (itemData.type === "video" && itemData.src) {
      itemData.w = 1920;
      itemData.h = 1080;
      const src = escapeHtml(itemData.src);
      itemData.html = `
        <div class="pswp-video-container" style="display:flex;flex-direction:column;align-items:center;justify-content:center;width:100%;height:100%;padding:20px;box-sizing:border-box;pointer-events:auto;">
          <video src="${src}" controls playsinline preload="metadata" style="max-width:100%;max-height:100%;width:auto;height:auto;object-fit:contain;border-radius:12px;box-shadow:0 25px 60px rgba(0,0,0,0.6);"></video>
          <div class="video-codec-fallback hidden flex-col items-center justify-center p-6 bg-zinc-900/95 text-white rounded-xl border border-zinc-800 text-center max-w-md gap-3 shadow-2xl">
            <p class="text-xs font-semibold text-zinc-200">Video format not supported by this browser.</p>
            <p class="text-xs text-zinc-400">Download the file and play it in an external player like QuickTime or VLC.</p>
            <a href="${src}" download class="mt-2 bg-[#ff9900] hover:bg-[#e68a00] text-black font-bold text-xs px-4 py-2 rounded-lg">Download video</a>
          </div>
        </div>`;
    }
    return itemData;
  });
}

function addErrorHandling(lb) {
  lb.addFilter("contentErrorElement", (el, content) => {
    el.textContent = "This file could not be loaded. It may have been deleted.";
    const retry = document.createElement("button");
    retry.type = "button";
    retry.className = "btn btn-primary mt-3 mx-auto flex";
    retry.textContent = "Retry";
    retry.addEventListener("click", () => content.instance.refreshSlideContent(content.index));
    el.appendChild(retry);
    return el;
  });
}

function addToolbar(lb) {
  lb.on("uiRegister", () => {
    const ui = lb.pswp.ui;
    ui.registerElement({
      name: "page-error",
      isButton: false,
      appendTo: "root",
      onInit: (el, pswp) => {
        el.hidden = true;
        el.setAttribute("role", "alert");
        el.innerHTML = `<span>Could not load more files.</span><button type="button" class="btn btn-primary">Retry</button>`;
        el.querySelector("button").addEventListener("click", () => extendViewer(pswp));
      }
    });
    ui.registerElement({
      name: "download-button",
      title: "Download",
      order: 8,
      isButton: true,
      tagName: "a",
      html: toolbarIcon("download"),
      onInit: (el, pswp) => {
        el.setAttribute("download", "");
        pswp.on("change", () => { el.href = pswp.currSlide.data.src; });
      }
    });
    ui.registerElement({
      name: "source-button",
      title: "Open original post",
      order: 9,
      isButton: true,
      tagName: "a",
      html: toolbarIcon("source"),
      onInit: (el, pswp) => {
        el.target = "_blank";
        el.rel = "noopener noreferrer";
        pswp.on("change", () => {
          const src = pswp.currSlide.data.source;
          el.hidden = !src;
          if (src) el.href = src;
        });
      }
    });
    ui.registerElement({
      name: "caption",
      order: 9,
      isButton: false,
      appendTo: "root",
      onInit: (el, pswp) => {
        pswp.on("change", () => {
          const { caption, date } = pswp.currSlide.data;
          el.replaceChildren();
          if (date) {
            const t = document.createElement("time");
            t.textContent = date;
            el.appendChild(t);
          }
          if (caption) el.appendChild(document.createTextNode(caption));
          el.hidden = !caption && !date;
        });
      }
    });
  });
}

function addVideoHandling(lb) {
  const resize = (content, video) => {
    const vw = video.videoWidth;
    const vh = video.videoHeight;
    if (!vw || !vh || !content) return;
    content.width = vw;
    content.height = vh;
    const slide = content.slide;
    if (!slide) return;
    slide.width = vw;
    slide.height = vh;
    if (slide.data) { slide.data.w = vw; slide.data.h = vh; }
    slide.calculateSize();
    slide.zoomAndPanToInitial();
    slide.applyCurrentZoomPan();
    slide.updateContentSize(true);
  };
  const showFallback = (video) => {
    const fb = video.nextElementSibling;
    if (fb) { fb.classList.remove("hidden"); fb.classList.add("flex"); }
    video.style.display = "none";
  };
  const activate = (content) => {
    const v = content?.element?.querySelector?.("video");
    if (!v) return;
    // the error may already have fired before activation; inline onerror is blocked by the CSP
    if (v.error) showFallback(v);
    else v.addEventListener("error", () => showFallback(v), { once: true });
    if (v.readyState >= 1) resize(content, v);
    else v.addEventListener("loadedmetadata", () => resize(content, v), { once: true });
    v.play().catch(() => {});
  };
  lb.on("contentActivate", (e) => activate(e.content));
  lb.on("contentDeactivate", (e) => e.content?.element?.querySelector?.("video")?.pause());
  lb.on("close", () => lb.pswp?.element?.querySelectorAll("video").forEach(v => v.pause()));
}

// a tile on the overview names its account too, because two accounts can hold the same file name
const slideId = (tile) => [tile.dataset.account, tile.dataset.filename].filter(Boolean).join("/");
const findTile = (tiles, id) => tiles.find(t => slideId(t) === id) || tiles.find(t => t.dataset.filename === id);
const tilesOf = (gallery) => [...gallery.querySelectorAll("a.pswp-item")];
const openViewer = () => (lightbox.pswp?.isDestroying ? null : lightbox.pswp);

function openLightbox(gallery, item) {
  if (lightbox.pswp) {
    // the viewer that is closing blocks a new one for a few frames
    if (lightbox.pswp.isDestroying) lightbox.pswp.on("destroy", () => openLightbox(gallery, item));
    return;
  }
  // the tile under the cursor may be previewing the same video; it would keep decoding and downloading behind the viewer
  stopHoverPreview(activePreview);
  const items = tilesOf(gallery);
  const idx = items.indexOf(item);
  if (idx < 0) return;
  setSlideHash(slideId(item));
  lightbox.options.loop = !gallery.querySelector("[data-next-url]");
  lightbox.loadAndOpen(idx, { gallery, items });
}

const VIEWER_LOOKAHEAD = 5;
const extending = new WeakSet();

function findLastViewerTile(tiles, items) {
  const at = tiles.indexOf(items.at(-1));
  if (at >= 0) return at;
  const known = new Set(items.map(slideId));
  return tiles.findLastIndex(t => known.has(slideId(t)));
}

async function extendViewer(pswp) {
  if (extending.has(pswp)) return;
  extending.add(pswp);
  const { gallery, items } = pswp.options.dataSource;
  let failed = false;
  while (!pswp.isDestroying && items.length - pswp.currIndex <= VIEWER_LOOKAHEAD) {
    const tiles = tilesOf(gallery);
    const at = findLastViewerTile(tiles, items);
    const fresh = at < 0 ? [] : tiles.slice(at + 1);
    if (fresh.length) {
      const next = items.length;
      items.push(...fresh);
      pswp.refreshSlideContent(next);
      continue;
    }
    const sentinel = gallery.querySelector("[data-next-url]");
    if (!sentinel) {
      allowLoop(pswp);
      break;
    }
    const result = await loadNext(sentinel);
    failed = result === "failed";
    // a stale page that is still on screen is about to be re-rendered, and that resumes the viewer
    if (failed || (result === "stale" && sentinel.isConnected)) break;
  }
  extending.delete(pswp);
  const error = pswp.element?.querySelector(".pswp__page-error");
  if (error) error.hidden = !failed;
}

// allowLoop lets the last file lead to the first one, once the viewer holds every file.
function allowLoop(pswp) {
  if (pswp.options.loop) return;
  pswp.options.loop = true;
  pswp.element?.querySelectorAll(".pswp__button--arrow").forEach(b => { b.disabled = false; });
  [0, pswp.getNumItems() - 1].filter(i => i !== pswp.currIndex).forEach(i => pswp.refreshSlideContent(i));
}

let closingSilently = false;

// closeViewer closes the viewer when the page is already moving elsewhere, so the history stays as it is.
export function closeViewer() {
  closingSilently = true;
  lightbox.pswp?.close();
  closingSilently = false;
}

// syncViewer matches the viewer to the hash after Back, Forward or a hand-edited link within the open gallery.
export function syncViewer() {
  const file = slideFromHash();
  if (!file) {
    closeViewer();
    if (state.target && !$("gallery-empty").classList.contains("hidden")) renderGallery();
    return;
  }
  const items = openViewer()?.options.dataSource.items || [];
  const at = items.indexOf(findTile(items, file));
  if (at >= 0) {
    openViewer().goTo(at);
    return;
  }
  if (!openViewer()) adoptSlideEntry();
  closeViewer();
  if (!state.target) {
    openOverviewSlide();
    return;
  }
  if (state.view === "settings") return;
  const gallery = state.view === "grid" ? $("lg-container") : $("gallery-posts-list");
  const tile = findTile(tilesOf(gallery), file);
  if (tile) openLightbox(gallery, tile);
  else renderGallery();
}

export function openOverviewSlide() {
  if (!state.target) openLinkedSlide($("dashboard-empty"));
}

// openLinkedSlide opens the #f=<filename> link once the gallery is on the page.
function openLinkedSlide(gallery) {
  const file = slideFromHash();
  if (!file || openViewer()) return;
  const tile = findTile(tilesOf(gallery), file);
  const [platform, username, name] = file.split("/");
  if (tile) {
    // put the gallery behind the photo in the history, so Back closes a shared link too
    if (!ownsSlideEntry()) dropSlideHash();
    tile.scrollIntoView({ block: "center" });
    openLightbox(gallery, tile);
  } else if (state.target) {
    showMissingFile(file);
  } else if (name && findTarget(username, platform)) {
    location.replace(`/?t=${encodeURIComponent(`${platform}/${username}`)}#f=${encodeURIComponent(name)}`);
  } else {
    dropSlideHash();
    toastError(`${file} is not in this list any more.`, "Search for it", () => location.assign(`/?q=${encodeURIComponent(name || file)}`));
  }
}

async function showMissingFile(file) {
  const gen = generation;
  let hidden = false;
  let problem = "";
  try {
    hidden = (state.view !== "grid" || filtersDirty()) && await mediaExists(state.target.platform, state.target.username, file);
  } catch (err) {
    problem = err.message;
  }
  if (gen !== generation || slideFromHash() !== file) return;
  if (problem) showNotice(`Could not look up ${file}: ${problem}`, "retry-gallery", "Retry");
  else if (hidden) showNotice(`${file} is hidden by the current view or filters.`, "show-linked-file", "Show the file");
  else showNotice(`${file} is no longer in this library. It was probably deleted.`, "leave-linked-file", "Back to the gallery");
}

addItemData(lightbox);
addErrorHandling(lightbox);
addToolbar(lightbox);
addVideoHandling(lightbox);
lightbox.on("change", () => {
  const { pswp } = lightbox;
  if (slideFromHash() && !pswp.isDestroying) setSlideHash(pswp.currSlide.data.slideId);
  extendViewer(pswp);
});
// Back pressed while the viewer was still opening could not close it yet
lightbox.on("openingAnimationEnd", () => { if (!slideFromHash()) closeViewer(); });
lightbox.on("close", () => { if (!closingSilently && slideFromHash()) leaveSlide(); });
lightbox.init();

document.addEventListener("click", (e) => {
  const item = e.target.closest("a.pswp-item");
  if (!item) return;
  const galleryEl = item.closest(".pswp-gallery");
  if (!galleryEl) return;
  if (galleryEl.id === "lg-container" && (state.selecting || e.shiftKey)) {
    e.preventDefault();
    if (!state.selecting) setSelecting(true);
    selectItem(item, e.shiftKey);
    return;
  }
  // modifier clicks keep the browser's open-in-new-tab behaviour
  if (e.ctrlKey || e.metaKey || e.altKey || e.shiftKey || e.button === 1) return;
  e.preventDefault();
  openLightbox(galleryEl, item);
});

/* ---------- hover previews ---------- */

const hoverPreviews = new WeakMap();
// at most one preview plays: each one streams a whole file and holds a video decoder
let activePreview = null;

function stopHoverPreview(tile) {
  const p = tile && hoverPreviews.get(tile);
  if (!p) return;
  if (activePreview === tile) activePreview = null;
  clearTimeout(p.hoverTimer);
  if (!p.previewEl) return;
  const el = p.previewEl;
  p.previewEl = null;
  el.pause();
  el.classList.add("opacity-0");
  setTimeout(() => {
    // dropping the src is what aborts the download and frees the decoder; removing the element alone leaves both to GC
    el.removeAttribute("src");
    el.load();
    el.remove();
  }, 200);
}

const tileObserver = new IntersectionObserver(entries => {
  entries.forEach(entry => {
    entry.target.dataset.inViewport = entry.isIntersecting ? "1" : "";
    if (!entry.isIntersecting) stopHoverPreview(entry.target);
  });
});

export function initVideoHoverPreviews(root = document) {
  if (!window.matchMedia("(hover: hover)").matches) return;
  root.querySelectorAll(".video-preview-tile[data-video-src]").forEach(tile => {
    if (hoverPreviews.has(tile)) return;
    tileObserver.observe(tile);
    const p = { previewEl: null, hoverTimer: null };
    hoverPreviews.set(tile, p);

    tile.addEventListener("mouseenter", () => {
      if (tile.dataset.inViewport !== "1" || state.selecting) return;
      p.hoverTimer = setTimeout(() => {
        if (activePreview !== tile) stopHoverPreview(activePreview);
        activePreview = tile;
        let el = p.previewEl;
        if (!el) {
          el = document.createElement("video");
          el.src = tile.dataset.videoSrc;
          el.muted = true;
          el.loop = true;
          el.playsInline = true;
          el.preload = "metadata";
          el.className = "absolute inset-0 w-full h-full object-cover z-10 opacity-0 transition-opacity duration-200 pointer-events-none";
          tile.appendChild(el);
          p.previewEl = el;
        }
        el.currentTime = 0;
        el.play().then(() => { if (p.previewEl === el) el.classList.remove("opacity-0"); }).catch(() => {});
      }, 200);
    });
    tile.addEventListener("mouseleave", () => stopHoverPreview(tile));
  });
}
