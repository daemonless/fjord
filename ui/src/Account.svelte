<script lang="ts">
  import { isoDateTime } from './when';
  import { onMount } from 'svelte';
  import Spinner from './Spinner.svelte';
  import Switch from './Switch.svelte';
  import { auth, fetchWithStepUp, isStepUpCancelled, loadAuth, postJSON } from './auth';
  import { toast } from './toast';
  import PasswordStrength from './PasswordStrength.svelte';
  import { strength } from './password';

  // Settings > Account: the user name and password, where this account is
  // signed in, and recent sign-in activity.
  type Session = { id: string; browser: string; addr: string; created: string; lastUsed: string; current: boolean };
  type Event = { time: string; kind: string; addr?: string; text: string };

  let loading = true;
  let error = '';
  let user = '';
  let sessions: Session[] = [];
  let activity: Event[] = [];
  let stepUpEnabled = false;
  let savingStepUp = false;

  async function load() {
    try {
      const [r, sr] = await Promise.all([
        fetch('/api/auth/account'),
        fetch('/api/auth/step-up'),
      ]);
      if (!r.ok) throw new Error((await r.text()).trim() || String(r.status));
      const a = await r.json();
      user = a.user;
      newUser = a.user;
      sessions = a.sessions ?? [];
      activity = a.activity ?? [];
      if (sr.ok) {
        const s = await sr.json();
        stepUpEnabled = !!s.enabled;
      }
      error = '';
    } catch (e) {
      error = String((e as Error).message ?? e);
    }
    loading = false;
  }

  async function toggleStepUp(next: boolean) {
    savingStepUp = true;
    const prev = stepUpEnabled;
    stepUpEnabled = next;
    try {
      const r = await fetchWithStepUp(
        '/api/auth/step-up',
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ enabled: next }),
        },
        'Confirm your password to turn off password checks.',
      );
      if (!r.ok) {
        const msg = (await r.text()).trim();
        if (isStepUpCancelled(r.status, msg)) {
          stepUpEnabled = prev;
          return;
        }
        throw new Error(msg || `HTTP ${r.status}`);
      }
      const d = await r.json();
      stepUpEnabled = !!d.enabled;
      toast(stepUpEnabled ? 'Password check turned on' : 'Password check turned off', { kind: 'success' });
    } catch (e) {
      stepUpEnabled = prev;
      toast(`Could not update setting: ${(e as Error).message || e}`, { kind: 'error' });
    } finally {
      savingStepUp = false;
    }
  }
  onMount(load);

  // Password change: the current password first; other browsers sign out.
  let current = '';
  let newUser = '';
  let password = '';
  let again = '';
  let weakOk = ''; // the second click on a weak password
  let changing = false;
  let changeError = '';
  async function changePassword() {
    changeError = '';
    if (password !== again) {
      changeError = 'The two new passwords differ.';
      return;
    }
    if (strength(password).level === 1 && weakOk !== password) {
      weakOk = password;
      return;
    }
    changing = true;
    const r = await postJSON('/api/auth/password', { current, user: newUser, password });
    changing = false;
    if (!r.ok) {
      changeError = r.error || `fjord answered ${r.status}`;
      return;
    }
    current = password = again = '';
    toast('Password changed. Other browsers are signed out.', { kind: 'success' });
    await Promise.all([load(), loadAuth()]);
  }

  async function endSession(s: Session) {
    const r = await fetch(`/api/auth/sessions/${s.id}`, { method: 'DELETE' });
    if (!r.ok) {
      toast(`Could not sign that browser out: ${(await r.text()).trim()}`, { kind: 'error' });
      return;
    }
    await load();
  }

  let everywhereOpen = false;
  let everywherePassword = '';
  let everywhereError = '';
  async function endOthers() {
    everywhereError = '';
    const r = await postJSON('/api/auth/sessions', { current: everywherePassword });
    if (!r.ok) {
      everywhereError = r.error || `fjord answered ${r.status}`;
      return;
    }
    everywhereOpen = false;
    everywherePassword = '';
    toast('Every other browser is signed out.', { kind: 'success' });
    await load();
  }

  // "Firefox on Linux" from a User-Agent; the raw one stays in the tooltip.
  function browserName(ua: string): string {
    const b = /Edg\//.test(ua) ? 'Edge' : /Firefox\//.test(ua) ? 'Firefox' : /Chrome\//.test(ua) ? 'Chrome' : /Safari\//.test(ua) ? 'Safari' : /curl\//.test(ua) ? 'curl' : '';
    const os = /iPhone|iPad/.test(ua) ? 'iOS' : /Android/.test(ua) ? 'Android' : /Mac OS X/.test(ua) ? 'macOS' : /Windows/.test(ua) ? 'Windows' : /FreeBSD/.test(ua) ? 'FreeBSD' : /Linux/.test(ua) ? 'Linux' : '';
    if (b && os) return `${b} on ${os}`;
    return b || os || 'Unknown browser';
  }

  const when = (iso: string) => isoDateTime(iso);

  const input =
    'w-full bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent';
</script>

