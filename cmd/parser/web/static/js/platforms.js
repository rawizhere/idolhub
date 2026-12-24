import { fetchPlatforms } from "./api.js";

// The server's platform list, in display order. main.js fills it before the first render.
export const platforms = [];

export async function loadPlatforms() {
  platforms.splice(0, platforms.length, ...await fetchPlatforms());
}

export const platformInfo = (name) => platforms.find(p => p.name === name);
export const platformLabel = (name) => platformInfo(name)?.label || name;

// showPlatformFields hides the [data-only="<capability>"] fields that none of the named platforms support.
export function showPlatformFields(root, names) {
  root.querySelectorAll("[data-only]").forEach(el => {
    el.classList.toggle("hidden", !names.some(n => platformInfo(n)?.[el.dataset.only]));
  });
}
