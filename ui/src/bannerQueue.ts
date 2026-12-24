import type { Condition } from './conditions';
import type { BgJob } from './jobs';

export type BannerTone = 'info' | 'warning' | 'danger' | 'success' | 'neutral';

export type QueueEntry = {
  id: string;
  title: string;
  tone: BannerTone;
  subtitle?: string;
};

export type GlobalBannerItem =
  | {
      kind: 'condition';
      id: string;
      priority: number;
      tone: BannerTone;
      title: string;
      condition: Condition;
    }
  | {
      kind: 'job';
      id: string;
      priority: number;
      tone: BannerTone;
      title: string;
      job: BgJob;
    };

export type GlobalQueueInput = {
  conditions: Condition[];
  jobs: BgJob[];
  currentView: string;
  systemTab: string;
  selectedStack: string | null;
};

// A job that finished cleanly with no failed items clears into a toast and
// History instead of camping in the global banner across every page.
export function isCleanDoneJob(job: BgJob): boolean {
  if (job.status !== 'done') return false;
  return !(job.items || []).some((it) => it.status === 'failed');
}

// A single-stack background job is already shown on that stack's own page.
export function isSingleStackJobFor(job: BgJob, selectedStack: string | null): boolean {
  if (!selectedStack) return false;
  const items = job.items || [];
  if (items.length === 1 && items[0].name === selectedStack && job.total <= 1) return true;
  if (job.kind === 'migrate-dataset' && job.current === selectedStack) return true;
  return false;
}

export function jobTone(job: BgJob): BannerTone {
  if (job.status === 'failed') return 'danger';
  if (job.status === 'stopped') return 'warning';
  if (job.status === 'done') return 'success';
  return 'info';
}

export function conditionTone(c: Condition): BannerTone {
  if (c.severity === 'critical') return 'danger';
  if (c.severity === 'warning') return 'warning';
  return 'info';
}

export function buildGlobalBannerQueue(input: GlobalQueueInput): GlobalBannerItem[] {
  const out: GlobalBannerItem[] = [];
  const onChecksPage = !input.selectedStack && input.currentView === 'system' && input.systemTab === 'checks';
  const onSettingsPage = !input.selectedStack && input.currentView === 'settings';

  if (!onChecksPage) {
    for (const c of input.conditions || []) {
      if (onSettingsPage && c.id === 'app-data-zfs') continue;
      const priority = c.severity === 'critical' ? 1 : c.severity === 'warning' ? 4 : 5;
      out.push({
        kind: 'condition',
        id: `cond:${c.id}`,
        priority,
        tone: conditionTone(c),
        title: c.title,
        condition: c,
      });
    }
  }

  for (const j of input.jobs || []) {
    if (isCleanDoneJob(j)) continue;
    if (isSingleStackJobFor(j, input.selectedStack)) continue;
    const priority = j.status === 'running' ? 2 : 3;
    out.push({
      kind: 'job',
      id: `job:${j.id}`,
      priority,
      tone: jobTone(j),
      title: j.title,
      job: j,
    });
  }

  return out.sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id));
}

export function pickActiveBanner<T extends { id: string }>(items: T[], selectedId: string | null): T | null {
  if (!items.length) return null;
  if (selectedId) {
    const found = items.find((i) => i.id === selectedId);
    if (found) return found;
  }
  return items[0];
}
