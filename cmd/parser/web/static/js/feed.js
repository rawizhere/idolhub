const OVERSCAN = 600;
const LOAD_AHEAD = 1200;
const MEASURE_AT_ONCE = 48;
const scroller = document.getElementById("workspace-scroll-area");
const feeds = new Map();

export const feedOf = (grid) => feeds.get(grid);

export function fromHTML(html) {
  const tpl = document.createElement("template");
  tpl.innerHTML = html;
  return tpl.content.firstElementChild;
}

function headingEl(text) {
  const h = document.createElement("h2");
  h.className = "day-header col-span-full text-sm font-bold pt-3 pb-1.5 border-b border-slate-200 dark:border-zinc-800";
  h.textContent = text;
  return h;
}

const moreEl = (error) => fromHTML(error
  ? `<div class="col-span-full flex items-center justify-center gap-3 py-4"><span class="text-xs font-semibold text-rose-700 dark:text-rose-400" role="alert">Could not load more files.</span><button type="button" class="btn btn-secondary" data-feed-retry>Retry</button></div>`
  : `<div class="col-span-full flex items-center justify-center py-4" role="status"><span class="sr-only">Loading more</span><span class="animate-spin rounded-full h-5 w-5 border-2 border-slate-200 dark:border-zinc-800 border-t-[#ff9900]"></span></div>`);

