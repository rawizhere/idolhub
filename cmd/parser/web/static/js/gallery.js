import { state, targetKey, findTarget, activeTarget, filtersDirty } from "./state.js";
import { onClick } from "./actions.js";
import { toast, toastError, hostToasts, escapeHtml, safeUrl, confirmDialog, withLoading } from "./utils.js";
import { fetchGalleryMeta, fetchGalleryNames, fetchHTML, deleteMediaApi, undoDeleteApi, checkZip, mediaExists } from "./api.js";
import { syncUrl, slideFromHash, setSlideHash, dropSlideHash, leaveSlide, ownsSlideEntry, adoptSlideEntry } from "./router.js";
import { loadProgress } from "./sse.js";
import { renderTargetSettings, confirmLeave } from "./target-settings.js";
import { createFeed, feedOf, fromHTML } from "./feed.js";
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
  const posts = $("gallery-posts-list");
  const show = (el, on, display = "flex") => {
    el.classList.toggle("hidden", !on);
    if (display === "flex") el.classList.toggle("flex", on);
  };
  show($("target-settings"), view === "settings");
  show($("gallery-loading"), view === "loading");
  show($("gallery-empty"), view === "empty");
  $("lg-container").classList.toggle("hidden", !(view === "content" && state.view === "grid"));
  posts.classList.toggle("hidden", !(view === "content" && state.view === "posts"));
}

// showNotice replaces the gallery with a message and the button that leads out of it.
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

// renderGallery loads the first page, or every page up to the file that upTo names or the URL links to.
export async function renderGallery(upTo = "") {
  if (!state.target || !state.galleryMeta || state.view === "settings") return;
  generation++;
  tilesStale = true;
  if (selectionScope !== filterScope()) {
    selectionScope = filterScope();
    clearSelection();
  }
  const isGrid = state.view === "grid";
  const container = isGrid ? $("lg-container") : $("gallery-posts-list");
  const feed = feedOf(container);
  if (pageAbort) pageAbort.abort();
  pageAbort = new AbortController();
  const gen = generation;
  const linked = slideFromHash();
  // a linked file that is not loaded yet can sit on a later page than upTo
  const last = upTo && (!linked || findSlide(slidesOf(container), linked)) ? upTo : linked;
  try {
    const html = await fetchHTML(pageUrl(last), pageAbort.signal);
    // cards measured with a fallback font would get the wrong height
    await document.fonts.ready;
    if (gen !== generation) return;
    shownPage = parsePage(html);
    const found = shownPage.items.length > 0;
    if (found) showGalleryState("content");
    else if (filtersDirty()) showNotice("No media matches your filters.", "reset-filters", "Clear filters");
    else showNothingDownloaded();
    feed.set(shownPage.items, Boolean(shownPage.nextUrl));
    tilesStale = false;
    const pswp = openViewer();
    if (pswp?.options.dataSource.gallery === container) extendViewer(pswp);
    openLinkedSlide(container);
  } catch (err) {
    if (err.name === "AbortError") return;
    feed.set([], false);
    tilesStale = false;
    showNotice(`Could not load this gallery: ${err.message}`, "retry-gallery", "Retry");
  }
}

const dayLabel = new Intl.DateTimeFormat("en-US", { year: "numeric", month: "long", day: "numeric", timeZone: "UTC" });

const grid = createFeed($("lg-container"), {
  heading: (item) => (state.groupByDay ? item.day ||= dayText(item.slides[0].date) : ""),
  loadMore: loadNextPage,
  onDraw: afterInsert
});
createFeed($("gallery-posts-list"), { loadMore: loadNextPage, onDraw: afterInsert, measured: true });
let shownPage = { items: [], nextUrl: "" };

function dayText(date) {
  const d = new Date(`${date}T00:00:00Z`);
  return isNaN(d) ? "Undated" : dayLabel.format(d);
}

function parsePage(html) {
  const tpl = document.createElement("template");
  tpl.innerHTML = html;
  return {
    items: [...tpl.content.querySelectorAll(".gallery-item, .post-card")].map(el => ({
      html: el.outerHTML,
      slides: (el.matches("a") ? [el] : tilesOf(el)).map(slideOf)
    })),
    nextUrl: tpl.content.querySelector("[data-next-url]")?.dataset.nextUrl || ""
  };
}

