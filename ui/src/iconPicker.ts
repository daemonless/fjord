import { DISTRO_PATHS, type DistroID } from './distroPaths';

export type CatalogIconItem = {
  id: string;
  name: string;
  icon: string;
  catalog?: string;
};

export type DashboardIconItem = {
  slug: string;
  ext: 'svg' | 'png';
  aliases?: string[];
};

export type OsIconItem = {
  id: DistroID;
  name: string;
  color: string;
};

export type PendingIconSelection = {
  request: Record<string, unknown>;
  previewUrl: string;
  label: string;
};

export const OS_ICONS: OsIconItem[] = [
  { id: 'freebsd', name: 'FreeBSD', color: '#ab2b28' },
  { id: 'fedora', name: 'Fedora', color: '#2962a4' },
  { id: 'debian', name: 'Debian', color: '#a81d33' },
  { id: 'ubuntu', name: 'Ubuntu', color: '#b53a0f' },
  { id: 'alpine', name: 'Alpine', color: '#0d597f' },
  { id: 'arch', name: 'Arch', color: '#0e6491' },
  { id: 'rocky', name: 'Rocky', color: '#08704d' },
  { id: 'alma', name: 'AlmaLinux', color: '#0f4266' },
  { id: 'void', name: 'Void', color: '#35664b' },
  { id: 'opensuse', name: 'openSUSE', color: '#3f6d10' },
  { id: 'nixos', name: 'NixOS', color: '#3a5ca6' },
  { id: 'linux', name: 'Linux', color: '#eab308' },
];

export function filterOsIcons(query: string): OsIconItem[] {
  const q = query.trim().toLowerCase();
  if (!q) return OS_ICONS;
  return OS_ICONS.filter(
    (it) => it.id.includes(q) || it.name.toLowerCase().includes(q),
  );
}

const LIGHT_OS_PLATE = '#f4f4f6';
const DARK_OS_PLATE = '#28282c';

export function osIconPlate(item: OsIconItem): string {
  return item.id === 'linux' ? DARK_OS_PLATE : LIGHT_OS_PLATE;
}

export function buildOsIconSvg(item: OsIconItem): string {
  const plate = osIconPlate(item);
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 28 28" width="64" height="64"><rect width="28" height="28" rx="6" fill="${plate}"/><g transform="translate(2 2)"><path fill="${item.color}" d="${DISTRO_PATHS[item.id]}"/></g></svg>`;
}

export function svgToBase64(svg: string): string {
  const bytes = new TextEncoder().encode(svg);
  return arrayBufferToBase64(bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength));
}

export const MAX_ICON_BYTES = 512 * 1024;
export const DASHBOARD_ICONS_CDN = 'https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons@main';

export function dashboardIconPreviewUrl(item: DashboardIconItem): string {
  return `${DASHBOARD_ICONS_CDN}/${item.ext}/${encodeURIComponent(item.slug)}.${item.ext}`;
}

export function filterCatalogIcons(
  items: CatalogIconItem[],
  query: string,
  preferredId = '',
  limit = 24,
  preferredCatalog = '',
): CatalogIconItem[] {
  const q = query.trim().toLowerCase();
  const matched = q
    ? items.filter((it) => it.id.toLowerCase().includes(q) || it.name.toLowerCase().includes(q))
    : items.slice();

  matched.sort((a, b) => {
    if (preferredId) {
      const aRank = catalogOriginRank(a, preferredId, preferredCatalog);
      const bRank = catalogOriginRank(b, preferredId, preferredCatalog);
      if (aRank !== bRank) return aRank - bRank;
    }
    if (q) {
      const aScore = catalogMatchRank(a, q);
      const bScore = catalogMatchRank(b, q);
      if (aScore !== bScore) return aScore - bScore;
    }
    return a.name.localeCompare(b.name);
  });

  return matched.slice(0, limit);
}

function catalogOriginRank(item: CatalogIconItem, preferredId: string, preferredCatalog: string): number {
  if (item.id !== preferredId) return 2;
  if (preferredCatalog && item.catalog === preferredCatalog) return 0;
  return 1;
}

function catalogMatchRank(item: CatalogIconItem, q: string): number {
  const id = item.id.toLowerCase();
  const name = item.name.toLowerCase();
  if (id === q || name === q) return 0;
  if (id.startsWith(q) || name.startsWith(q)) return 1;
  return 2;
}

