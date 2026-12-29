import { writable } from 'svelte/store';

// What /api/auth/state says: whether an account exists, whether this
// browser is signed in, and whether sign-in is off (FJORD_AUTH=none).
export type AuthState = {
  off: boolean;
  account: boolean;
  signedIn: boolean;
  user?: string;
  setupCodePath?: string;
};

// null until the first answer; 'unreachable' when fjordd did not answer.
export const auth = writable<AuthState | null | 'unreachable'>(null);

// Resolved lazily at guardFetch() (or call time) rather than module load,
// because Rollup can evaluate a split auth chunk before demo/boot.ts replaces
// window.fetch with the simulated demo transport.
let baseFetch: typeof fetch | null = null;
let guardedFetch: typeof fetch | null = null;

function plainFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  if (baseFetch) return baseFetch(input, init);
  if (typeof window !== 'undefined' && typeof window.fetch === 'function') {
    return window.fetch(input, init);
  }
  return globalThis.fetch(input, init);
}

export async function loadAuth(): Promise<void> {
  try {
    const r = await plainFetch('/api/auth/state', { cache: 'no-store' });
    if (!r.ok) throw new Error(String(r.status));
    auth.set(await r.json());
  } catch {
    auth.set('unreachable');
  }
}

function isGuarded(input: RequestInfo | URL): boolean {
  const u = new URL(input instanceof Request ? input.url : String(input), location.href);
  return u.origin === location.origin && (u.pathname.startsWith('/api/') || u.pathname.startsWith('/catalog/')) && !u.pathname.startsWith('/api/auth/');
}

// Every fetch in the UI goes through window.fetch: a 401 from fjord means
// the session ended (signed out elsewhere, password changed, 30 days
// unused), and the page asks to sign in again over what is open.
export function guardFetch(): void {
  if (typeof window === 'undefined' || typeof window.fetch !== 'function') return;
  if (guardedFetch && window.fetch === guardedFetch) return;
  baseFetch = window.fetch.bind(window);
  guardedFetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    const r = await plainFetch(input, init);
    if (r.status === 401 && isGuarded(input)) {
      auth.update((s) => (s && s !== 'unreachable' ? { ...s, signedIn: false } : s));
    }
    return r;
  };
  window.fetch = guardedFetch;
}

// The event stream and the shell are not fetches: when one closes, ask.
export function checkSession(): void {
  loadAuth();
}

// Fired after signing in again over an open page, so it reloads what failed.
export const SIGNED_IN = 'fjord:signed-in';

export type StepUpPrompt = {
  reason: string;
  resolve: (confirmed: boolean) => void;
};

export const stepUpPrompt = writable<StepUpPrompt | null>(null);
let activeStepUpWaiters: Array<(confirmed: boolean) => void> = [];

export function isStepUpError(status: number, body: unknown): boolean {
  if (status !== 403) return false;
  if (typeof body === 'string') {
    try {
      const parsed = JSON.parse(body);
      return parsed?.code === 'step_up_required';
    } catch {
      return false;
    }
  }
  return !!body && typeof body === 'object' && (body as { code?: unknown }).code === 'step_up_required';
}

export type StepUpStatus = 'active' | 'inactive' | 'signed-out' | 'error';

export async function stepUpStatus(): Promise<StepUpStatus> {
  try {
    const r = await plainFetch('/api/auth/step-up', { cache: 'no-store' });
    if (r.status === 401) {
      auth.update((s) => (s && s !== 'unreachable' ? { ...s, signedIn: false } : s));
      return 'signed-out';
    }
    if (!r.ok) return 'error';
    const d = await r.json();
    return d?.active ? 'active' : 'inactive';
  } catch {
    return 'error';
  }
}

export async function checkStepUp(): Promise<boolean> {
  return (await stepUpStatus()) === 'active';
}

export function requestStepUp(reason = ''): Promise<boolean> {
  return new Promise<boolean>((resolve) => {
    let coalesced = false;
    stepUpPrompt.update((cur) => {
      if (cur) {
        activeStepUpWaiters.push(resolve);
        coalesced = true;
        return cur;
      }
      activeStepUpWaiters = [resolve];
      return {
        reason,
        resolve: (confirmed: boolean) => {
          const waiters = activeStepUpWaiters;
          activeStepUpWaiters = [];
          for (const w of waiters) w(confirmed);
        },
      };
    });
    if (coalesced) return;
  });
}

export async function ensureStepUp(reason = ''): Promise<boolean> {
  const status = await stepUpStatus();
  if (status === 'active') return true;
  if (status !== 'inactive') return false;
  return requestStepUp(reason);
}

export const STEP_UP_CANCELLED = 'Password confirmation canceled';

const STEP_UP_CANCELLED_ERR = 'StepUpCancelledError';

export function isStepUpCancelled(status: number, text: string): boolean {
  return status === 403 && text.trim() === STEP_UP_CANCELLED;
}

export function stepUpCancelledError(msg = STEP_UP_CANCELLED): Error {
  const err = new Error(msg);
  err.name = STEP_UP_CANCELLED_ERR;
  return err;
}

export function isStepUpCancelledError(e: unknown): boolean {
  return e instanceof Error && e.name === STEP_UP_CANCELLED_ERR;
}

export async function fetchWithStepUp(
  input: RequestInfo | URL,
  init: RequestInit | undefined,
  reason = '',
): Promise<Response> {
  const res = await fetch(input, init);
  if (res.status !== 403) return res;
  const text = await res.clone().text().catch(() => '');
  if (!isStepUpError(res.status, text)) return res;
  const confirmed = await requestStepUp(reason);
  if (!confirmed) {
    return new Response(STEP_UP_CANCELLED, {
      status: 403,
      headers: { 'Content-Type': 'text/plain' },
    });
  }
  return fetch(input, init);
}

export async function postJSON(path: string, body: unknown): Promise<{ ok: boolean; status: number; error: string }> {
  try {
    const r = await plainFetch(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    let error = '';
    if (!r.ok) {
      const t = await r.text();
      try {
        error = JSON.parse(t).error ?? t;
      } catch {
        error = t;
      }
    }
    return { ok: r.ok, status: r.status, error: error.trim() };
  } catch {
    return { ok: false, status: 0, error: 'fjord did not answer' };
  }
}