async function loadNextPage() {
  const page = shownPage;
  const { items, nextUrl } = parsePage(await fetchHTML(page.nextUrl));
  page.nextUrl = nextUrl;
  return { items, more: Boolean(nextUrl) };
}

function afterInsert(container) {
  initVideoHoverPreviews(container);
  if (state.selecting) markSelected();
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
    : `<span class="text-xs text-slate-600 dark:text-zinc-400">No dated media</span>`;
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
      <span class="text-xs bg-slate-100 dark:bg-zinc-800 text-slate-600 dark:text-zinc-400 px-1.5 rounded-full">${t.count}</span>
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

  $("lg-container").classList.toggle("density-compact", state.gridDensity === "compact");
  $("lg-container").classList.toggle("density-relaxed", state.gridDensity !== "compact");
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
    grid.refresh();
  },
  "toggle-day-groups": () => {
    state.groupByDay = !state.groupByDay;
    try { localStorage.setItem("idolhub-day-groups", state.groupByDay ? "on" : "off"); } catch (_) {}
    syncFilterUI();
    grid.refresh();
  },
  "toggle-select": () => setSelecting(!state.selecting),
  "select-all": (el) => withLoading(el, selectAll),
  "download-selected": (el) => withLoading(el, downloadSelected),
  "delete-selected": (el) => withLoading(el, deleteSelected)
});

/* ---------- selection ---------- */

let anchorFile = "";
let selectionScope = "";

// the filters a selection was made under; the order does not change which files match
function filterScope() {
  const p = filterParams();
  p.delete("sort");
  return `${targetKey(state.target)}?${p}`;
}

function clearSelection() {
  state.selected.clear();
  anchorFile = "";
  markSelected();
}

export function setSelecting(on) {
  state.selecting = on;
  if (on) stopHoverPreview(activePreview);
  $("lg-container").classList.toggle("selecting", on);
  if (on) markSelected();
  else clearSelection();
  setPressed($("btn-select-mode"), on);
}

function markSelected() {
  $("lg-container").querySelectorAll(".gallery-item").forEach(i => {
    const on = state.selected.has(i.dataset.filename);
    i.classList.toggle("is-selected", on);
    if (state.selecting) {
      i.setAttribute("role", "checkbox");
      i.setAttribute("aria-checked", on);
    } else {
      i.removeAttribute("role");
      i.removeAttribute("aria-checked");
    }
  });
  const bar = $("selection-bar");
  bar.classList.toggle("hidden", !state.selecting);
  bar.classList.toggle("flex", state.selecting);
  $("selection-count").textContent = state.selected.size.toLocaleString();
}

$("lg-container").addEventListener("keydown", (e) => {
  if (e.key !== " " || !state.selecting || !e.target.matches(".gallery-item")) return;
  e.preventDefault();
  selectItem(e.target.dataset.filename, e.shiftKey);
});

function selectItem(file, range) {
  if (tilesStale) return;
  const files = grid.items.map(i => slidesIn(i)[0].filename);
  const from = files.indexOf(anchorFile);
  if (range && from >= 0) {
    const [a, b] = [from, files.indexOf(file)].sort((x, y) => x - y);
    files.slice(a, b + 1).forEach(f => state.selected.add(f));
  } else {
    toggleIn(state.selected, file);
    anchorFile = file;
  }
  markSelected();
}

async function selectAll() {
  if (!state.selecting) return;
  const scope = filterScope();
  try {
    const files = await fetchGalleryNames(`${galleryBase(state.target)}/names?${filterParams()}`);
    if (!state.selecting || scope !== filterScope()) return;
    state.selected = new Set(files);
    markSelected();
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
    message: `You can undo this for 10 seconds. After that the selected files of @${target.username} and their thumbnails are gone from disk. A full resync may download them again.`,
    confirmText: `Delete ${countFiles(files.length)}`,
    tone: "danger"
  });
  if (ok) await deleteFiles(target, files);
  else if (ok === null) toastError(`${countFiles(files.length)} of @${target.username} not deleted: another confirmation was open.`, "Retry", () => retryDelete(target, files));
}

