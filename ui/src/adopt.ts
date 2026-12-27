import { fetchWithStepUp, isStepUpCancelled, stepUpCancelledError } from './auth';

// Adopting a container someone started outside fjord: one call creates the
// stack from the container's run line (and, with replace, removes the old
// container); a second starts the stack. Shared by the setup wizard and the
// Adopt page so the two can't drift.
export type Candidate = {
  id: string; name: string; image: string; state: string; engine: string;
  service?: string; compose?: string; env?: string; notes?: string[]; error?: string;
  director?: string; makejail?: string; template?: string; project?: string;
  // A compose project started outside fjord: imported whole, not adopted.
  composeFiles?: string[]; workDir?: string; services?: string[]; unit?: string;
};

export const isProject = (c: Candidate) => !!c.composeFiles?.length;

// After a replace the stack runs only if the container it replaces was
// running: a stopped or never-started one stays stopped. fjord does that
// start itself (adoptContainer says so); this is what the button promises.
export const startsAfterReplace = (c: Candidate) => c.state === 'running';

export async function listCandidates(): Promise<Candidate[]> {
  try {
    const r = await fetch('/api/adopt');
    return r.ok ? await r.json() : [];
  } catch {
    return [];
  }
}

// Returns the new stack id, and whether fjord is starting it itself: a
// running container taken over by replace is, since the request that
// removed it must not leave the start to this page. Throws with a
// user-facing message.
export async function adoptContainer(c: Candidate, replace: boolean): Promise<{ id: string; started: boolean }> {
  const r = await fetchWithStepUp(
    '/api/adopt',
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      // A project by its id: a plain container may share the project's name.
      body: JSON.stringify({ container: isProject(c) ? c.id : c.name, engine: c.engine, replace }),
    },
    'Confirm your password to adopt this container with host-level access.',
  );
  if (!r.ok) {
    const msg = (await r.text()).trim();
    if (isStepUpCancelled(r.status, msg)) {
      throw stepUpCancelledError(msg);
    }
    throw new Error(msg || `HTTP ${r.status}`);
  }
  const out = await r.json();
  return { id: out.id, started: !!out.started };
}

// Starts a stack and waits for the engine's output to finish. The status is
// sent before the outcome is known, so a failure is a "[error]" line in the
// output -- reading only the status reported a stack that never started
// (navidrome, adopted from a bad run line) as adopted.
export async function startStack(id: string): Promise<void> {
  const r = await fetch(`/api/stacks/${encodeURIComponent(id)}/up`, { method: 'POST' });
  const out = await r.text();
  if (!r.ok) throw new Error(`start ${id}: ${out.trim() || `HTTP ${r.status}`}`);
  const err = startError(out);
  if (err) throw new Error(`start ${id}: ${err}`);
}

// startError is the first "[error]" line of a stack's start output, or ''.
export function startError(out: string): string {
  const line = out.split('\n').find((l) => /^\[error\]/i.test(l));
  return line ? line.replace(/^\[error\]:?\s*/i, '') || 'failed' : '';
}
