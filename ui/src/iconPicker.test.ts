import { describe, expect, it } from 'vitest';
import {
  browseDashboardIcons,
  dashboardIconPreviewUrl,
  featuredDashboardIcons,
  filterCatalogIcons,
  filterDashboardIcons,
  iconExtensionForFile,
  suggestDashboardIcons,
  type CatalogIconItem,
  type DashboardIconItem,
} from './iconPicker';

describe('iconPicker helpers', () => {
  const catalog: CatalogIconItem[] = [
    { id: 'sonarr', name: 'Sonarr', icon: '/catalog/main/icons/sonarr.svg' },
    { id: 'radarr', name: 'Radarr', icon: '/catalog/main/icons/radarr.svg' },
    { id: 'plex', name: 'Plex Media Server', icon: '/catalog/main/icons/plex.png' },
  ];

  const dashboard: DashboardIconItem[] = [
    { slug: '13ft', ext: 'svg', aliases: ['paywall-remover', 'article-unblocker'] },
    { slug: 'radarr', ext: 'svg' },
    { slug: 'radarr-dark', ext: 'png' },
    { slug: 'sonarr', ext: 'svg' },
  ];

  it('prioritizes the stack appId and origin catalog when filtering catalog icons', () => {
    const out = filterCatalogIcons(catalog, '', 'sonarr', 10);
    expect(out[0].id).toBe('sonarr');

    const multi: CatalogIconItem[] = [
      { id: 'media', name: 'Media', icon: '/catalog/alpha/icons/media.svg', catalog: 'alpha' },
      { id: 'media', name: 'Media', icon: '/catalog/beta/icons/media.svg', catalog: 'beta' },
      { id: 'other', name: 'Other', icon: '/catalog/alpha/icons/other.svg', catalog: 'alpha' },
    ];
    const ranked = filterCatalogIcons(multi, '', 'media', 10, 'beta');
    expect(ranked[0].catalog).toBe('beta');
    expect(ranked[1].catalog).toBe('alpha');
  });

  it('returns empty dashboard list for blank queries and ranks exact/alias matches', () => {
    expect(filterDashboardIcons(dashboard, '   ')).toEqual([]);

    const bySlug = filterDashboardIcons(dashboard, 'radarr');
    expect(bySlug.map((x) => x.slug)).toEqual(['radarr', 'radarr-dark']);

    const byAlias = filterDashboardIcons(dashboard, 'paywall');
    expect(byAlias.map((x) => x.slug)).toEqual(['13ft']);
  });

  it('caps dashboard icon search results at the configured limit', () => {
    const many: DashboardIconItem[] = Array.from({ length: 80 }, (_, i) => ({
      slug: `app-${i}`,
      ext: 'svg',
    }));
    expect(filterDashboardIcons(many, 'app', 48)).toHaveLength(48);
  });

  it('builds CDN URLs and detects svg/png file extensions', () => {
    expect(dashboardIconPreviewUrl({ slug: 'radarr', ext: 'svg' })).toBe(
      'https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons@main/svg/radarr.svg',
    );
    expect(iconExtensionForFile('logo.SVG', '')).toBe('svg');
    expect(iconExtensionForFile('logo', 'image/png')).toBe('png');
    expect(iconExtensionForFile('logo.jpg', 'image/jpeg')).toBe('');
  });

  it('suggests matching dashboard icons from the stack name and skips generic suffixes', () => {
    const items: DashboardIconItem[] = [
      { slug: 'birdnet-go', ext: 'png' },
      { slug: 'birdnet-pi', ext: 'png' },
      { slug: 'golang', ext: 'svg' },
      { slug: 'plex', ext: 'svg' },
    ];
    expect(suggestDashboardIcons(items, 'birdnet-go').map((x) => x.slug)).toEqual([
      'birdnet-go',
      'birdnet-pi',
    ]);
    expect(suggestDashboardIcons(items, 'my-plex-4k').map((x) => x.slug)).toEqual(['plex']);
    expect(suggestDashboardIcons(items, 'app')).toEqual([]);
  });

  it('returns popular featured icons first and browses alphabetically with limit', () => {
    const items: DashboardIconItem[] = [
      { slug: 'zeta', ext: 'svg' },
      { slug: 'alpha', ext: 'svg' },
      { slug: 'jellyfin', ext: 'svg' },
      { slug: 'plex', ext: 'svg' },
    ];
    expect(featuredDashboardIcons(items, 3).map((x) => x.slug)).toEqual(['plex', 'jellyfin', 'alpha']);
    expect(browseDashboardIcons(items, 2).map((x) => x.slug)).toEqual(['alpha', 'jellyfin']);
  });
});