const UNDO_MS = 10000;
const undos = [];
const UNDO_KEY = "idolhub-undo";

function savedUndos() {
  try { return JSON.parse(sessionStorage.getItem(UNDO_KEY) || "[]").filter(u => u.until > Date.now()); } catch (_) { return []; }
}

function saveUndos(list) {
  try { sessionStorage.setItem(UNDO_KEY, JSON.stringify(list)); } catch (_) {}
}

const forgetUndo = (token) => saveUndos(savedUndos().filter(u => u.token !== token));

// the server refuses two changes of one target at the same time
const fileChanges = new Map();
function inOrder(target, run) {
  const change = (fileChanges.get(targetKey(target)) || Promise.resolve()).then(run, run);
  fileChanges.set(targetKey(target), change);
  return change;
}

const isShown = (target) => state.target && targetKey(state.target) === targetKey(target);

// hide takes the files off the screen at once and returns a function that puts them back.
async function deleteFiles(target, files, hide = null) {
  const putBack = hide?.() || (() => {});
  let problem = "";
  let res;
  try {
    res = await inOrder(target, () => deleteMediaApi(target.platform, target.username, files));
  } catch (err) {
    problem = err.message;
    res = err.data;
  }
  if (res?.failed) problem = `${countFiles(res.failed)} could not be removed`;
  if (res?.undo) {
    const entry = { target, token: res.undo, count: res.deleted, until: Date.now() + UNDO_MS };
    saveUndos([...savedUndos(), entry]);
    offerUndo(entry, putBack);
  } else if (!problem) {
    toast("These files were already deleted.", "info");
  }
  if (problem) {
    if (!res?.undo) putBack();
    toastError(`Delete failed: ${problem}`, "Retry", () => retryDelete(target, files, hide));
  }
  loadProgress();
  // a failed delete may still have removed some files, so ask the server what is left
  dropDeletedTiles(target, problem ? await findDeletedFiles(target, files).catch(() => new Set()) : new Set(files));
}

// retryDelete deletes what is left of files; only the viewer passes hide, and its single file needs no confirmation.
async function retryDelete(target, files, hide = null) {
  let gone;
  try {
    gone = await findDeletedFiles(target, files);
  } catch (err) {
    toastError(`Could not check which files are left: ${err.message}`, "Retry", () => retryDelete(target, files, hide));
    return;
  }
  dropDeletedTiles(target, gone);
  const left = files.filter(f => !gone.has(f));
  if (!left.length) toast("These files are already deleted.", "info");
  else if (hide) await deleteFiles(target, left, hide);
  else await confirmDelete(target, left);
}

async function findDeletedFiles(target, files) {
  const left = new Set(await fetchGalleryNames(`${galleryBase(target)}/names`));
  return new Set(files.filter(f => !left.has(f)));
}

function dropDeletedTiles(target, gone) {
  if (!gone.size || !isShown(target)) return;
  gone.forEach(f => state.selected.delete(f));
  if (state.selecting && !state.selected.size) {
    setSelecting(false);
    $("btn-select-mode").focus({ preventScroll: true });
  }
  markSelected();
  reloadShown(gone);
}

function reloadShown(gone = new Set()) {
  refreshMeta();
  const gallery = visibleGallery();
  if (gallery) renderGallery(slidesOf(gallery).findLast(s => !gone.has(s.filename))?.filename);
}

function offerUndo(entry, putBack = () => {}) {
  const undo = () => {
    if (!undos.includes(undo)) return;
    undos.splice(undos.indexOf(undo), 1);
    close();
    undoDelete(entry, putBack);
  };
  undos.push(undo);
  const left = entry.until - Date.now();
  const close = toast(`Deleted ${countFiles(entry.count)}`, "success", left, { label: "Undo", run: undo });
  setTimeout(() => { if (undos.includes(undo)) undos.splice(undos.indexOf(undo), 1); }, left);
}

