import { describe, it, expect } from 'vitest';
import {
  canRestoreAppOnly,
  canToggleRestorePointKeep,
  historyEntryKey,
  isFreshInstallCopy,
  isRestorePointKeptForever,
  matchSnapshotsToEntries,
  notCoveredParts,
  zfsHintMountpoint,
} from './restorePoints';

describe('notCoveredParts', () => {
  it('returns null when nothing is excluded', () => {
    expect(notCoveredParts()).toBeNull();
    expect(notCoveredParts([])).toBeNull();
  });

  it('lists up to three paths verbatim', () => {
    expect(notCoveredParts(['/mnt/movies'])).toEqual({ shown: '/mnt/movies', extra: 0 });
    expect(notCoveredParts(['/mnt/a', '/mnt/b', '/mnt/c'])).toEqual({
      shown: '/mnt/a, /mnt/b, /mnt/c',
      extra: 0,
    });
  });

  it('summarizes paths beyond three with extra count', () => {
    expect(notCoveredParts(['/mnt/a', '/mnt/b', '/mnt/c', '/mnt/d', '/mnt/e'])).toEqual({
      shown: '/mnt/a, /mnt/b, /mnt/c',
      extra: 2,
    });
  });
});

describe('zfsHintMountpoint', () => {
  it('extracts mountpoint from zfs create command', () => {
    expect(zfsHintMountpoint('zfs create -o mountpoint=/apps zroot/apps')).toBe('/apps');
    expect(zfsHintMountpoint('zfs create -o mountpoint=/tank/apps tank/apps')).toBe('/tank/apps');
    expect(zfsHintMountpoint('')).toBe('/apps');
  });
});

describe('keep forever helpers', () => {
  it('marks manual points and keepForever automatic points as kept forever', () => {
    expect(isRestorePointKeptForever({ kind: 'manual' })).toBe(true);
    expect(isRestorePointKeptForever({ kind: 'scheduled', keepForever: true })).toBe(true);
    expect(isRestorePointKeptForever({ kind: 'update', keepForever: false })).toBe(false);
    expect(isRestorePointKeptForever({ kind: 'scheduled' })).toBe(false);
  });

  it('offers the Keep forever toggle only on automatic restore points', () => {
    expect(canToggleRestorePointKeep({ kind: 'manual' })).toBe(false);
    expect(canToggleRestorePointKeep({ kind: 'scheduled' })).toBe(true);
    expect(canToggleRestorePointKeep({ kind: 'update' })).toBe(true);
  });

  it('offers App only restore exclusively on pre-update snapshots', () => {
    expect(canRestoreAppOnly({ kind: 'update' })).toBe(true);
    expect(canRestoreAppOnly({ kind: 'pre-update' })).toBe(true);
    expect(canRestoreAppOnly({ kind: 'scheduled' })).toBe(false);
    expect(canRestoreAppOnly({ kind: 'manual' })).toBe(false);
  });

  it('recognizes fresh-install set-aside kept copies', () => {
    expect(isFreshInstallCopy({ kind: 'fresh-install' })).toBe(true);
    expect(isFreshInstallCopy({ kind: 'fresh' })).toBe(true);
    expect(isFreshInstallCopy({ kind: 'rollback' })).toBe(false);
  });
});

describe('matchSnapshotsToEntries', () => {
  it('pairs failed update entries with their pre-update snapshot', () => {
    const failedUpdate = {
      at: '2026-12-04T12:05:00Z',
      action: 'update',
      result: 'failed',
      message: 'manifest unknown',
    };
    const failedManual = {
      at: '2026-12-04T12:02:00Z',
      action: 'snapshot',
      result: 'failed',
    };
    const snaps = [
      {
        name: 'zroot/containers/app@fjord-update-1',
        kind: 'update',
        createdAt: '2026-12-04T12:04:50Z',
      },
      {
        name: 'zroot/containers/app@fjord-manual-1',
        kind: 'manual',
        createdAt: '2026-12-04T12:01:55Z',
      },
    ];
    const matched = matchSnapshotsToEntries([failedUpdate, failedManual], snaps);
    expect(matched.get(historyEntryKey(failedUpdate, 0))?.name).toBe('zroot/containers/app@fjord-update-1');
    expect(matched.get(historyEntryKey(failedManual, 1))).toBeUndefined();
  });
});
