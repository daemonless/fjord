// Pure helpers for Restore points UI (PR 2b). User-visible sentences stay in
// Svelte templates so wuchale extracts them for translation.

export function notCoveredParts(paths?: string[]): { shown: string; extra: number } | null {
  if (!paths || paths.length === 0) return null;
  if (paths.length <= 3) {
    return { shown: paths.join(', '), extra: 0 };
  }
  return { shown: paths.slice(0, 3).join(', '), extra: paths.length - 3 };
}

export function zfsHintMountpoint(hint?: string): string {
  if (!hint) return '/apps';
  const m = hint.match(/mountpoint=(\S+)/);
  return m?.[1] || '/apps';
}

export function isRestorePointKeptForever(snap: { kind: string; keepForever?: boolean }): boolean {
  return snap.kind === 'manual' || !!snap.keepForever;
}

export function canToggleRestorePointKeep(snap: { kind: string }): boolean {
  return snap.kind !== 'manual';
}

export function canRestoreAppOnly(snap: { kind: string }): boolean {
  return snap.kind === 'update' || snap.kind === 'pre-update';
}

export function isFreshInstallCopy(copy: { kind: string }): boolean {
  return copy.kind === 'fresh-install' || copy.kind === 'fresh';
}

export function historyEntryKey(e: { at: string; action: string }, idx: number): string {
  return `${idx}:${e.at}:${e.action}`;
}

// Pair each snapshot 1-to-1 with at most one History entry so two back-to-back
// updates never claim the same snapshot. Failed updates still match their
// pre-update snapshot so users can click Restore right from the failed row.
export function matchSnapshotsToEntries<
  E extends { at: string; action: string; result: string; message?: string },
  S extends { name: string; kind: string; createdAt: string },
>(list: E[], snaps: S[]): Map<string, S> {
  const out = new Map<string, S>();
  if (list.length === 0 || snaps.length === 0) return out;

  type Candidate = { key: string; snap: S; diff: number };
  const candidates: Candidate[] = [];
  list.forEach((e, idx) => {
    const isUpdate = e.action === 'update';
    const isManualEntry =
      e.action === 'snapshot' || (e.action === 'apply' && (e.message ?? '').startsWith('Saved restore point'));
    if (!isUpdate && !isManualEntry) return;
    if (!isUpdate && e.result !== 'ok') return;
    const t = Date.parse(e.at);
    if (Number.isNaN(t)) return;
    const maxWindow = isManualEntry ? 60 * 1000 : 20 * 60 * 1000;
    for (const s of snaps) {
      if (isManualEntry && s.kind !== 'manual') continue;
      if (isUpdate && !canRestoreAppOnly(s)) continue;
      const st = Date.parse(s.createdAt);
      if (Number.isNaN(st)) continue;
      // Pre-update snapshots are taken before the update finishes (allow 5s clock/write jitter).
      if (isUpdate && st > t + 5000) continue;
      const diff = Math.abs(t - st);
      if (diff <= maxWindow) {
        candidates.push({ key: historyEntryKey(e, idx), snap: s, diff });
      }
    }
  });

  candidates.sort((a, b) => a.diff - b.diff);
  const usedSnaps = new Set<string>();
  for (const c of candidates) {
    if (out.has(c.key) || usedSnaps.has(c.snap.name)) continue;
    out.set(c.key, c.snap);
    usedSnaps.add(c.snap.name);
  }
  return out;
}
