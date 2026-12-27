// App icons for stack rows: catalog id -> icon URL, loaded once and shared by
// the sidebar and the stack list so both show the same picture, plus the
// deterministic letter-tile color used when an app has no icon.
import { writable } from 'svelte/store';
import type { CatalogIconItem } from './iconPicker';

export const appIcons = writable<Record<string, string>>({});
// The same icons by image repo, for a stack's services: each of
// crafting-apps' ten is an app of its own in the catalog.
export const imageIcons = writable<Record<string, string>>({});
export const catalogIconItems = writable<CatalogIconItem[]>([]);

let loaded = false;
export function invalidateAppIcons() {
  loaded = false;
}
export async function loadAppIcons(force = false) {
  if (loaded && !force) return;
  loaded = true;
  try {
    const r = await fetch('/catalog/catalog.json', force ? { cache: 'no-store' } : undefined);
    if (!r.ok) {
      loaded = false;
      return;
    }
    const d = await r.json();
    const apps = d.apps || [];
    const m: Record<string, string> = {};
    const entries: CatalogIconItem[] = [];
    for (const a of apps) {
      m[a.id] = a.icon;
      if (a.icon) {
        entries.push({
          id: a.id,
          name: a.name || a.id,
          icon: a.icon,
          catalog: a.catalog,
        });
      }
    }
    appIcons.set(m);
    imageIcons.set(iconsByImage(apps));
    catalogIconItems.set(entries);
  } catch {
    loaded = false; // let a later caller retry
  }
}

// Icon for a stack: the copy kept in its own directory (survives the app
// leaving the catalog), else the live catalog by app id, else by display name
// (stacks installed before app_id was recorded whose name matches an id).
// "" = none, show a letter tile.
export function iconFor(
  icons: Record<string, string>,
  s: { name: string; icon?: string; iconRev?: string; displayName?: string; state?: { origin?: { app_id?: string } } },
): string {
  if (s.icon) return `/api/stacks/${encodeURIComponent(s.name)}/icon?v=${encodeURIComponent(s.iconRev || s.icon)}`;
  return icons[s.state?.origin?.app_id ?? ''] || icons[(s.displayName ?? '').toLowerCase()] || '';
}

// iconsByImage maps each catalog image repo to its app's icon. A stack's
// entry names its first service's image (crafting-apps -> photocraft), so
// when two apps claim one image the app named like the image wins.
export function iconsByImage(apps: { id: string; image?: string; icon?: string }[]): Record<string, string> {
  const out: Record<string, string> = {};
  for (const a of apps) {
    if (!a.image || !a.icon) continue;
    const named = a.image.split('/').pop() === a.id;
    if (!out[a.image] || named) out[a.image] = a.icon;
  }
  return out;
}

// serviceIcon is the icon of the app a service runs, by its image without
// tag or digest; "" for an image no catalog knows (a database).
export function serviceIcon(byImage: Record<string, string>, image?: string): string {
  if (!image) return '';
  let ref = image.split('@')[0];
  const colon = ref.lastIndexOf(':');
  if (colon > ref.lastIndexOf('/')) ref = ref.slice(0, colon);
  return byImage[ref] || '';
}

// Deterministic tile color for stacks with no catalog logo (WCAG AA >= 4.5:1 with white text).
export const TILE = ['#1c71d8', '#813d9c', '#9a2f9f', '#8a5a00', '#1b7a4b', '#c01c28', '#0e6f8c', '#7c5332'];
export const tile = (n: string) => TILE[[...n].reduce((a, c) => a + c.charCodeAt(0), 0) % TILE.length];
export function initial(n: string): string {
  const trimmed = n.trim();
  if (!trimmed) return '?';
  const clean = /[\p{L}\p{N}]/u.test(trimmed)
    ? trimmed.replace(/^[^\p{L}\p{N}]+|[^\p{L}\p{N}]+$/gu, '')
    : trimmed;
  const parts = clean
    .split(/[\s\-_./]+/)
    .flatMap((p) => p.split(/(?<=[a-z0-9])(?=[A-Z])/))
    .filter(Boolean);
  if (parts.length === 0) {
    return (Array.from(trimmed)[0] ?? '?').toUpperCase();
  }
  if (parts.length >= 2) {
    const a = Array.from(parts[0])[0] ?? '';
    const b = Array.from(parts[1])[0] ?? '';
    return a.toUpperCase() + b.toLowerCase();
  }
  const chars = Array.from(parts[0]);
  if (chars.length < 2) return (chars[0] ?? '?').toUpperCase();
  const second = chars.slice(1).find((c) => !/^[aeiou]$/i.test(c)) ?? chars[1];
  return chars[0].toUpperCase() + second.toLowerCase();
}