async function undoDelete(entry, putBack) {
  const { target, token } = entry;
  try {
    const { pending } = await inOrder(target, () => undoDeleteApi(token));
    forgetUndo(token);
    if (pending) {
      toast(`The files come back when the sync of @${target.username} ends.`, "info", 6000);
      return;
    }
  } catch (err) {
    if (err.status === 410) forgetUndo(token);
    if (err.status === 410) toast("Too late to undo. The files are already deleted.", "error", 6000);
    else toastError(`Could not undo the delete: ${err.message}`, "Retry", () => undoDelete(entry, putBack));
    return;
  }
  putBack();
  toast("Files restored", "success");
  loadProgress();
  if (isShown(target)) reloadShown();
}

window.addEventListener("keydown", (e) => {
  if (!(e.ctrlKey || e.metaKey) || e.shiftKey || e.key.toLowerCase() !== "z" || !undos.length) return;
  if (e.target.closest?.("input, textarea, select, dialog")) return;
  e.preventDefault();
  undos.at(-1)();
});

savedUndos().forEach(entry => offerUndo(entry));

/* ---------- lightbox ---------- */

const ICONS = {
  download: '<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/>',
  delete: '<polyline points="3 6 5 6 21 6"/><path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/><path d="M10 11v6M14 11v6M9 6V4a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v2"/>',
  source: '<path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/><polyline points="15 3 21 3 21 9"/><line x1="10" y1="14" x2="21" y2="3"/>'
};
const toolbarIcon = (name) => `<svg viewBox="0 0 24 24" width="22" height="22" style="fill:none;stroke:#fff;stroke-width:2;stroke-linecap:round;stroke-linejoin:round">${ICONS[name]}</svg>`;

const lightbox = new PhotoSwipeLightbox({
  children: "a.pswp-item",
  showHideAnimationType: "none",
  returnFocus: false,
  bgOpacity: 0.92,
  pswpModule: () => import("/static/vendor/photoswipe.esm.min.js").catch(err => {
    leaveSlide();
    toastError("Could not load the viewer.", "Reload the page", () => location.reload());
    throw err;
  })
});