<div class="max-w-2xl">
  {#if $auth && $auth !== 'unreachable' && $auth.off}
    <p class="text-sm text-fjord-warning">
      Sign-in is off (<code class="font-mono">FJORD_AUTH=none</code>): only this host and the proxy in front of it can reach fjord, with no
      password.
    </p>
  {:else if loading}
    <div class="flex items-center gap-3 text-fjord-fg-dim text-sm"><Spinner size={18} /> Loading…</div>
  {:else if error}
    <p class="text-sm text-fjord-danger">{error}</p>
  {:else}
    <div class="flex items-center justify-between gap-3 mb-1">
      <h3 class="text-sm font-semibold text-fjord-fg-secondary">Signed in</h3>
      {#if sessions.length > 1 && !everywhereOpen}
        <button on:click={() => (everywhereOpen = true)} class="shrink-0 px-2.5 py-1 rounded-lg text-xs font-medium bg-fjord-border hover:bg-fjord-danger hover:text-white transition-colors">Sign out everywhere else…</button>
      {/if}
    </div>
    <p class="text-xs text-fjord-fg-dim mb-3">Browsers signed in as <b class="text-fjord-fg-body">{user}</b>. A session ends after 30 days unused.</p>
    {#if sessions.length > 1 && everywhereOpen}
      <form on:submit|preventDefault={endOthers} class="flex items-center gap-2 mb-3 flex-wrap">
        <input type="password" bind:value={everywherePassword} placeholder="Your password" aria-label="Your password" autocomplete="current-password" class="{input} max-w-60" required />
        <button type="submit" class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium bg-fjord-danger hover:bg-fjord-danger-hover text-white">Sign out everywhere else</button>
        <button type="button" on:click={() => (everywhereOpen = false)} class="shrink-0 px-3 py-1.5 text-sm text-fjord-fg-muted hover:text-fjord-fg">Cancel</button>
      </form>
      {#if everywhereError}<p class="text-sm text-fjord-danger mb-3" role="alert">{everywhereError}</p>{/if}
    {/if}
    <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border max-h-72 overflow-y-auto">
      {#each sessions as s (s.id)}
        <div class="flex items-center gap-4 px-4 py-3">
          <div class="min-w-0 flex-1">
            <div class="text-sm text-fjord-fg-body" title={s.browser}>
              {browserName(s.browser)}
              {#if s.current}<span class="ml-2 text-[10px] font-semibold uppercase tracking-wide text-fjord-success">this session</span>{/if}
            </div>
            <div class="text-xs text-fjord-fg-dim font-mono">{s.addr} · last used {when(s.lastUsed)}</div>
          </div>
          {#if !s.current}
            <button on:click={() => endSession(s)} class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-danger hover:text-white transition-colors">Sign out</button>
          {/if}
        </div>
      {/each}
    </div>

    <h3 class="text-sm font-semibold text-fjord-fg-secondary mt-8 mb-1">Username and password</h3>
    <p class="text-xs text-fjord-fg-dim mb-3">Every other browser is signed out when you change them. Forgot the password? On the host, as root: <code class="font-mono">fjordd passwd</code></p>
    <form on:submit|preventDefault={changePassword} class="grid grid-cols-1 sm:grid-cols-[10rem_1fr] gap-x-4 gap-y-3 items-center">
      <label class="text-sm text-fjord-fg-muted" for="acct-current">Current password</label>
      <input id="acct-current" type="password" bind:value={current} autocomplete="current-password" class={input} required />
      <label class="text-sm text-fjord-fg-muted" for="acct-user">Username</label>
      <input id="acct-user" bind:value={newUser} autocomplete="username" class={input} required />
      <label class="text-sm text-fjord-fg-muted" for="acct-new">New password</label>
      <div><input id="acct-new" type="password" bind:value={password} autocomplete="new-password" class={input} required /><PasswordStrength {password} /></div>
      <label class="text-sm text-fjord-fg-muted" for="acct-again">New password again</label>
      <input id="acct-again" type="password" bind:value={again} autocomplete="new-password" class={input} required />
      <div></div>
      <div class="flex items-center gap-3">
        <button type="submit" disabled={changing} class="bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-1.5 px-4 rounded-lg disabled:opacity-50">{changing ? 'Changing…' : strength(password).level === 1 && weakOk === password ? 'Use it anyway' : 'Change password'}</button>
        {#if changeError}<span class="text-sm text-fjord-danger" role="alert">{changeError}</span>
        {:else if strength(password).level === 1 && weakOk === password}<span class="text-sm text-fjord-warning" role="alert">This password is weak: {strength(password).why.toLowerCase().replace(/\.$/, '')}. Anyone who can open this page could guess it.</span>{/if}
      </div>
    </form>

    <h3 class="text-sm font-semibold text-fjord-fg-secondary mt-8 mb-2">Security</h3>
    <div class="border border-fjord-border rounded-xl px-4 py-3 flex items-center gap-3">
      <div class="min-w-0 flex-1">
        <div class="text-sm font-medium text-fjord-fg">Confirm password for Shell and host access</div>
        <div class="text-xs text-fjord-fg-dim">
          Off by default. Turn on to re-check your password every hour before opening a shell or adding host mounts.
        </div>
      </div>
      <Switch checked={stepUpEnabled} disabled={savingStepUp} label="Confirm password for Shell and host access" on:change={(e) => toggleStepUp(e.detail)} />
    </div>

    <h3 class="text-sm font-semibold text-fjord-fg-secondary mt-8 mb-1">Recent sign-in activity</h3>
    {#if activity.length}
      <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border max-h-72 overflow-y-auto">
        {#each activity as e}
          <div class="flex items-center gap-4 px-4 py-2.5">
            <span class="w-32 shrink-0 text-xs text-fjord-fg-dim" title={isoDateTime(e.time, true)}>{when(e.time)}</span>
            <span class="min-w-0 flex-1 text-sm {e.kind === 'failed' ? 'text-fjord-warning' : 'text-fjord-fg-body'}">{e.text}</span>
            {#if e.addr}<span class="shrink-0 text-xs text-fjord-fg-dim font-mono">{e.addr}</span>{/if}
          </div>
        {/each}
      </div>
    {:else}
      <p class="text-sm text-fjord-fg-dim">Nothing yet: failed sign-ins, password changes and sign-ins from new addresses show here.</p>
    {/if}
  {/if}
</div>
