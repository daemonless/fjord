import { describe, expect, it } from 'vitest';
import { iconFor, iconsByImage, initial, serviceIcon } from './appIcons';

// crafting-apps' ten services each showed the same placeholder: every one is
// an app in the catalog, found by its image.
describe('service icons', () => {
  const byImage = iconsByImage([
    { id: 'crafting-apps', image: 'ghcr.io/daemonless/photocraft', icon: 'icons/crafting-apps.svg' },
    { id: 'photocraft', image: 'ghcr.io/daemonless/photocraft', icon: 'icons/photocraft.png' },
    { id: 'wordcraft', image: 'ghcr.io/daemonless/wordcraft', icon: 'icons/wordcraft.png' },
    { id: 'noicon', image: 'ghcr.io/daemonless/noicon' },
  ]);
  it('finds the app by the image, tag and digest aside', () => {
    expect(serviceIcon(byImage, 'ghcr.io/daemonless/wordcraft:latest')).toBe('icons/wordcraft.png');
    expect(serviceIcon(byImage, 'ghcr.io/daemonless/wordcraft:pkg@sha256:abc')).toBe('icons/wordcraft.png');
  });
  it('prefers the app named like the image over a stack that names it', () => {
    expect(serviceIcon(byImage, 'ghcr.io/daemonless/photocraft:latest')).toBe('icons/photocraft.png');
  });
  it('has nothing for an image no catalog knows', () => {
    expect(serviceIcon(byImage, 'ghcr.io/daemonless/mariadb:11.4')).toBe('');
    expect(serviceIcon(byImage, 'ghcr.io/daemonless/noicon:latest')).toBe('');
    expect(serviceIcon(byImage, undefined)).toBe('');
  });
});

describe('iconFor cache-busting', () => {
  const catalog = { radarr: '/catalog/main/icons/radarr.svg' };

  it('uses iconRev when present so replacing icon.svg reloads immediately', () => {
    expect(iconFor(catalog, { name: 'radarr', icon: 'icon.svg', iconRev: '1234-56' })).toBe(
      '/api/stacks/radarr/icon?v=1234-56',
    );
  });

  it('falls back to icon filename when iconRev is absent', () => {
    expect(iconFor(catalog, { name: 'radarr', icon: 'icon.png' })).toBe('/api/stacks/radarr/icon?v=icon.png');
  });

  it('falls back to catalog icon when no stack icon exists', () => {
    expect(iconFor(catalog, { name: 'my-radarr', state: { origin: { app_id: 'radarr' } } })).toBe(
      '/catalog/main/icons/radarr.svg',
    );
  });
});

describe('initial monograms', () => {
  it('generates two-letter monograms for single, multi-word, and camelCase names', () => {
    expect(initial('Immich')).toBe('Im');
    expect(initial('bafe')).toBe('Bf');
    expect(initial('devbox')).toBe('Dv');
    expect(initial('radarr')).toBe('Rd');
    expect(initial('ai')).toBe('Ai');
    expect(initial('Uptime Kuma')).toBe('Uk');
    expect(initial('birdnet-go')).toBe('Bg');
    expect(initial('OpenTodo')).toBe('Ot');
    expect(initial('Paperless-ngx')).toBe('Pn');
    expect(initial('x')).toBe('X');
  });

  it('never crashes on empty, delimiter-only, punctuated, or supplementary Unicode names', () => {
    expect(initial('')).toBe('?');
    expect(initial('   ')).toBe('?');
    expect(initial('-')).toBe('-');
    expect(initial('---')).toBe('-');
    expect(initial('...')).toBe('.');
    expect(initial('///')).toBe('/');
    expect(initial('(dev)')).toBe('Dv');
    expect(initial('🚀 app')).toBe('Ap');
    expect(initial('🚀')).toBe('🚀');
  });
});
