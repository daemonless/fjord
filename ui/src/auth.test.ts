import { beforeEach, describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';

const { fetchMock } = vi.hoisted(() => {
  const fetchMock = vi.fn();
  (globalThis as any).fetch = fetchMock;
  (globalThis as any).window = { fetch: fetchMock };
  (globalThis as any).location = { origin: 'http://localhost', href: 'http://localhost/' };
  return { fetchMock };
});

import { auth, checkStepUp, ensureStepUp, fetchWithStepUp, guardFetch, isStepUpCancelled, isStepUpError, loadAuth, requestStepUp, STEP_UP_CANCELLED, stepUpPrompt, stepUpStatus } from './auth';

describe('auth step-up helpers', () => {
  beforeEach(() => {
    fetchMock.mockReset();
    stepUpPrompt.set(null);
  });

  it('recognizes 403 step_up_required JSON payloads only', () => {
    expect(isStepUpError(403, { code: 'step_up_required' })).toBe(true);
    expect(isStepUpError(403, JSON.stringify({ error: 'Confirm your password', code: 'step_up_required' }))).toBe(true);
    expect(isStepUpError(403, JSON.stringify({ error: 'that is not the current password' }))).toBe(false);
    expect(isStepUpError(401, { code: 'step_up_required' })).toBe(false);
    expect(isStepUpError(403, 'plain error')).toBe(false);
  });

  it('skips prompt in ensureStepUp when /api/auth/step-up reports active', async () => {
    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ active: true }), { status: 200 }));
    await expect(ensureStepUp('Open shell')).resolves.toBe(true);
    expect(get(stepUpPrompt)).toBeNull();
  });

  it('prompts via stepUpPrompt when /api/auth/step-up is inactive', async () => {
    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ active: false }), { status: 200 }));
    const pending = ensureStepUp('Confirm your password to open a shell.');
    await vi.waitFor(() => expect(get(stepUpPrompt)).not.toBeNull());
    const prompt = get(stepUpPrompt)!;
    expect(prompt.reason).toBe('Confirm your password to open a shell.');
    stepUpPrompt.set(null);
    prompt.resolve(true);
    await expect(pending).resolves.toBe(true);
  });

  it('retries fetchWithStepUp after step-up confirmation and returns cancelled 403 on cancel', async () => {
    fetchMock
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: 'Confirm your password to continue', code: 'step_up_required' }), {
          status: 403,
        }),
      )
      .mockResolvedValueOnce(new Response(JSON.stringify({ status: 'saved' }), { status: 200 }));

    const resPromise = fetchWithStepUp('/api/stacks/demo/save', { method: 'POST', body: '{}' }, 'Save changes');
    await vi.waitFor(() => expect(get(stepUpPrompt)).not.toBeNull());
    const p1 = get(stepUpPrompt)!;
    stepUpPrompt.set(null);
    p1.resolve(true);

    const retried = await resPromise;
    expect(retried.status).toBe(200);
    expect(fetchMock).toHaveBeenCalledTimes(2);

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ code: 'step_up_required' }), { status: 403 }),
    );
    const cancelPromise = fetchWithStepUp('/api/apps/install', { method: 'POST', body: '{}' }, 'Install app');
    await vi.waitFor(() => expect(get(stepUpPrompt)).not.toBeNull());
    const p2 = get(stepUpPrompt)!;
    stepUpPrompt.set(null);
    p2.resolve(false);

    const cancelled = await cancelPromise;
    expect(cancelled.status).toBe(403);
    const cancelText = await cancelled.text();
    expect(cancelText).toBe(STEP_UP_CANCELLED);
    expect(isStepUpCancelled(cancelled.status, cancelText)).toBe(true);
    expect(isStepUpCancelled(403, 'forbidden')).toBe(false);
  });

  it('coalesces concurrent requestStepUp calls onto one active prompt', async () => {
    const p1 = requestStepUp('First reason');
    const firstPrompt = get(stepUpPrompt)!;
    expect(firstPrompt.reason).toBe('First reason');

    const p2 = requestStepUp('Second reason');
    // Must keep the same prompt object so in-progress password entry is not wiped.
    expect(get(stepUpPrompt)).toBe(firstPrompt);
    expect(get(stepUpPrompt)!.reason).toBe('First reason');

    stepUpPrompt.set(null);
    firstPrompt.resolve(true);
    await expect(Promise.all([p1, p2])).resolves.toEqual([true, true]);
  });

  it('checkStepUp returns false on network failure and ensureStepUp skips modal on 401 or error', async () => {
    fetchMock.mockRejectedValueOnce(new Error('offline'));
    await expect(checkStepUp()).resolves.toBe(false);

    fetchMock.mockRejectedValueOnce(new Error('offline'));
    await expect(ensureStepUp('Open shell')).resolves.toBe(false);
    expect(get(stepUpPrompt)).toBeNull();

    auth.set({ off: false, account: true, signedIn: true, user: 'admin' });
    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ error: 'sign in first' }), { status: 401 }));
    await expect(stepUpStatus()).resolves.toBe('signed-out');
    expect(get(auth)).toMatchObject({ signedIn: false });
    expect(get(stepUpPrompt)).toBeNull();

    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ error: 'sign in first' }), { status: 401 }));
    await expect(ensureStepUp('Open shell')).resolves.toBe(false);
    expect(get(stepUpPrompt)).toBeNull();

    const p = requestStepUp('test');
    const cur = get(stepUpPrompt)!;
    stepUpPrompt.set(null);
    cur.resolve(false);
    await expect(p).resolves.toBe(false);
  });

  it('guardFetch and loadAuth honor a window.fetch installed after auth module evaluation', async () => {
    const demoFetch = vi.fn().mockImplementation(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/auth/state') {
        return new Response(JSON.stringify({ off: true, account: false, signedIn: true }), { status: 200 });
      }
      return new Response('[]', { status: 200 });
    });

    (window as any).fetch = demoFetch;
    guardFetch();
    await loadAuth();
    expect(get(auth)).toEqual({ off: true, account: false, signedIn: true });

    const r = await window.fetch('/api/stacks');
    expect(r.status).toBe(200);
    expect(demoFetch).toHaveBeenCalledTimes(2);
    expect(fetchMock).not.toHaveBeenCalled();

    // Restore default mock for any subsequent tests.
    (window as any).fetch = fetchMock;
    guardFetch();
  });
});
