import { describe, it, expect, afterEach } from 'vitest';
import {
  dateParts,
  setEffectiveTimezone,
  supportedTimezones,
  isTimezoneVar,
  matchTimezoneOptions,
} from './timezone';
import { formatTime } from './timeFormat';
import { isoDate, isoDateTime, isoTime } from './when';

describe('timezone helpers', () => {
  afterEach(() => {
    setEffectiveTimezone('');
  });

  it('extracts date parts and ISO offsets for named timezones', () => {
    // 2026-01-15T18:30:05Z
    const d = new Date('2026-01-15T18:30:05Z');

    const utc = dateParts(d, 'UTC');
    expect(utc).toEqual({ year: 2026, month: 1, day: 15, hour: 18, minute: 30, second: 5, offset: 'Z' });

    const ny = dateParts(d, 'America/New_York');
    expect(ny).toEqual({ year: 2026, month: 1, day: 15, hour: 13, minute: 30, second: 5, offset: '-05:00' });

    const kolkata = dateParts(d, 'Asia/Kolkata');
    expect(kolkata).toEqual({ year: 2026, month: 1, day: 16, hour: 0, minute: 0, second: 5, offset: '+05:30' });
  });

  it('formats time and when helpers in the effective timezone', () => {
    const d = new Date('2026-01-15T18:30:05Z');
    expect(formatTime(d, '24', false, 'America/New_York')).toBe('13:30');
    expect(formatTime(d, '12', false, 'America/New_York')).toBe('1:30 PM');
    expect(formatTime(d, 'iso', true, 'America/New_York')).toBe('13:30:05-05:00');
    expect(formatTime(d, 'iso', false, 'UTC')).toBe('18:30Z');

    setEffectiveTimezone('Asia/Tokyo');
    expect(isoDate(d)).toBe('2026-01-16');
    expect(isoTime(d)).toBe('03:30');
    expect(isoDateTime(d)).toBe('2026-01-16 03:30');
    expect(isoDate(d, true)).toBe('2026-01-15');
  });

  it('lists UTC first and includes extras', () => {
    const zones = supportedTimezones(['America/New_York']);
    expect(zones[0]).toBe('UTC');
    expect(zones).toContain('America/New_York');
  });

  it('recognizes TZ variables', () => {
    expect(isTimezoneVar('TZ')).toBe(true);
    expect(isTimezoneVar('APP_TZ', 'timezone')).toBe(true);
    expect(isTimezoneVar('PUID', 'int')).toBe(false);
  });

  it('keeps Automatic and all zones visible on reopen before typing, then filters once editing', () => {
    const zones = ['UTC', 'America/New_York', 'Europe/London', 'Pacific/Auckland'];
    const initial = matchTimezoneOptions(zones, 'America/New_York', false, true, 'Automatic (UTC)');
    expect(initial.map((o) => o.label)).toEqual([
      'Automatic (UTC)',
      'UTC',
      'America/New_York',
      'Europe/London',
      'Pacific/Auckland',
    ]);

    const typed = matchTimezoneOptions(zones, 'new york', true, true, 'Automatic (UTC)');
    expect(typed).toEqual([{ value: 'America/New_York', label: 'America/New_York' }]);
  });
});
