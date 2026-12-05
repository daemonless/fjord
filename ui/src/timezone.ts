import { writable } from 'svelte/store';

// Effective IANA timezone from fjordd (/api/about and /api/settings/timezone).
// Empty before /api/about loads (falls back to the browser's local timezone).
let activeTimezone = '';
let overrideTimezone = '';

export const effectiveTimezone = writable<string>('');

export function currentTimezone(): string {
  return activeTimezone;
}

export function configuredTimezone(): string {
  return overrideTimezone;
}

export function setEffectiveTimezone(tz: string, configured?: string) {
  const clean = (tz || '').trim();
  activeTimezone = clean;
  if (configured !== undefined) overrideTimezone = (configured || '').trim();
  effectiveTimezone.set(clean);
}

export function isTimezoneVar(name: string, type?: string): boolean {
  return type === 'timezone' || name === 'TZ';
}

export type TimezoneOption = { value: string; label: string };

export function matchTimezoneOptions(
  zones: string[],
  query: string,
  filtering: boolean,
  allowAuto: boolean,
  autoLabel: string,
): TimezoneOption[] {
  const normalizedQuery = filtering ? query.trim().toLowerCase().replace(/\s+/g, '_') : '';
  const out: TimezoneOption[] = [];
  if (allowAuto) {
    const autoMatch =
      !normalizedQuery ||
      'automatic'.includes(normalizedQuery) ||
      'auto'.includes(normalizedQuery) ||
      'host'.includes(normalizedQuery) ||
      autoLabel.toLowerCase().includes(normalizedQuery);
    if (autoMatch) out.push({ value: '', label: autoLabel });
  }
  const limit = normalizedQuery ? 100 : zones.length + 1;
  for (const z of zones) {
    if (!normalizedQuery || z.toLowerCase().includes(normalizedQuery)) {
      out.push({ value: z, label: z });
      if (out.length >= limit) break;
    }
  }
  return out;
}

const FALLBACK_ZONES = [
  'UTC',
  'America/New_York',
  'America/Chicago',
  'America/Denver',
  'America/Los_Angeles',
  'America/Anchorage',
  'Pacific/Honolulu',
  'America/Toronto',
  'America/Vancouver',
  'America/Sao_Paulo',
  'Europe/London',
  'Europe/Dublin',
  'Europe/Paris',
  'Europe/Berlin',
  'Europe/Amsterdam',
  'Europe/Stockholm',
  'Europe/Warsaw',
  'Europe/Athens',
  'Asia/Dubai',
  'Asia/Kolkata',
  'Asia/Singapore',
  'Asia/Tokyo',
  'Asia/Seoul',
  'Australia/Sydney',
  'Pacific/Auckland',
];

let cachedZones: string[] | null = null;

export function supportedTimezones(extra: string[] = []): string[] {
  if (!cachedZones) {
    let list: string[] = [];
    try {
      const intl = Intl as typeof Intl & { supportedValuesOf?: (key: string) => string[] };
      if (typeof intl.supportedValuesOf === 'function') {
        list = intl.supportedValuesOf('timeZone');
      }
    } catch {
      list = [];
    }
    const set = new Set<string>(list.length ? list : FALLBACK_ZONES);
    set.add('UTC');
    cachedZones = Array.from(set).sort((a, b) => (a === 'UTC' ? -1 : b === 'UTC' ? 1 : a.localeCompare(b)));
  }
  const extras = extra.map((z) => z.trim()).filter((z) => z && !cachedZones!.includes(z));
  return extras.length ? [...extras, ...cachedZones] : cachedZones;
}

export type DateParts = {
  year: number;
  month: number;
  day: number;
  hour: number;
  minute: number;
  second: number;
  offset: string; // 'Z' | '+HH:MM' | '-HH:MM'
};

const pad = (n: number) => String(n).padStart(2, '0');

const formatterCache = new Map<string, Intl.DateTimeFormat | null>();

function getFormatter(tz: string): Intl.DateTimeFormat | null {
  if (formatterCache.has(tz)) return formatterCache.get(tz) ?? null;
  try {
    const fmt = new Intl.DateTimeFormat('en-US', {
      timeZone: tz,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hourCycle: 'h23',
      timeZoneName: 'longOffset',
    });
    formatterCache.set(tz, fmt);
    return fmt;
  } catch {
    formatterCache.set(tz, null);
    return null;
  }
}

function parseLongOffset(raw: string): string {
  if (!raw || raw === 'GMT' || raw === 'UTC' || raw === 'GMT+00:00' || raw === 'GMT-00:00') return 'Z';
  const m = raw.match(/([+-])(\d{1,2})(?::?(\d{2}))?$/);
  if (!m) return 'Z';
  const hh = pad(Number(m[2]));
  const mm = pad(Number(m[3] || '0'));
  if (hh === '00' && mm === '00') return 'Z';
  return `${m[1]}${hh}:${mm}`;
}

function localOffset(d: Date): string {
  const off = -d.getTimezoneOffset();
  if (off === 0) return 'Z';
  const sign = off >= 0 ? '+' : '-';
  const abs = Math.abs(off);
  return `${sign}${pad(Math.floor(abs / 60))}:${pad(abs % 60)}`;
}

export function dateParts(d: Date, tz = activeTimezone): DateParts {
  if (tz) {
    const fmt = getFormatter(tz);
    if (fmt) {
      let year = 0;
      let month = 1;
      let day = 1;
      let hour = 0;
      let minute = 0;
      let second = 0;
      let offset = 'Z';
      for (const p of fmt.formatToParts(d)) {
        switch (p.type) {
          case 'year':
            year = Number(p.value);
            break;
          case 'month':
            month = Number(p.value);
            break;
          case 'day':
            day = Number(p.value);
            break;
          case 'hour':
            hour = Number(p.value) % 24;
            break;
          case 'minute':
            minute = Number(p.value);
            break;
          case 'second':
            second = Number(p.value);
            break;
          case 'timeZoneName':
            offset = parseLongOffset(p.value);
            break;
        }
      }
      return { year, month, day, hour, minute, second, offset };
    }
  }
  return {
    year: d.getFullYear(),
    month: d.getMonth() + 1,
    day: d.getDate(),
    hour: d.getHours(),
    minute: d.getMinutes(),
    second: d.getSeconds(),
    offset: localOffset(d),
  };
}
