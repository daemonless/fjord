import { describe, expect, it } from 'vitest';
import { buildGlobalBannerQueue, isCleanDoneJob, isSingleStackJobFor, pickActiveBanner } from './bannerQueue';
import type { Condition } from './conditions';
import type { BgJob } from './jobs';

const critCond: Condition = {
  id: 'podman-down',
  severity: 'critical',
  scope: 'engine',
  title: 'Podman socket is not answering',
};

const warnCond: Condition = {
  id: 'zfs-space',
  severity: 'warning',
  scope: 'host',
  title: 'ZFS pool is 84% full',
};

const runningJob: BgJob = {
  id: 'j1',
  kind: 'update-all',
  title: 'Updating 5 stacks',
  status: 'running',
  startedAt: '2026-12-17T00:00:00Z',
  total: 5,
  done: 2,
};

const doneJob: BgJob = {
  id: 'j2',
  kind: 'auto-update',
  title: 'Automatic updates',
  status: 'done',
  startedAt: '2026-12-17T00:00:00Z',
  total: 3,
  done: 3,
  summary: 'All 3 stacks updated cleanly.',
};

const failedJob: BgJob = {
  id: 'j3',
  kind: 'update-all',
  title: 'Update all',
  status: 'failed',
  startedAt: '2026-12-17T00:00:00Z',
  total: 3,
  done: 2,
  items: [
    { name: 'radarr', status: 'failed', detail: 'health check failed' },
  ],
};

const singleMigrateJob: BgJob = {
  id: 'j4',
  kind: 'migrate-dataset',
  title: 'Migrating radarr',
  status: 'running',
  startedAt: '2026-12-17T00:00:00Z',
  total: 1,
  done: 0,
  current: 'radarr',
  items: [{ name: 'radarr', status: 'running' }],
};

describe('bannerQueue', () => {
  it('orders critical condition > running job > failed job > warning condition', () => {
    const q = buildGlobalBannerQueue({
      conditions: [warnCond, critCond],
      jobs: [failedJob, runningJob],
      currentView: 'stacks',
      systemTab: 'checks',
      selectedStack: null,
    });
    expect(q.map((x) => x.id)).toEqual(['cond:podman-down', 'job:j1', 'job:j3', 'cond:zfs-space']);
  });

  it('drops cleanly finished jobs from the global slot', () => {
    expect(isCleanDoneJob(doneJob)).toBe(true);
    expect(isCleanDoneJob(failedJob)).toBe(false);
    const q = buildGlobalBannerQueue({
      conditions: [],
      jobs: [doneJob],
      currentView: 'store',
      systemTab: 'checks',
      selectedStack: null,
    });
    expect(q).toEqual([]);
  });

  it('suppresses host conditions when viewing System -> Checks', () => {
    const q = buildGlobalBannerQueue({
      conditions: [critCond, warnCond],
      jobs: [runningJob],
      currentView: 'system',
      systemTab: 'checks',
      selectedStack: null,
    });
    expect(q.map((x) => x.id)).toEqual(['job:j1']);
  });

  it('keeps host conditions on System -> Cleanup and History', () => {
    const q = buildGlobalBannerQueue({
      conditions: [warnCond],
      jobs: [],
      currentView: 'system',
      systemTab: 'cleanup',
      selectedStack: null,
    });
    expect(q.map((x) => x.id)).toEqual(['cond:zfs-space']);
  });

  it('suppresses a single-stack job on that stack page, but keeps multi-stack jobs', () => {
    expect(isSingleStackJobFor(singleMigrateJob, 'radarr')).toBe(true);
    expect(isSingleStackJobFor(singleMigrateJob, 'sonarr')).toBe(false);
    expect(isSingleStackJobFor(runningJob, 'radarr')).toBe(false);

    const q = buildGlobalBannerQueue({
      conditions: [],
      jobs: [singleMigrateJob, runningJob],
      currentView: 'stacks',
      systemTab: 'checks',
      selectedStack: 'radarr',
    });
    expect(q.map((x) => x.id)).toEqual(['job:j1']);
  });

  it('picks the requested active item or falls back to the first item', () => {
    const items = [{ id: 'a' }, { id: 'b' }];
    expect(pickActiveBanner(items, 'b')?.id).toBe('b');
    expect(pickActiveBanner(items, 'missing')?.id).toBe('a');
    expect(pickActiveBanner([], 'a')).toBeNull();
  });
});