function addSlideData(lb) {
  lb.addFilter("itemData", (itemData) => {
    if (!itemData.w && itemData.type !== "video") {
      const img = tileOf(lb.options.dataSource.gallery, itemData)?.querySelector("img");
      if (img?.naturalWidth) {
        itemData.w = img.naturalWidth * 2;
        itemData.h = img.naturalHeight * 2;
      }
    }
    itemData.w ||= 1920;
    itemData.h ||= 1080;
    if (itemData.type === "video" && itemData.src) {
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
      name: "delete-button",
      title: "Delete (Del)",
      order: 7,
      isButton: true,
      html: toolbarIcon("delete"),
      onClick: (e, el, pswp) => deleteOpenSlide(pswp)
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

function addMediaSizing(lb) {
  const resize = (content, vw, vh) => {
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
    if (v.readyState >= 1) resize(content, v.videoWidth, v.videoHeight);
    else v.addEventListener("loadedmetadata", () => resize(content, v.videoWidth, v.videoHeight), { once: true });
    v.play().catch(() => {});
  };
  const fitImage = ({ content }) => {
    const { naturalWidth: w, naturalHeight: h } = content?.element || {};
    if (w && Math.abs(content.width / content.height - w / h) > 0.02) resize(content, w, h);
  };
  lb.on("loadComplete", fitImage);
  lb.on("contentAppendImage", fitImage);
  lb.on("contentActivate", (e) => activate(e.content));
  lb.on("contentDeactivate", (e) => e.content?.element?.querySelector?.("video")?.pause());
  lb.on("close", () => lb.pswp?.element?.querySelectorAll("video").forEach(v => v.pause()));
}

const tilesOf = (gallery) => [...gallery.querySelectorAll("a.pswp-item")];
const findSlide = (slides, id) => slides.find(s => s.slideId === id) || slides.find(s => s.filename === id);
const tileOf = (gallery, slide) => tilesOf(gallery).find(a => a.getAttribute("href") === slide.src);

function slideOf(tile) {
  const { pswpType, account, filename = "", caption = "", date = "", source } = tile.dataset;
  return {
    src: tile.getAttribute("href"),
    msrc: tile.querySelector("img")?.getAttribute("src"),
    alt: filename,
    type: pswpType || "image",
    filename,
    // a tile on the overview names its account too, because two accounts can hold the same file name
    slideId: [account, filename].filter(Boolean).join("/"),
    caption,
    date,
    source: safeUrl(source)
  };
}

const slidesIn = (item) => (item.slides ||= tilesOf(fromHTML(`<div>${item.html}</div>`)).map(slideOf));
const holds = (slide) => (item) => slidesIn(item).some(s => s.src === slide.src);

const slidesOf = (gallery) => feedOf(gallery)?.items.flatMap(slidesIn) || tilesOf(gallery).map(slideOf);

function showTile(gallery, slide) {
  const feed = feedOf(gallery);
  if (feed) feed.reveal(feed.items.findIndex(holds(slide)));
  const tile = tileOf(gallery, slide);
  if (!feed) tile?.scrollIntoView({ block: "nearest" });
  return tile;
}

const openViewer = () => (lightbox.pswp?.isDestroying ? null : lightbox.pswp);

function openLightbox(gallery, src) {
  if (lightbox.pswp) {
    // the viewer that is closing blocks a new one for a few frames
    if (lightbox.pswp.isDestroying) lightbox.pswp.on("destroy", () => openLightbox(gallery, src));
    return;
  }
  // the tile under the cursor may be previewing the same video; it would keep decoding and downloading behind the viewer
  stopHoverPreview(activePreview);
  const items = slidesOf(gallery);
  const idx = items.findIndex(s => s.src === src);
  if (idx < 0) return;
  setSlideHash(items[idx].slideId);
  lightbox.options.loop = !feedOf(gallery)?.more;
  lightbox.loadAndOpen(idx, { gallery, items });
}

const VIEWER_LOOKAHEAD = 5;
const extending = new WeakSet();

// extendViewer loads the next gallery pages while the open slide is near the last known one.
async function extendViewer(pswp) {
  if (extending.has(pswp)) return;
  extending.add(pswp);
  const { gallery, items } = pswp.options.dataSource;
  let failed = false;
  while (!failed && !pswp.isDestroying && items.length - pswp.currIndex <= VIEWER_LOOKAHEAD) {
    const slides = slidesOf(gallery);
    const known = new Set(items.map(s => s.src));
    const at = slides.findLastIndex(s => known.has(s.src));
    // none of these files are in the gallery any more, so no page can continue them
    if (at < 0) break;
    const fresh = slides.slice(at + 1);
    if (fresh.length) {
      const next = items.length;
      items.push(...fresh);
      pswp.refreshSlideContent(next);
      continue;
    }
    const feed = feedOf(gallery);
    if (!feed?.more) {
      allowLoop(pswp);
      break;
    }
    failed = !(await feed.next());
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

// refreshAround redraws the open slide and its neighbours after items changed; PhotoSwipe caches slides by index.
function refreshAround(pswp) {
  const count = pswp.getNumItems();
  for (let i = 0; i <= count; i++) pswp.contentLoader.removeByIndex(i);
  const at = pswp.currIndex;
  [at - 1, at + 1, at].forEach(i => pswp.refreshSlideContent(pswp.canLoop() ? pswp.getLoopedIndex(i) : i));
}

function dropSlide(pswp, slide) {
  const { items } = pswp.options.dataSource;
  const at = items.indexOf(slide);
  if (at < 0 || pswp.isDestroying) return () => {};
  if (items.length === 1) {
    pswp.close();
    return () => {};
  }
  if (at === pswp.currIndex && at === items.length - 1) pswp.goTo(at - 1);
  items.splice(at, 1);
  refreshAround(pswp);
  return () => {
    if (pswp.isDestroying) return;
    items.splice(at, 0, slide);
    refreshAround(pswp);
    pswp.goTo(items.indexOf(slide));
  };
}

function dropTile(gallery, slide) {
  const feed = feedOf(gallery);
  if (feed) {
    const at = feed.items.findIndex(holds(slide));
    // a post keeps its text when a file goes, and the reload after the delete redraws it
    if (at < 0 || gallery.id === "gallery-posts-list") return () => {};
    const item = feed.items[at];
    const target = state.target;
    const gen = generation;
    feed.set(feed.items.filter(i => i !== item), feed.more);
    return () => {
      // the grid is shared, so by now it may show another target or a newer list
      if (target && (gen !== generation || !isShown(target))) return;
      if (!feed.items.some(holds(slide))) feed.set(feed.items.toSpliced(at, 0, item), feed.more);
    };
  }
  const tile = tileOf(gallery, slide)?.closest(".group");
  if (!tile) return () => {};
  const { parentElement, nextSibling } = tile;
  tile.remove();
  return () => parentElement.insertBefore(tile, nextSibling?.parentElement === parentElement ? nextSibling : null);
}

function deleteOpenSlide(pswp) {
  const { gallery, items } = pswp.options.dataSource;
  const slide = items[pswp.currIndex];
  const [, , platform, username] = slide.src.split("/").map(decodeURIComponent);
  deleteFiles({ platform, username }, [slide.filename], () => {
    const back = [dropTile(gallery, slide), dropSlide(pswp, slide)];
    return () => back.forEach(putBack => putBack());
  });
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
  const at = items.indexOf(findSlide(items, file));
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
  const gallery = visibleGallery();
  if (!gallery) return;
  const slide = findSlide(slidesOf(gallery), file);
  if (slide) openLightbox(gallery, slide.src);
  else renderGallery();
}

function visibleGallery() {
  if (!state.target) return $("dashboard-empty").querySelector(".pswp-gallery");
  if (state.view === "settings") return null;
  return state.view === "grid" ? $("lg-container") : $("gallery-posts-list");
}

export function openOverviewSlide() {
  if (!state.target) openLinkedSlide(visibleGallery());
}

// openLinkedSlide opens the #f=<filename> link once the gallery is on the page.
function openLinkedSlide(gallery) {
  const file = slideFromHash();
  if (!file || openViewer()) return;
  const slide = gallery && findSlide(slidesOf(gallery), file);
  const [platform, username, name] = file.split("/");
  if (slide) {
    // put the gallery behind the photo in the history, so Back closes a shared link too
    if (!ownsSlideEntry()) dropSlideHash();
    showTile(gallery, slide);
    openLightbox(gallery, slide.src);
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

addSlideData(lightbox);
addErrorHandling(lightbox);
addToolbar(lightbox);
addMediaSizing(lightbox);
lightbox.on("change", () => {
  const { pswp } = lightbox;
  if (slideFromHash() && !pswp.isDestroying) setSlideHash(pswp.currSlide.data.slideId);
  extendViewer(pswp);
});
// Back pressed while the viewer was still opening could not close it yet
lightbox.on("openingAnimationEnd", () => { if (!slideFromHash()) closeViewer(); });
lightbox.on("close", () => { if (!closingSilently && slideFromHash()) leaveSlide(); });
lightbox.on("keydown", ({ originalEvent: e }) => {
  if (!["Delete", "Backspace"].includes(e.key) || e.repeat || e.ctrlKey || e.metaKey || e.altKey) return;
  if (!e.target.closest?.("input, textarea, dialog")) deleteOpenSlide(lightbox.pswp);
});
lightbox.on("afterInit", () => hostToasts());
lightbox.on("destroy", () => {
  hostToasts(document.body);
  const { currSlide, options } = lightbox.pswp;
  const { gallery } = options.dataSource;
  if (currSlide && gallery.clientWidth) showTile(gallery, currSlide.data)?.focus({ preventScroll: true });
});
lightbox.init();

document.addEventListener("click", (e) => {
  const item = e.target.closest("a.pswp-item");
  if (!item) return;
  const galleryEl = item.closest(".pswp-gallery");
  if (!galleryEl) return;
  if (galleryEl.id === "lg-container" && (state.selecting || e.shiftKey)) {
    e.preventDefault();
    if (!state.selecting) setSelecting(true);
    selectItem(item.dataset.filename, e.shiftKey);
    return;
  }
  // modifier clicks keep the browser's open-in-new-tab behaviour
  if (e.ctrlKey || e.metaKey || e.altKey || e.shiftKey || e.button === 1) return;
  e.preventDefault();
  openLightbox(galleryEl, item.getAttribute("href"));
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
  if (!window.matchMedia("(hover: hover) and (prefers-reduced-motion: no-preference)").matches) return;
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
