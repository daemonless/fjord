<script lang="ts">
  import { createEventDispatcher, tick } from 'svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import { toast } from './toast';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';

  type JailPackage = { name: string; version: string };

  export let stackName = '';
  export let running = false;
  export let hostOS = '';
  export let stackBusy = false;

  $: noun = hostOS === 'freebsd' ? 'jail' : 'container';

  const dispatch = createEventDispatcher<{ changed: void; upgrade: void }>();
  const protectedPkgs = new Set([
    'pkg',
    'apt',
    'dpkg',
    'dnf',
    'microdnf',
    'rpm',
    'apk-tools',
    'pacman',
    'zypper',
    'xbps',
    'ca_root_nss',
    'ca-certificates',
    'ca-certificates-bundle',
    'ca-certificates-mozilla',
  ]);

  let packages: JailPackage[] = [];
  let loading = false;
  let loadError = '';
  let loadedFor = '';
  let newPkg = '';
  let filter = '';
  let busy = false;
  let busyAction = '';
  let output = '';
  let outputEl: HTMLPreElement | null = null;
  let loadSeq = 0;

  // Two-step inline confirmations (matching StackDetail / Adopt / Resources).
  let confirmInstall: string[] = [];
  let confirmRemove = '';
  let confirmUpgrade = false;

  $: parsedNew = newPkg.trim() ? Array.from(new Set(newPkg.trim().split(/[\s,]+/).filter(Boolean))) : [];
  $: filteredPackages = filter.trim()
    ? packages.filter(
        (p) =>
          p.name.toLowerCase().includes(filter.trim().toLowerCase()) ||
          p.version.toLowerCase().includes(filter.trim().toLowerCase()),
      )
    : packages;

  $: if (stackName && stackName !== loadedFor) {
    packages = [];
    output = '';
    loadError = '';
    filter = '';
    confirmInstall = [];
    confirmRemove = '';
    confirmUpgrade = false;
  }

  $: if (!running) {
    loadedFor = '';
    confirmInstall = [];
    confirmRemove = '';
    confirmUpgrade = false;
  }

  $: if (stackName && running && loadedFor !== stackName && !loading) {
    loadedFor = stackName;
    loadPackages();
  }

  // Re-list packages automatically after a stack-level Update / Upgrade finishes.
  let prevStackBusy = false;
  $: {
    if (prevStackBusy && !stackBusy && running && stackName) {
      loadPackages();
    }
    prevStackBusy = stackBusy;
  }

  async function loadPackages() {
    const target = stackName;
    const seq = ++loadSeq;
    loading = true;
    loadError = '';
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(target)}/packages`);
      if (seq !== loadSeq || stackName !== target) return;
      if (r.ok) {
        const d = await r.json();
        packages = d.packages || [];
      } else {
        loadError = (await r.text()).trim() || `Could not list packages (HTTP ${r.status}).`;
      }
    } catch (e) {
      if (seq !== loadSeq || stackName !== target) return;
      loadError = e instanceof Error ? e.message : 'Could not list packages.';
    } finally {
      if (seq === loadSeq) loading = false;
    }
  }

  async function scrollOutput() {
    await tick();
    if (outputEl) outputEl.scrollTop = outputEl.scrollHeight;
  }

  async function runAction(body: Record<string, unknown>, label: string) {
    busy = true;
    busyAction = label;
    output = '';
    confirmInstall = [];
    confirmRemove = '';
    confirmUpgrade = false;
    try {
      const res = await fetchWithStepUp(
        `/api/stacks/${encodeURIComponent(stackName)}/packages`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
        },
        'Confirm your password to change packages inside this jail.',
      );
      if (!res.ok) {
        const msg = (await res.text()).trim();
        if (isStepUpCancelled(res.status, msg)) return;
        toast(`${label} failed: ${msg || `HTTP ${res.status}`}`, { kind: 'error' });
        return;
      }
      if (res.body) {
        const reader = res.body.getReader();
        const dec = new TextDecoder();
        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          output += dec.decode(value, { stream: true });
          scrollOutput();
        }
        output += dec.decode();
        scrollOutput();
      }
      await loadPackages();
      dispatch('changed');
      const errMatch = output.match(/(?:^|\n)\[error\]\s*(.+)/);
      if (errMatch) {
        toast(`${label} failed: ${errMatch[1].trim()}`, { kind: 'error' });
      } else {
        toast(`${label} complete`, { kind: 'success' });
      }
    } finally {
      busy = false;
      busyAction = '';
    }
  }

  function askInstall() {
    if (parsedNew.length === 0 || busy || stackBusy) return;
    confirmRemove = '';
    confirmUpgrade = false;
    confirmInstall = parsedNew;
  }

  async function executeInstall() {
    const list = confirmInstall;
    if (list.length === 0) return;
    newPkg = '';
    confirmInstall = [];
    await runAction({ install: list }, `Install ${list.join(', ')}`);
  }

  function askRemove(pkgName: string) {
    if (busy || stackBusy) return;
    confirmInstall = [];
    confirmUpgrade = false;
    confirmRemove = confirmRemove === pkgName ? '' : pkgName;
  }

  function askUpgrade() {
    if (busy || stackBusy) return;
    confirmInstall = [];
    confirmRemove = '';
    confirmUpgrade = !confirmUpgrade;
  }
</script>

<div class="pt-4 pb-4 overflow-y-auto h-full max-w-4xl w-full space-y-4">
  {#if !running}
    <div class="bg-fjord-card border border-fjord-border rounded-xl p-5 text-sm text-fjord-fg-muted">
      Start the {noun} to manage packages.
    </div>
  {:else}
    <form on:submit|preventDefault={askInstall} class="flex items-center gap-2 flex-wrap">
      <input
        type="text"
        bind:value={newPkg}
        on:input={() => {
          if (confirmInstall.length > 0) confirmInstall = [];
        }}
        placeholder="Install packages (e.g. tmux git mosquitto)…"
        class="flex-1 min-w-56 bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
      />
      <button
        type="submit"
        data-pkg-install-ask
        disabled={busy || stackBusy || parsedNew.length === 0}
        class="px-4 py-2 rounded-lg text-sm font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-40"
      >{busy ? 'Working…' : 'Install…'}</button>
      <button
        type="button"
        data-pkg-upgrade-ask
        on:click={askUpgrade}
        disabled={busy || stackBusy}
        title="Upgrade installed packages inside this {noun}"
        class="flex items-center gap-1.5 px-3 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary transition-colors disabled:opacity-40"
      ><Icon name="update" size={14} /> Upgrade all…</button>
      <button
        type="button"
        on:click={loadPackages}
        disabled={loading || busy}
        class="px-3 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary transition-colors disabled:opacity-40"
      >{loading ? 'Refreshing…' : 'Refresh'}</button>
    </form>

    {#if confirmInstall.length > 0}
      <div
        role="alertdialog"
        aria-live="polite"
        data-pkg-install-confirm
        class="flex items-center gap-3 flex-wrap px-4 py-2.5 rounded-xl bg-fjord-accent/10 border border-fjord-accent/35 text-sm text-fjord-fg-body"
      >
        <span class="flex-1 min-w-48">
          <b>Install <span class="font-mono">{confirmInstall.join(', ')}</span> in {stackName}?</b>
          <span class="text-xs text-fjord-fg-secondary block sm:inline sm:ml-1">
            Downloads and installs {confirmInstall.length === 1 ? 'this package' : `these ${confirmInstall.length} packages`} and required dependencies.
          </span>
        </span>
        <button
          type="button"
          on:click={() => (confirmInstall = [])}
          class="shrink-0 px-3 py-1.5 rounded-lg text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg"
        >Cancel</button>
        <button
          type="button"
          data-pkg-install-go
          on:click={executeInstall}
          disabled={busy || stackBusy}
          class="shrink-0 px-3.5 py-1.5 rounded-lg text-xs font-semibold bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-40"
        >Install</button>
      </div>
    {:else if confirmUpgrade}
      <div
        role="alertdialog"
        aria-live="polite"
        data-pkg-upgrade-confirm
        class="flex items-center gap-3 flex-wrap px-4 py-2.5 rounded-xl bg-fjord-warning/10 border border-fjord-warning/35 text-sm text-fjord-fg-body"
      >
        <span class="flex-1 min-w-48">
          <b>Upgrade all packages in {stackName}?</b>
          <span class="text-xs text-fjord-fg-secondary block sm:inline sm:ml-1">
            Upgrades installed packages in place (never pulls a new base image) after saving a restore point when enabled.
          </span>
        </span>
        <button
          type="button"
          on:click={() => (confirmUpgrade = false)}
          class="shrink-0 px-3 py-1.5 rounded-lg text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg"
        >Cancel</button>
        <button
          type="button"
          data-pkg-upgrade-go
          on:click={() => {
            confirmUpgrade = false;
            dispatch('upgrade');
          }}
          disabled={busy || stackBusy}
          class="shrink-0 px-3.5 py-1.5 rounded-lg text-xs font-semibold bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-40"
        >Upgrade</button>
      </div>
    {/if}

    {#if output || busy}
      <div class="bg-fjord-inset border border-fjord-border rounded-xl overflow-hidden">
        <div class="flex items-center justify-between gap-2 px-3 py-1.5 bg-fjord-card border-b border-fjord-border text-xs text-fjord-fg-secondary">
          <span class="flex items-center gap-2 font-medium">
            {#if busy}<Spinner size={12} /> {busyAction}…{:else}Package output{/if}
          </span>
          {#if !busy}
            <button
              type="button"
              on:click={() => (output = '')}
              class="text-fjord-fg-muted hover:text-fjord-fg"
            >Hide</button>
          {/if}
        </div>
        <pre bind:this={outputEl} class="p-3 text-xs font-mono text-fjord-fg-body max-h-56 overflow-y-auto whitespace-pre-wrap">{output || 'Running package manager…'}</pre>
      </div>
    {/if}

    {#if loadError}
      <div class="flex items-center justify-between gap-3 bg-fjord-danger/10 border border-fjord-danger/40 text-fjord-danger rounded-xl px-4 py-3 text-sm">
        <span>{loadError}</span>
        <button
          type="button"
          on:click={loadPackages}
          class="px-2.5 py-1 rounded bg-fjord-card border border-fjord-border text-xs text-fjord-fg hover:bg-fjord-border"
        >Retry</button>
      </div>
    {:else if loading && packages.length === 0}
      <div class="flex items-center gap-2 text-sm text-fjord-fg-muted"><Spinner size={14} /> Listing installed packages…</div>
    {:else if packages.length === 0}
      <div class="bg-fjord-card border border-fjord-border rounded-xl p-5 text-sm text-fjord-fg-muted">No user-installed packages found yet.</div>
    {:else}
      <div class="flex items-center justify-between gap-2 flex-wrap">
        <span class="text-xs text-fjord-fg-dim">
          {#if filter.trim()}{filteredPackages.length} of {packages.length} packages{:else}{packages.length} user-installed package{packages.length === 1 ? '' : 's'}{/if}
        </span>
        {#if packages.length > 4 || filter.trim()}
          <input
            type="text"
            bind:value={filter}
            placeholder="Filter installed packages…"
            class="w-60 max-w-full bg-fjord-inset border border-fjord-border rounded-lg px-2.5 py-1 text-xs text-fjord-fg focus:outline-none focus:border-fjord-accent"
          />
        {/if}
      </div>

      {#if filteredPackages.length === 0}
        <div class="bg-fjord-card border border-fjord-border rounded-xl p-5 text-sm text-fjord-fg-muted">
          No installed packages match "{filter.trim()}".
        </div>
      {:else}
        <div class="bg-fjord-card border border-fjord-border rounded-xl overflow-hidden overflow-x-auto">
          <table class="w-full text-sm">
            <thead class="text-xs uppercase text-fjord-fg-dim border-b border-fjord-border">
              <tr>
                <th class="text-left px-4 py-2.5">Package</th>
                <th class="text-left px-4 py-2.5">Version</th>
                <th class="text-right px-4 py-2.5"></th>
              </tr>
            </thead>
            <tbody>
              {#each filteredPackages as p (p.name)}
                <tr class="border-b border-fjord-border/60 last:border-b-0 {confirmRemove === p.name ? 'bg-fjord-danger/5' : ''}">
                  <td class="px-4 py-2 font-mono text-fjord-fg">{p.name}</td>
                  <td class="px-4 py-2 font-mono text-xs text-fjord-fg-muted">{p.version}</td>
                  <td class="px-4 py-2 text-right whitespace-nowrap">
                    {#if protectedPkgs.has(p.name)}
                      <span class="text-xs text-fjord-fg-dim px-2.5 py-1">system</span>
                    {:else if confirmRemove === p.name}
                      <span class="hidden sm:inline text-xs text-fjord-danger mr-2">Remove with unused deps?</span>
                      <button
                        type="button"
                        on:click={() => (confirmRemove = '')}
                        class="px-2 py-1 rounded-md text-xs text-fjord-fg-muted hover:text-fjord-fg mr-1"
                      >Cancel</button>
                      <button
                        type="button"
                        data-pkg-remove-go={p.name}
                        on:click={() => runAction({ remove: p.name }, `Remove ${p.name}`)}
                        disabled={busy || stackBusy}
                        class="px-2.5 py-1 rounded-md text-xs font-semibold bg-fjord-danger hover:bg-fjord-danger-hover text-white disabled:opacity-40"
                      >Remove</button>
                    {:else}
                      <button
                        type="button"
                        data-pkg-remove-ask={p.name}
                        on:click={() => askRemove(p.name)}
                        disabled={busy || stackBusy}
                        class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-danger border border-fjord-danger/40 hover:bg-fjord-danger/15 disabled:opacity-40"
                      >Remove…</button>
                    {/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    {/if}
  {/if}
</div>
