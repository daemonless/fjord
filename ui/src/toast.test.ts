import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { get } from 'svelte/store';
import { toasts, toast, dismissToast, pauseToast, resumeToast } from './toast';

describe('toast timer and pause/resume', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    for (const t of get(toasts)) dismissToast(t.id);
  });

  afterEach(() => {
    for (const t of get(toasts)) dismissToast(t.id);
    vi.useRealTimers();
  });

  it('auto-dismisses after timeout and clears on dismissToast', () => {
    const id = toast('Saved', { timeout: 2000 });
    expect(get(toasts)).toHaveLength(1);
    vi.advanceTimersByTime(1999);
    expect(get(toasts)).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(get(toasts)).toHaveLength(0);
    dismissToast(id);
  });

  it('pauses auto-dismiss while hovered or focused and resumes afterward', () => {
    const id = toast('Error occurred', { kind: 'error', timeout: 4000 });
    vi.advanceTimersByTime(1500);
    pauseToast(id);
    vi.advanceTimersByTime(10000);
    expect(get(toasts)).toHaveLength(1);

    resumeToast(id);
    vi.advanceTimersByTime(2499);
    expect(get(toasts)).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(get(toasts)).toHaveLength(0);
  });
});
