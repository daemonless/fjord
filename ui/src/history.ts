// What fjord recorded about each stack (GET /api/history,
// /api/stacks/<name>/history), and how a line of it reads.

import { isoDateTime } from './when';
export interface HistoryImage {
  ref?: string;
  digest?: string;
}

export interface HistoryChange {
  service: string;
  from?: HistoryImage;
  to?: HistoryImage;
}

export interface HistoryEntry {
  at: string;
  stack: string;
  action: string;
  trigger: string;
  result: 'ok' | 'failed' | string;
  message?: string;
  excerpt?: string;
  services?: string[];
  changes?: HistoryChange[];
}

function doneLabel(action: string): string {
  switch (action) {
    case 'install': return 'Installed';
    case 'adopt': return 'Adopted';
    case 'start': return 'Started';
    case 'stop': return 'Stopped';
    case 'restart': return 'Restarted';
    case 'apply': return 'Applied changes';
    case 'update': return 'Updated';
    case 'rollback': return 'Rolled back';
    case 'snapshot': return 'Saved restore point';
    case 'delete': return 'Deleted';
    case 'exec': return 'Opened shell';
    case 'gpu_enable': return 'Enabled host GPU';
    case 'gpu_disable': return 'Disabled host GPU';
    default: return action;
  }
}

function failedLabel(action: string): string {
  switch (action) {
    case 'install': return 'Install failed';
    case 'adopt': return 'Adopt failed';
    case 'start': return 'Start failed';
    case 'stop': return 'Stop failed';
    case 'restart': return 'Restart failed';
    case 'apply': return 'Applying changes failed';
    case 'update': return 'Update failed';
    case 'rollback': return 'Roll back failed';
    case 'snapshot': return 'Saving restore point failed';
    case 'delete': return 'Delete failed';
    case 'exec': return 'Shell failed';
    case 'gpu_enable': return 'Enabling host GPU failed';
    case 'gpu_disable': return 'Disabling host GPU failed';
    default: return action;
  }
}

/** The line's headline: "Updated", "Restart failed", plus who did it when it was not you. */
export function historyTitle(e: HistoryEntry): string {
  const what = e.result === 'failed' ? failedLabel(e.action) : doneLabel(e.action);
  switch (e.trigger) {
    case 'cli': return `${what} from the command line`;
    case 'boot': return `${what} when the host started`;
    case 'recovery': return `${what} by health recovery`;
    case 'automatic': return `${what} automatically`;
    default: return what;
  }
}

/** A tag or short digest for one image: "1.133.0", or "sha256:4f1c2a3b" when the ref has no tag. */
export function imageLabel(img?: HistoryImage): string {
  if (!img) return '';
  const raw = img.ref ?? '';
  const at = raw.indexOf('@');
  const ref = at >= 0 ? raw.slice(0, at) : raw;
  const slash = ref.lastIndexOf('/');
  const colon = ref.lastIndexOf(':');
  if (colon > slash && colon >= 0) return ref.slice(colon + 1);
  const digest = (at >= 0 ? raw.slice(at + 1) : '') || img.digest || '';
  return digest ? digest.slice(0, 15) : ref;
}

/** "server 1.132.3 → 1.133.0" for each service whose image or ref changed; a rebuild keeps its tag, so its digest shows. */
export function changeLines(e: HistoryEntry): string[] {
  const out: string[] = [];
  for (const c of e.changes ?? []) {
    if (!c.from || !c.to) continue;
    const sameDigest = Boolean(c.from.digest && c.from.digest === c.to.digest);
    const sameRef = Boolean(c.from.ref && c.from.ref === c.to.ref);
    if (sameDigest && sameRef) continue;
    let from = imageLabel(c.from);
    let to = imageLabel(c.to);
    if (from === to) {
      if (sameDigest) continue;
      from = (c.from.digest ?? '').slice(7, 15);
      to = (c.to.digest ?? '').slice(7, 15);
    }
    out.push(`${c.service} ${from} → ${to}`);
  }
  return out;
}

/** "2026-11-12 09:30", the date in the chosen format; never "3 min ago". */
export function whenLabel(at: string): string {
  return isoDateTime(at);
}

/** True when a failed History entry carries an expandable output excerpt. */
export function hasLogExcerpt(e: HistoryEntry): boolean {
  return e.result === 'failed' && !!(e.excerpt && e.excerpt.trim());
}
