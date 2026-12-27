import { describe, it, expect } from 'vitest';
import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { TILE } from './appIcons';
import { buildOsIconSvg, OS_ICONS, osIconPlate } from './iconPicker';

function srgbToLinear(c: number): number {
  const s = c / 255;
  return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
}

function luminance(hex: string): number {
  const h = hex.replace('#', '');
  const r = parseInt(h.slice(0, 2), 16);
  const g = parseInt(h.slice(2, 4), 16);
  const b = parseInt(h.slice(4, 6), 16);
  return 0.2126 * srgbToLinear(r) + 0.7152 * srgbToLinear(g) + 0.0722 * srgbToLinear(b);
}

function contrastRatio(a: string, b: string): number {
  const la = luminance(a);
  const lb = luminance(b);
  return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
}

function parseTokens(block: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const m of block.matchAll(/(--color-fjord-[a-z0-9-]+):\s*(#[0-9a-fA-F]{6})/g)) {
    out[m[1]] = m[2];
  }
  return out;
}

describe('P0 UX and accessibility regressions', () => {
  const srcDir = __dirname;

  it('passes WCAG AA contrast ratios for light and dark theme tokens', () => {
    const css = readFileSync(join(srcDir, 'app.css'), 'utf8');
    const themeBlock = css.match(/@theme\s*\{([\s\S]*?)\}/)?.[1] ?? '';
    const lightBlock = css.match(/:root\[data-theme='light'\]\s*\{([\s\S]*?)\}/)?.[1] ?? '';
    const dark = parseTokens(themeBlock);
    const light = parseTokens(lightBlock);

    expect(contrastRatio('#ffffff', dark['--color-fjord-accent'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio('#ffffff', light['--color-fjord-accent'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio('#ffffff', dark['--color-fjord-danger'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio('#ffffff', light['--color-fjord-danger'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(dark['--color-fjord-accent-text'], dark['--color-fjord-card'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(dark['--color-fjord-accent-text'], dark['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(dark['--color-fjord-danger-text'], dark['--color-fjord-card'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(dark['--color-fjord-danger-text'], dark['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-danger-text'], light['--color-fjord-card'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-danger-text'], light['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);

    expect(contrastRatio(light['--color-fjord-warning'], light['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-success'], light['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-fg-dim'], light['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-fg-faint'], light['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-accent-text'], light['--color-fjord-bg'])).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(light['--color-fjord-accent-text'], light['--color-fjord-card'])).toBeGreaterThanOrEqual(4.5);
    for (const c of TILE) {
      expect(contrastRatio('#ffffff', c), `TILE ${c} vs white`).toBeGreaterThanOrEqual(4.5);
    }
    for (const os of OS_ICONS) {
      const plate = osIconPlate(os);
      expect(contrastRatio(os.color, plate), `OS icon ${os.id} on ${plate}`).toBeGreaterThanOrEqual(4.5);
      expect(buildOsIconSvg(os)).toContain(`<rect width="28" height="28" rx="6" fill="${plate}"/>`);
    }
  });

  it('contains zero em-dashes in active French and English .po entries', () => {
    for (const rel of ['locales/en.po', 'locales/fr.po', 'locales/helpers/en.po', 'locales/helpers/fr.po']) {
      const po = readFileSync(join(srcDir, rel), 'utf8');
      const active = po
        .split(/\n{2,}/)
        .filter((b) => !b.split('\n').some((l) => l.startsWith('#~')));
      const hits = active.filter((b) => b.includes('\u2014'));
      expect(hits, `${rel} has active em-dashes`).toEqual([]);
    }
  });

  it('uses statusKey rather than translated label for Dashboard status dots', () => {
    const dashboard = readFileSync(join(srcDir, 'Dashboard.svelte'), 'utf8');
    expect(dashboard).not.toContain('DOT[label(');
    expect(dashboard).toContain('DOT[statusKey(s.status)]');
  });

  it('contains zero em-dashes in Svelte and TypeScript source files', () => {
    const files: string[] = [];
    const walk = (dir: string) => {
      for (const entry of readdirSync(dir, { withFileTypes: true })) {
        const p = join(dir, entry.name);
        if (entry.isDirectory()) walk(p);
        else if (entry.name.endsWith('.svelte') || entry.name.endsWith('.ts')) files.push(p);
      }
    };
    walk(srcDir);
    const hits = files.filter((f) => readFileSync(f, 'utf8').includes('\u2014'));
    expect(hits).toEqual([]);
  });

  it('has complete active French and English .po catalogs without untranslated entries', () => {
    for (const rel of ['locales/en.po', 'locales/fr.po', 'locales/helpers/en.po', 'locales/helpers/fr.po']) {
      const po = readFileSync(join(srcDir, rel), 'utf8');
      const blocks = po.split(/\n{2,}/);
      const missing: string[] = [];
      for (const b of blocks) {
        const lines = b.split('\n');
        if (lines.some((l) => l.startsWith('#~'))) continue;
        if (lines.includes('msgid ""') && lines.some((l) => l.startsWith('"Source-Language:'))) continue;
        const idx = lines.indexOf('msgstr ""');
        if (idx !== -1 && !lines[idx + 1]?.startsWith('"')) missing.push(b);
      }
      expect(missing, `${rel} has untranslated entries`).toEqual([]);
    }
  });

  it('uses copyText or a plain-HTTP execCommand fallback instead of raw navigator.clipboard.writeText', () => {
    const files: string[] = [];
    const walk = (dir: string) => {
      for (const entry of readdirSync(dir, { withFileTypes: true })) {
        const p = join(dir, entry.name);
        if (entry.isDirectory()) walk(p);
        else if ((entry.name.endsWith('.svelte') || entry.name.endsWith('.ts')) && !entry.name.endsWith('.test.ts')) {
          files.push(p);
        }
      }
    };
    walk(srcDir);
    const hits: string[] = [];
    for (const f of files) {
      const rel = f.slice(srcDir.length + 1);
      if (rel === 'clipboard.ts') continue;
      const content = readFileSync(f, 'utf8');
      if (!content.includes('navigator.clipboard.writeText')) continue;
      if ((rel === 'LogView.svelte' || rel === 'Terminal.svelte') && content.includes("execCommand('copy')")) continue;
      hits.push(rel);
    }
    expect(hits).toEqual([]);
  });

  it('does not reference undefined fjord-ok theme classes anywhere in ui/src', () => {
    const files: string[] = [];
    const walk = (dir: string) => {
      for (const entry of readdirSync(dir, { withFileTypes: true })) {
        const p = join(dir, entry.name);
        if (entry.isDirectory()) walk(p);
        else if (entry.name.endsWith('.svelte') || entry.name.endsWith('.ts') || entry.name.endsWith('.css')) {
          files.push(p);
        }
      }
    };
    walk(srcDir);
    const hits = files
      .filter((f) => !f.endsWith('uxP0.test.ts'))
      .filter((f) => /\bfjord-ok\b/.test(readFileSync(f, 'utf8')))
      .map((f) => f.slice(srcDir.length + 1));
    expect(hits).toEqual([]);
  });
});