export function filterDashboardIcons(
  items: DashboardIconItem[],
  query: string,
  limit = 48,
): DashboardIconItem[] {
  const q = query.trim().toLowerCase();
  if (!q) return [];

  const scored: { item: DashboardIconItem; rank: number }[] = [];
  for (const item of items) {
    const rank = dashboardMatchRank(item, q);
    if (rank >= 0) scored.push({ item, rank });
  }

  scored.sort((a, b) => a.rank - b.rank || a.item.slug.localeCompare(b.item.slug));
  return scored.slice(0, limit).map((s) => s.item);
}

const GENERIC_NAME_TOKENS = new Set([
  'app', 'apps', 'server', 'service', 'stack', 'web', 'ui', 'api', 'db',
  'go', 'py', 'js', 'ts', 'rs', 'io', 'net', 'dev', 'prod', 'test', 'new',
  'my', 'the', 'home', 'lan', '4k', 'hd',
]);

// Suggest dashboard icons matching a stack's name (e.g. "birdnet-go" ->
// birdnet-go, birdnet-pi) so users see relevant choices before typing.
export function suggestDashboardIcons(
  items: DashboardIconItem[],
  stackName: string,
  limit = 6,
): DashboardIconItem[] {
  const full = stackName.trim().toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');
  if (!full || !items.length) return [];

  const queries: string[] = [full];
  for (const part of full.split('-')) {
    if (part.length >= 3 && !GENERIC_NAME_TOKENS.has(part) && !queries.includes(part)) {
      queries.push(part);
    }
  }

  const best = new Map<string, { item: DashboardIconItem; rank: number }>();
  for (let qi = 0; qi < queries.length; qi++) {
    const q = queries[qi];
    for (const item of items) {
      const r = dashboardMatchRank(item, q);
      if (r < 0) continue;
      // Prefer full-name matches over split-token matches.
      const score = qi * 10 + r;
      const prev = best.get(item.slug);
      if (!prev || score < prev.rank) best.set(item.slug, { item, rank: score });
    }
  }

  return [...best.values()]
    .sort((a, b) => a.rank - b.rank || a.item.slug.localeCompare(b.item.slug))
    .slice(0, limit)
    .map((x) => x.item);
}

const POPULAR_DASHBOARD_SLUGS = [
  'home-assistant', 'plex', 'jellyfin', 'immich', 'nextcloud', 'grafana',
  'sonarr', 'radarr', 'pihole', 'adguard-home', 'caddy', 'nginx',
  'postgresql', 'redis', 'gitea', 'forgejo', 'vaultwarden', 'uptime-kuma',
  'syncthing', 'tailscale', 'wireguard', 'prometheus', 'docker', 'freebsd',
];

// Featured preview for the "All" view (popular self-hosted slugs first, then
// alphabetical fallback) so users see recognizable icons immediately.
export function featuredDashboardIcons(items: DashboardIconItem[], limit = 12): DashboardIconItem[] {
  if (!items.length) return [];
  const bySlug = new Map(items.map((it) => [it.slug, it]));
  const out: DashboardIconItem[] = [];
  const seen = new Set<string>();
  for (const slug of POPULAR_DASHBOARD_SLUGS) {
    const it = bySlug.get(slug);
    if (it && !seen.has(it.slug)) {
      out.push(it);
      seen.add(it.slug);
      if (out.length >= limit) return out;
    }
  }
  const sorted = items.slice().sort((a, b) => a.slug.localeCompare(b.slug));
  for (const it of sorted) {
    if (!seen.has(it.slug)) {
      out.push(it);
      if (out.length >= limit) break;
    }
  }
  return out;
}

export function browseDashboardIcons(items: DashboardIconItem[], limit = 48): DashboardIconItem[] {
  return items
    .slice()
    .sort((a, b) => a.slug.localeCompare(b.slug))
    .slice(0, limit);
}

function dashboardMatchRank(item: DashboardIconItem, q: string): number {
  const slug = item.slug.toLowerCase();
  if (slug === q) return 0;
  if (item.aliases?.some((a) => a === q)) return 1;
  if (slug.startsWith(q)) return 2;
  if (item.aliases?.some((a) => a.startsWith(q))) return 3;
  if (slug.includes(q)) return 4;
  if (item.aliases?.some((a) => a.includes(q))) return 5;
  return -1;
}

export function iconExtensionForFile(name: string, mime = ''): 'svg' | 'png' | '' {
  const lowerName = name.trim().toLowerCase();
  const lowerMime = mime.trim().toLowerCase();
  if (lowerName.endsWith('.svg') || lowerMime === 'image/svg+xml') return 'svg';
  if (lowerName.endsWith('.png') || lowerMime === 'image/png') return 'png';
  return '';
}

export function arrayBufferToBase64(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer);
  let binary = '';
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(binary);
}
