<script lang="ts">
  import { tick } from 'svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import { toast } from './toast';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';

  type JailService = { name: string; running: boolean; enabled: boolean };
  type ServiceAction = 'start' | 'stop' | 'restart' | 'enable' | 'disable';

  export let stackName = '';
  export let running = false;
  export let hostOS = '';
  export let stackBusy = false;

  $: noun = hostOS === 'freebsd' ? 'jail' : 'container';

  let services: JailService[] = [];
  let loading = false;
  let loadError = '';
  let loadedFor = '';
  let busyService = '';
  let busyAction: ServiceAction | '' = '';
  let filter = '';
  let loadSeq = 0;
  let controlSeq = 0;

  let output = '';
  let outputTitle = '';
  let outputError = false;
  let outputOpen = false;
  let outputEl: HTMLPreElement | null = null;

  $: busy = busyService !== '';
  $: runningCount = services.filter((s) => s.running).length;

  $: if (stackName && stackName !== loadedFor) {
    services = [];
    loadError = '';
    filter = '';
    output = '';
    outputTitle = '';
    outputError = false;
    outputOpen = false;
    busyService = '';
    busyAction = '';
  }

  $: if (!running) {
    loadedFor = '';
  }

  $: if (stackName && running && loadedFor !== stackName && !loading) {
    loadedFor = stackName;
    loadServices();
  }

  let prevStackBusy = false;
  $: {
    if (prevStackBusy && !stackBusy && running && stackName) {
      loadServices();
    }
    prevStackBusy = stackBusy;
  }

  $: filteredServices = filter.trim()
    ? services.filter((s) => s.name.toLowerCase().includes(filter.trim().toLowerCase()))
    : services;

  function progressVerb(action: ServiceAction): string {
    switch (action) {
      case 'start':
        return 'Starting';
      case 'stop':
        return 'Stopping';
      case 'restart':
        return 'Restarting';
      case 'enable':
        return 'Enabling';
      case 'disable':
        return 'Disabling';
    }
  }

  function doneVerb(action: ServiceAction): string {
    switch (action) {
      case 'start':
        return 'Started';
      case 'stop':
        return 'Stopped';
      case 'restart':
        return 'Restarted';
      case 'enable':
        return 'Enabled at boot:';
      case 'disable':
        return 'Disabled at boot:';
    }
  }

  async function scrollOutput() {
    await tick();
    if (outputEl) outputEl.scrollTop = outputEl.scrollHeight;
  }

  async function loadServices() {
    const target = stackName;
    const seq = ++loadSeq;
    loading = true;
    loadError = '';
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(target)}/services`);
      if (seq !== loadSeq || stackName !== target) return;
      if (r.ok) {
        const d = await r.json();
        services = d.services || [];
      } else {
        loadError = (await r.text()).trim() || `Could not read services (HTTP ${r.status}).`;
      }
    } catch (e) {
      if (seq !== loadSeq || stackName !== target) return;
      loadError = e instanceof Error ? e.message : 'Could not read services.';
    } finally {
      if (seq === loadSeq) loading = false;
    }
  }

  async function control(
    service: string,
    action: ServiceAction,
    checkbox: HTMLInputElement | null = null,
    prevEnabled?: boolean,
  ) {
    if (busy || stackBusy) {
      if (checkbox && prevEnabled !== undefined) checkbox.checked = prevEnabled;
      return;
    }
    const target = stackName;
    const seq = ++controlSeq;
    busyService = service;
    busyAction = action;
    const streamsOutput = action === 'start' || action === 'stop' || action === 'restart';
    if (streamsOutput) {
      output = '';
      outputTitle = `${service} (${action})`;
      outputError = false;
      outputOpen = true;
    }
    try {
      const res = await fetchWithStepUp(
        `/api/stacks/${encodeURIComponent(target)}/services`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ service, action }),
        },
        'Confirm your password to manage services inside this jail.',
      );
      if (!res.ok) {
        const msg = (await res.text()).trim();
        if (checkbox && prevEnabled !== undefined) checkbox.checked = prevEnabled;
        if (isStepUpCancelled(res.status, msg)) {
          if (streamsOutput && stackName === target && seq === controlSeq) outputOpen = false;
          return;
        }
        const errText = msg || `HTTP ${res.status}`;
        if (streamsOutput && stackName === target && seq === controlSeq) {
          output = errText;
          outputError = true;
          outputOpen = true;
        }
        toast(`${service} ${action} failed: ${errText}`, { kind: 'error' });
        if (stackName === target) await loadServices();
        return;
      }
      let text = '';
      if (streamsOutput && res.body) {
        const reader = res.body.getReader();
        const dec = new TextDecoder();
        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          const chunk = dec.decode(value, { stream: true });
          text += chunk;
          if (stackName === target && seq === controlSeq) {
            output = text;
            scrollOutput();
          }
        }
        const tail = dec.decode();
        text += tail;
        if (stackName === target && seq === controlSeq) {
          output = text;
          scrollOutput();
        }
      }
      if (stackName === target) await loadServices();
      const errMatch = text.match(/(?:^|\n)\[error\]\s*(.+)/);
      if (errMatch) {
        if (checkbox && prevEnabled !== undefined) checkbox.checked = prevEnabled;
        if (stackName === target && seq === controlSeq) {
          outputError = true;
          outputOpen = true;
        }
        toast(`${service} ${action} failed: ${errMatch[1].trim()}`, { kind: 'error' });
      } else {
        if (streamsOutput && stackName === target && seq === controlSeq) {
          outputError = false;
          // Collapse routine clean output automatically while keeping it one click away if non-empty.
          outputOpen = false;
        }
        toast(`${doneVerb(action)} ${service}`, { kind: 'success' });
      }
    } catch (e) {
      if (checkbox && prevEnabled !== undefined) checkbox.checked = prevEnabled;
      const errText = e instanceof Error ? e.message : 'Request failed';
      if (streamsOutput && stackName === target && seq === controlSeq) {
        output = errText;
        outputError = true;
        outputOpen = true;
      }
      toast(`${service} ${action} failed: ${errText}`, { kind: 'error' });
    } finally {
      if (seq === controlSeq && stackName === target) {
        busyService = '';
        busyAction = '';
      }
    }
  }
</script>

<div class="pt-4 pb-4 overflow-y-auto h-full max-w-4xl w-full space-y-4">
  {#if !running}
    <div class="bg-fjord-card border border-fjord-border rounded-xl p-5 text-sm text-fjord-fg-muted">
      Start the {noun} to manage its services.
    </div>
  {:else}
    <div class="flex items-center justify-between gap-2 flex-wrap">
      <div class="flex items-center gap-3 flex-wrap">
        {#if services.length > 0}
          <span class="text-xs text-fjord-fg-dim">
            {#if filter.trim()}
              {filteredServices.length} of {services.length} services
            {:else}
              {runningCount} running of {services.length} service{services.length === 1 ? '' : 's'}
            {/if}
          </span>
        {/if}
      </div>
      <div class="flex items-center gap-2 flex-wrap">
        {#if services.length > 4 || filter.trim()}
          <input
            type="text"
            bind:value={filter}
            placeholder="Filter services…"
            class="w-56 max-w-full bg-fjord-inset border border-fjord-border rounded-lg px-2.5 py-1.5 text-xs text-fjord-fg focus:outline-none focus:border-fjord-accent"
          />
        {/if}
        <button
          type="button"
          on:click={loadServices}
          disabled={loading || busy}
          class="px-3 py-1.5 rounded-lg text-xs font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary transition-colors disabled:opacity-40"
        >{loading ? 'Refreshing…' : 'Refresh'}</button>
      </div>
    </div>

    {#if (busy && (busyAction === 'start' || busyAction === 'stop' || busyAction === 'restart')) || output.trim()}
      <div
        data-service-output
        class="rounded-xl overflow-hidden border {outputError ? 'border-fjord-danger/45 bg-fjord-danger/5' : 'border-fjord-border bg-fjord-inset'}"
      >
        <div class="flex items-center justify-between gap-2 px-3 py-1.5 bg-fjord-card border-b border-fjord-border text-xs">
          <button
            type="button"
            disabled={busy}
            on:click={() => (outputOpen = !outputOpen)}
            class="flex items-center gap-1.5 font-medium text-left {outputError ? 'text-fjord-danger' : 'text-fjord-fg-secondary'} enabled:hover:text-fjord-fg"
          >
            {#if busy && busyAction}
              <Spinner size={12} />
              <span>{progressVerb(busyAction)} <span class="font-mono">{busyService}</span>…</span>
            {:else}
              <Icon name={outputOpen ? 'chevron-down' : 'chevron-right'} size={12} />
              <span>{outputError ? 'Service failed:' : 'Last service output:'} <span class="font-mono">{outputTitle}</span></span>
            {/if}
          </button>
          {#if !busy}
            <div class="flex items-center gap-2.5 shrink-0">
              <button
                type="button"
                on:click={() => (outputOpen = !outputOpen)}
                class="text-fjord-fg-muted hover:text-fjord-fg"
              >{outputOpen ? 'Hide' : 'Show'}</button>
              <button
                type="button"
                on:click={() => {
                  output = '';
                  outputTitle = '';
                  outputError = false;
                  outputOpen = false;
                }}
                class="text-fjord-fg-muted hover:text-fjord-fg"
              >Dismiss</button>
            </div>
          {/if}
        </div>
        {#if outputOpen || busy}
          <pre
            bind:this={outputEl}
            class="p-3 text-xs font-mono text-fjord-fg-body max-h-52 overflow-y-auto whitespace-pre-wrap"
          >{output || 'Running service command…'}</pre>
        {/if}
      </div>
    {/if}

    {#if loadError}
      <div class="flex items-center justify-between gap-3 bg-fjord-danger/10 border border-fjord-danger/40 text-fjord-danger rounded-xl px-4 py-3 text-sm">
        <span>{loadError}</span>
        <button
          type="button"
          on:click={loadServices}
          class="px-2.5 py-1 rounded bg-fjord-card border border-fjord-border text-xs text-fjord-fg hover:bg-fjord-border"
        >Retry</button>
      </div>
    {:else if loading && services.length === 0}
      <div class="flex items-center gap-2 text-sm text-fjord-fg-muted"><Spinner size={14} /> Reading services…</div>
    {:else if services.length === 0}
      <div class="bg-fjord-card border border-fjord-border rounded-xl p-5 text-sm text-fjord-fg-muted max-w-prose">
        No services detected yet. Install a service package (such as <code class="font-mono">nginx</code> or <code class="font-mono">mosquitto</code>) on the Packages tab, or run commands directly in Shell.
      </div>
    {:else if filteredServices.length === 0}
      <div class="bg-fjord-card border border-fjord-border rounded-xl p-5 text-sm text-fjord-fg-muted">
        No services match "{filter.trim()}".
      </div>
    {:else}
      <div class="bg-fjord-card border border-fjord-border rounded-xl overflow-hidden overflow-x-auto">
        <table class="w-full text-sm">
          <thead class="text-xs uppercase text-fjord-fg-dim border-b border-fjord-border">
            <tr>
              <th class="text-left font-medium px-4 py-2.5">Service</th>
              <th class="text-left font-medium px-4 py-2.5">State</th>
              <th class="text-left font-medium px-4 py-2.5">Start at boot</th>
              <th class="text-right font-medium px-4 py-2.5">Actions</th>
            </tr>
          </thead>
          <tbody>
            {#each filteredServices as s (s.name)}
              {@const rowBusy = busyService === s.name}
              <tr
                data-service-row={s.name}
                class="border-b border-fjord-border/60 last:border-b-0 {rowBusy ? 'bg-fjord-accent/5' : ''}"
              >
                <td class="px-4 py-2 font-mono text-fjord-fg-body">{s.name}</td>
                <td class="px-4 py-2">
                  <span class="px-2 py-0.5 rounded-full text-[11px] font-medium {s.running ? 'bg-fjord-success/15 text-fjord-success' : 'bg-fjord-inset text-fjord-fg-muted'}">
                    {s.running ? 'running' : 'stopped'}
                  </span>
                </td>
                <td class="px-4 py-2 text-xs">
                  <label class="inline-flex items-center gap-1.5 text-fjord-fg-secondary {busy || stackBusy ? 'opacity-60 cursor-not-allowed' : 'cursor-pointer'}">
                    <input
                      type="checkbox"
                      checked={s.enabled}
                      disabled={busy || stackBusy}
                      class="accent-fjord-accent"
                      on:change={(e) => control(s.name, e.currentTarget.checked ? 'enable' : 'disable', e.currentTarget, s.enabled)}
                    />
                    {#if rowBusy && (busyAction === 'enable' || busyAction === 'disable')}
                      <span class="inline-flex items-center gap-1 text-fjord-fg">
                        <Spinner size={11} />
                        {busyAction === 'enable' ? 'Enabling…' : 'Disabling…'}
                      </span>
                    {:else}
                      <span>{s.enabled ? 'Enabled' : 'Disabled'}</span>
                    {/if}
                  </label>
                </td>
                <td class="px-4 py-2 text-right whitespace-nowrap space-x-1.5">
                  <button
                    type="button"
                    data-service-toggle={s.name}
                    on:click={() => control(s.name, s.running ? 'stop' : 'start')}
                    disabled={busy || stackBusy}
                    class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded text-xs font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary transition-colors disabled:opacity-40"
                  >
                    {#if rowBusy && (busyAction === 'start' || busyAction === 'stop')}
                      <Spinner size={11} />
                      <span>{busyAction === 'start' ? 'Starting…' : 'Stopping…'}</span>
                    {:else}
                      <span>{s.running ? 'Stop' : 'Start'}</span>
                    {/if}
                  </button>
                  {#if s.running || (rowBusy && busyAction === 'restart')}
                    <button
                      type="button"
                      data-service-restart={s.name}
                      on:click={() => control(s.name, 'restart')}
                      disabled={busy || stackBusy}
                      class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded text-xs font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary transition-colors disabled:opacity-40"
                    >
                      {#if rowBusy && busyAction === 'restart'}
                        <Spinner size={11} />
                        <span>Restarting…</span>
                      {:else}
                        <span>Restart</span>
                      {/if}
                    </button>
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  {/if}
</div>
