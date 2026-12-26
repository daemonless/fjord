import { writable } from 'svelte/store';

// HIG-style toasts: transient overlaid feedback, bottom-center, auto-dismiss,
// optional single action. Errors linger longer.
export type Toast = {
  id: number;
  message: string;
  kind: 'info' | 'success' | 'error';
  actionLabel?: string;
  onAction?: () => void;
};

let nextId = 1;
export const toasts = writable<Toast[]>([]);

type ToastTimer = {
  timer: ReturnType<typeof setTimeout> | null;
  remaining: number;
  startedAt: number;
  paused: boolean;
};
const timers = new Map<number, ToastTimer>();

function scheduleDismiss(id: number, delay: number) {
  const entry = timers.get(id);
  if (!entry) return;
  if (entry.timer) clearTimeout(entry.timer);
  entry.startedAt = Date.now();
  entry.remaining = Math.max(500, delay);
  entry.paused = false;
  entry.timer = setTimeout(() => dismissToast(id), entry.remaining);
}

export function dismissToast(id: number) {
  const entry = timers.get(id);
  if (entry?.timer) clearTimeout(entry.timer);
  timers.delete(id);
  toasts.update((all) => all.filter((t) => t.id !== id));
}

export function pauseToast(id: number) {
  const entry = timers.get(id);
  if (!entry || entry.paused) return;
  if (entry.timer) clearTimeout(entry.timer);
  entry.timer = null;
  entry.remaining = Math.max(500, entry.remaining - (Date.now() - entry.startedAt));
  entry.paused = true;
}

export function resumeToast(id: number) {
  const entry = timers.get(id);
  if (!entry || !entry.paused) return;
  scheduleDismiss(id, entry.remaining);
}

export function toast(
  message: string,
  opts: { kind?: Toast['kind']; actionLabel?: string; onAction?: () => void; timeout?: number } = {},
) {
  const t: Toast = { id: nextId++, message, kind: opts.kind ?? 'info', actionLabel: opts.actionLabel, onAction: opts.onAction };
  toasts.update((all) => [...all, t]);
  const ms = opts.timeout ?? (t.kind === 'error' ? 7000 : 4000);
  timers.set(t.id, { timer: null, remaining: ms, startedAt: Date.now(), paused: false });
  scheduleDismiss(t.id, ms);
  return t.id;
}