// createFeed keeps only the rows near the viewport in the DOM. Items are square tiles, or cards of their own height when measured is set.
export function createFeed(grid, { heading = () => "", loadMore = () => {}, onDraw = () => {}, measured = false } = {}) {
  let items = [];
  let more = false;
  let loading = null;
  let failed = false;
  let cells = [];
  let rows = [];
  let nodes = new Map();
  let width = 0;

  const build = (cell) => (cell.item ? fromHTML(cell.item.html) : cell.more ? moreEl(failed) : headingEl(cell.text));

  function measure(el) {
    el.style.position = "absolute";
    grid.append(el);
    const { height } = el.getBoundingClientRect();
    el.remove();
    return height;
  }

  function measureItems(columnWidth) {
    const size = `${columnWidth}/${getComputedStyle(document.documentElement).fontSize}`;
    const unknown = items.filter(i => i.size !== size);
    if (!unknown.length) return;
    const box = document.createElement("div");
    box.style.cssText = `position:absolute;visibility:hidden;width:${columnWidth}px`;
    grid.append(box);
    for (let from = 0; from < unknown.length; from += MEASURE_AT_ONCE) {
      const part = unknown.slice(from, from + MEASURE_AT_ONCE);
      box.replaceChildren(...part.map(i => fromHTML(i.html)));
      part.forEach((item, i) => Object.assign(item, { size, height: box.children[i].getBoundingClientRect().height }));
    }
    box.remove();
  }

  function layout() {
    const style = getComputedStyle(grid);
    const columns = style.gridTemplateColumns.split(" ").map(parseFloat);
    const gap = parseFloat(style.rowGap) || 0;
    if (!columns[0]) return false;
    if (measured) measureItems(columns[0]);
    cells = [];
    rows = [];
    let top = 0;
    const addRow = (from, height) => {
      rows.push({ from, to: cells.length, top, height });
      top += height + gap;
    };
    let label = "";
    let headingHeight = 0;
    for (let i = 0; i < items.length;) {
      const text = heading(items[i]);
      if (text && text !== label) {
        headingHeight ||= measure(headingEl(text));
        cells.push({ key: `${i}:${text}`, text });
        addRow(cells.length - 1, headingHeight);
      }
      label = text;
      const from = cells.length;
      for (let n = 0; n < columns.length && i < items.length && heading(items[i]) === label; n++, i++) cells.push({ key: items[i], item: items[i] });
      addRow(from, measured ? Math.max(...cells.slice(from).map(c => c.item.height)) : columns[0]);
    }
    if (more) {
      cells.push({ key: failed ? "failed" : "more", more: true });
      addRow(cells.length - 1, measure(moreEl(failed)));
    }
    width = grid.clientWidth;
    return true;
  }

  const scrolled = () => scroller.getBoundingClientRect().top - grid.getBoundingClientRect().top;

  function draw() {
    const top = scrolled();
    const bottom = top + scroller.clientHeight;
    const end = rows.at(-1);
    let first = rows.findIndex(r => r.top + r.height >= top - OVERSCAN);
    if (first < 0) first = rows.length - 1;
    let last = first;
    while (rows[last + 1]?.top <= bottom + OVERSCAN) last++;

    const next = new Map(end ? cells.slice(rows[first].from, rows[last].to).map(c => [c.key, nodes.get(c.key) || build(c)]) : []);
    const hadFocus = grid.contains(document.activeElement);
    const changed = next.size !== nodes.size || [...next.keys()].some(k => !nodes.has(k));
    nodes.forEach((el, key) => { if (next.get(key) !== el) el.remove(); });
    let cursor = grid.firstChild;
    next.forEach(el => {
      if (el === cursor) cursor = cursor.nextSibling;
      else grid.insertBefore(el, cursor);
    });
    nodes = next;
    grid.style.paddingTop = end ? `${rows[first].top}px` : "";
    grid.style.paddingBottom = end ? `${end.top + end.height - rows[last].top - rows[last].height}px` : "";
    if (changed) onDraw(grid);
    if (hadFocus && !grid.contains(document.activeElement)) {
      const row = rows.find(r => r.top >= top && cells[r.from].item);
      if (row) focusable(nodes.get(cells[row.from].key))?.focus({ preventScroll: true });
    }
    if (more && !loading && !failed && end && end.top - bottom < LOAD_AHEAD) feed.next();
  }

  const refresh = () => { if (layout()) draw(); };

  const feed = {
    get items() { return items; },
    get more() { return more; },
    get failed() { return failed; },
    set(list, hasMore) {
      const old = new Map(items.map(i => [i.html, i]));
      items = list.map(i => old.get(i.html) || i);
      more = hasMore;
      loading = null;
      failed = false;
      refresh();
    },
    // next loads one more page through loadMore, which returns {items, more}; it resolves to false on failure.
    next() {
      if (loading) return loading;
      const wasFailed = failed;
      failed = false;
      const run = (async () => {
        let page = null;
        try { page = await loadMore(); } catch (_) {}
        if (loading !== run) return true;
        loading = null;
        failed = !page;
        if (page) {
          items = items.concat(page.items);
          more = page.more;
        }
        refresh();
        return Boolean(page);
      })();
      loading = run;
      if (wasFailed) refresh();
      return run;
    },
    // reveal scrolls item i into view and returns its element.
    reveal(i) {
      const at = cells.findIndex(c => c.item && c.item === items[i]);
      const row = rows.find(r => at >= r.from && at < r.to);
      if (!row) return null;
      const y = row.top - scrolled();
      if (y < 0 || y + row.height > scroller.clientHeight) scroller.scrollTop += y - (scroller.clientHeight - row.height) / 2;
      draw();
      return nodes.get(items[i]);
    },
    refresh,
    draw,
    resized() { if (grid.clientWidth && grid.clientWidth !== width) refresh(); }
  };

  grid.addEventListener("click", (e) => { if (e.target.closest("[data-feed-retry]")) feed.next(); });
  feeds.set(grid, feed);
  sizes.observe(grid);
  return feed;
}

const focusable = (el) => (el?.matches("a, button") ? el : el?.querySelector("a, button"));

const sizes = new ResizeObserver(entries => entries.forEach(e => feeds.get(e.target)?.resized()));

let frame = 0;
scroller.addEventListener("scroll", () => {
  frame ||= requestAnimationFrame(() => {
    frame = 0;
    feeds.forEach((feed, grid) => {
      if (!grid.isConnected) feeds.delete(grid);
      else if (grid.clientWidth) feed.draw();
    });
  });
}, { passive: true });
