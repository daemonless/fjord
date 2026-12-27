<script context="module" lang="ts">
  export type PortRow = {
    stack?: string;
    appId?: string;
    icon?: string;
    iconRev?: string;
    displayName?: string;
    container: string;
    service?: string;
    engine: string;
    network?: string;
    state: string;
    hostIp: string;
    hostPort: number;
    containerPort: number;
    protocol: string;
    hostNet?: boolean;
    webHttps?: boolean;
    unmanaged?: boolean;
  };
</script>

<script lang="ts">
  import { createEventDispatcher, onMount } from 'svelte';
  import { appIcons, iconFor, initial, loadAppIcons, tile } from './appIcons';
  import EngineMark from './EngineMark.svelte';
  import Icon from './Icon.svelte';
  import MenuField from './MenuField.svelte';
  import { copyText } from './clipboard';
  import { toast } from './toast';

  export let rows: PortRow[] = [];
  export let showEngines = false;

  const dispatch = createEventDispatcher<{ selectStack: string }>();

  let viewMode: 'port' | 'stack' = 'port';

  let query = '';
  // Filter key: 'all' | 'conflicts' | 'net:<name>' | 'scope:wildcard' | 'scope:loopback' | 'ip:<addr>'
  let networkFilter = 'all';
  let menuOpen = false;
  let showStopped = true;
  let sortBy: 'port' | 'bind' | 'stack' | 'container' = 'port';
  let sortAsc = true;
  let copiedKey = '';

  onMount(() => {
    loadAppIcons();
  });

  const isWildcard = (ip: string) => !ip || ip === '0.0.0.0' || ip === '::' || ip === '[::]' || ip === '*';
  const isLoopback = (ip: string) => ip === '127.0.0.1' || ip === '::1' || ip === '[::1]';

  function formatBind(ip: string): string {
    if (isWildcard(ip)) return '0.0.0.0 [::]';
    return ip;
  }

  function rowNet(r: PortRow): string {
    if (r.network) return r.network;
    if (r.hostNet) return 'host';
    return r.engine === 'appjail' ? 'virtualnet' : 'bridge';
  }

  function dotCls(state: string): string {
    if (state === 'running') return 'bg-fjord-success';
    if (state === 'crashed' || state === 'dead') return 'bg-fjord-danger';
    if (state === 'starting') return 'bg-fjord-warning';
    return 'bg-fjord-fg-faint';
  }

  function rowIcon(r: PortRow, icons: Record<string, string>): string {
    if (!r.stack && !r.appId) return '';
    return iconFor(icons, {
      name: r.stack || r.appId || '',
      icon: r.icon,
      iconRev: r.iconRev,
      displayName: r.displayName,
      state: r.appId ? { origin: { app_id: r.appId } } : undefined,
    });
  }

  function bindsOverlap(a: string, b: string): boolean {
    if (isWildcard(a) || isWildcard(b)) return true;
    return a === b;
  }

  function rowIdentity(r: PortRow): string {
    return `${r.engine}:${r.stack || ''}:${r.container}:${r.hostIp}:${r.hostPort}/${r.protocol}`;
  }

  $: conflictKeys = (() => {
    const out = new Set<string>();
    for (let i = 0; i < rows.length; i++) {
      for (let j = i + 1; j < rows.length; j++) {
        const a = rows[i];
        const b = rows[j];
        if (a.hostPort !== b.hostPort || a.protocol !== b.protocol) continue;
        if (a.container === b.container && a.engine === b.engine) continue;
        if (bindsOverlap(a.hostIp, b.hostIp)) {
          out.add(rowIdentity(a));
          out.add(rowIdentity(b));
        }
      }
    }
    return out;
  })();

  $: conflictPortCount = new Set(
    rows.filter((r) => conflictKeys.has(rowIdentity(r))).map((r) => `${r.hostPort}/${r.protocol}`),
  ).size;

  $: hasStopped = rows.some((r) => r.state !== 'running');
  $: baseRows = rows.filter((r) => showStopped || r.state === 'running');

  $: distinctNets = Array.from(new Set(baseRows.map(rowNet))).sort();
  $: distinctHostIPs = Array.from(
    new Set(baseRows.map((r) => r.hostIp).filter((ip) => !isWildcard(ip) && !isLoopback(ip))),
  ).sort();
  $: hasWildcard = baseRows.some((r) => isWildcard(r.hostIp));
  $: hasLoopback = baseRows.some((r) => isLoopback(r.hostIp));

  $: if (networkFilter === 'conflicts' && conflictPortCount === 0) {
    networkFilter = 'all';
  }

  function filterLabel(f: string): string {
    if (f === 'all') return 'All networks';
    if (f === 'conflicts') return 'Conflicts only';
    if (f.startsWith('net:')) return `Network: ${f.slice(4)}`;
    if (f === 'scope:wildcard') return 'All interfaces (0.0.0.0)';
    if (f === 'scope:loopback') return 'Localhost (127.0.0.1)';
    if (f.startsWith('ip:')) return f.slice(3);
    return 'All networks';
  }

  function pickFilter(f: string) {
    networkFilter = f;
    menuOpen = false;
  }

  function matchesNetworkFilter(r: PortRow, f: string): boolean {
    if (f === 'all') return true;
    if (f === 'conflicts') return conflictKeys.has(rowIdentity(r));
    if (f.startsWith('net:')) return rowNet(r) === f.slice(4);
    if (f === 'scope:wildcard') return isWildcard(r.hostIp);
    if (f === 'scope:loopback') return isLoopback(r.hostIp);
    if (f.startsWith('ip:')) return r.hostIp === f.slice(3);
    return true;
  }

  function toggleSort(col: typeof sortBy) {
    if (sortBy === col) {
      sortAsc = !sortAsc;
    } else {
      sortBy = col;
      sortAsc = true;
    }
  }

  $: filtered = (() => {
    const list = baseRows.filter((r) => {
      if (!matchesNetworkFilter(r, networkFilter)) return false;
      const q = query.trim().toLowerCase();
      if (!q) return true;
      return (
        String(r.hostPort).includes(q) ||
        String(r.containerPort).includes(q) ||
        r.protocol.toLowerCase().includes(q) ||
        formatBind(r.hostIp).toLowerCase().includes(q) ||
        rowNet(r).toLowerCase().includes(q) ||
        (r.displayName || r.stack || '').toLowerCase().includes(q) ||
        r.container.toLowerCase().includes(q) ||
        r.engine.toLowerCase().includes(q) ||
        (r.unmanaged && 'unmanaged'.includes(q))
      );
    });

    const dir = sortAsc ? 1 : -1;
    return [...list].sort((a, b) => {
      let cmp = 0;
      if (sortBy === 'port') {
        cmp = a.hostPort - b.hostPort || a.protocol.localeCompare(b.protocol);
      } else if (sortBy === 'bind') {
        cmp = formatBind(a.hostIp).localeCompare(formatBind(b.hostIp)) || a.hostPort - b.hostPort;
      } else if (sortBy === 'stack') {
        cmp = (a.displayName || a.stack || '~' + a.container).localeCompare(b.displayName || b.stack || '~' + b.container) || a.hostPort - b.hostPort;
      } else {
        cmp = a.container.localeCompare(b.container) || a.hostPort - b.hostPort;
      }
      return cmp * dir;
    });
  })();

  type StackGroup = {
    key: string;
    stack?: string;
    appId?: string;
    icon?: string;
    iconRev?: string;
    label: string;
    state: string;
    engine: string;
    unmanaged?: boolean;
    hasConflict: boolean;
    ports: PortRow[];
  };

  $: grouped = (() => {
    const map = new Map<string, StackGroup>();
    for (const r of filtered) {
      const key = r.stack ? `stack:${r.stack}` : `ext:${r.engine}:${r.container}`;
      let g = map.get(key);
      if (!g) {
        g = {
          key,
          stack: r.stack,
          appId: r.appId,
          icon: r.icon,
          iconRev: r.iconRev,
          label: r.displayName || r.stack || r.container,
          state: r.state,
          engine: r.engine,
          unmanaged: r.unmanaged,
          hasConflict: false,
          ports: [],
        };
        map.set(key, g);
      }
      if (r.state === 'running') g.state = 'running';
      if (conflictKeys.has(rowIdentity(r))) g.hasConflict = true;
      g.ports.push(r);
    }
    return Array.from(map.values()).sort((a, b) => a.ports[0].hostPort - b.ports[0].hostPort);
  })();

  function targetHostFor(r: PortRow): string {
    if (!isWildcard(r.hostIp)) return r.hostIp.includes(':') && !r.hostIp.startsWith('[') ? `[${r.hostIp}]` : r.hostIp;
    const h = typeof window !== 'undefined' ? window.location.hostname : 'localhost';
    return h || 'localhost';
  }

  function canOpenPort(r: PortRow): boolean {
    if (r.state !== 'running' || r.protocol !== 'tcp') return false;
    if (r.hostPort === 53 || r.hostPort === 22) return false;
    if (isLoopback(r.hostIp)) {
      const h = typeof window !== 'undefined' ? window.location.hostname : '';
      return h === 'localhost' || h === '127.0.0.1' || h === '[::1]';
    }
    return true;
  }

  function openUrlFor(r: PortRow): string {
    const scheme = r.webHttps || r.hostPort === 443 || r.hostPort === 8443 ? 'https' : 'http';
    const host = targetHostFor(r);
    if ((scheme === 'http' && r.hostPort === 80) || (scheme === 'https' && r.hostPort === 443)) {
      return `${scheme}://${host}`;
    }
    return `${scheme}://${host}:${r.hostPort}`;
  }

  async function copyEndpoint(r: PortRow) {
    const text = `${targetHostFor(r)}:${r.hostPort}`;
    const key = rowIdentity(r);
    if (await copyText(text)) {
      copiedKey = key;
      toast(`Copied ${text}`, { kind: 'success' });
      setTimeout(() => {
        if (copiedKey === key) copiedKey = '';
      }, 1600);
    } else {
      toast(text, { kind: 'info' });
    }
  }

  const gridCols = 'sm:grid-cols-[8rem_12rem_minmax(10rem,1.2fr)_minmax(12rem,1.55fr)_6rem]';
</script>

<div class="flex flex-col gap-3">
  {#if conflictPortCount > 0}
    <div class="flex items-center justify-between gap-3 px-3.5 py-2.5 rounded-xl border border-fjord-warning/35 bg-fjord-warning/10 text-xs text-fjord-warning">
      <div class="flex items-center gap-2 min-w-0">
        <Icon name="alert" size={15} />
        <span>
          {conflictPortCount === 1
            ? '1 host port is claimed by more than one container.'
            : `${conflictPortCount} host ports are claimed by more than one container.`}
          Starting both will fail until one moves to another port.
        </span>
      </div>
      <button
        type="button"
        on:click={() => (networkFilter = networkFilter === 'conflicts' ? 'all' : 'conflicts')}
        class="shrink-0 px-2.5 py-1 rounded-md font-medium border border-fjord-warning/40 hover:bg-fjord-warning/15 transition-colors"
      >{networkFilter === 'conflicts' ? 'Show all' : 'Show conflicts'}</button>
    </div>
  {/if}

  <div class="flex flex-wrap items-center justify-between gap-2.5">
    <div class="flex flex-wrap items-center gap-2.5 flex-1 min-w-0">
      <div class="relative flex-1 min-w-52 max-w-xs">
        <span class="absolute left-3 top-1/2 -translate-y-1/2 text-fjord-fg-faint pointer-events-none">
          <Icon name="search" size={14} />
        </span>
        <input
          type="text"
          bind:value={query}
          placeholder="Filter ports, IPs, or apps"
          class="w-full bg-fjord-inset border border-fjord-border rounded-lg pl-8 pr-8 py-1.5 text-sm text-fjord-fg-body placeholder:text-fjord-fg-faint focus:outline-none focus:border-fjord-accent transition-colors"
        />
        {#if query}
          <button
            type="button"
            on:click={() => (query = '')}
            aria-label="Clear filter"
            title="Clear filter"
            class="absolute right-2.5 top-1/2 -translate-y-1/2 text-fjord-fg-dim hover:text-fjord-fg"
          ><Icon name="close" size={13} /></button>
        {/if}
      </div>

      <MenuField bind:open={menuOpen} label={filterLabel(networkFilter)} title="Filter by network or bound address">
        <button
          type="button"
          role="menuitemradio"
          aria-checked={networkFilter === 'all'}
          on:click={() => pickFilter('all')}
          class="w-full flex items-center justify-between px-3 py-1.5 text-sm text-left hover:bg-fjord-inset {networkFilter === 'all' ? 'text-fjord-fg font-medium' : 'text-fjord-fg-secondary'}"
        >
          <span>All networks</span>
          {#if networkFilter === 'all'}<Icon name="check" size={13} class="text-fjord-accent" />{/if}
        </button>

        {#if distinctNets.length > 0}
          <div class="border-t border-fjord-border my-1"></div>
          <div class="px-3 py-1 text-[11px] font-semibold uppercase tracking-wider text-fjord-fg-faint">Networks</div>
          {#each distinctNets as n (n)}
            {@const key = `net:${n}`}
            <button
              type="button"
              role="menuitemradio"
              aria-checked={networkFilter === key}
              on:click={() => pickFilter(key)}
              class="w-full flex items-center justify-between px-3 py-1.5 text-sm text-left hover:bg-fjord-inset {networkFilter === key ? 'text-fjord-fg font-medium' : 'text-fjord-fg-secondary'}"
            >
              <span class="font-mono">{n}</span>
              {#if networkFilter === key}<Icon name="check" size={13} class="text-fjord-accent" />{/if}
            </button>
          {/each}
        {/if}

        {#if hasWildcard || hasLoopback || distinctHostIPs.length > 0}
          <div class="border-t border-fjord-border my-1"></div>
          <div class="px-3 py-1 text-[11px] font-semibold uppercase tracking-wider text-fjord-fg-faint">Bound address</div>
          {#if hasWildcard}
            <button
              type="button"
              role="menuitemradio"
              aria-checked={networkFilter === 'scope:wildcard'}
              on:click={() => pickFilter('scope:wildcard')}
              class="w-full flex items-center justify-between px-3 py-1.5 text-sm text-left hover:bg-fjord-inset {networkFilter === 'scope:wildcard' ? 'text-fjord-fg font-medium' : 'text-fjord-fg-secondary'}"
            >
              <span>All interfaces <span class="font-mono text-xs text-fjord-fg-dim">0.0.0.0 [::]</span></span>
              {#if networkFilter === 'scope:wildcard'}<Icon name="check" size={13} class="text-fjord-accent" />{/if}
            </button>
          {/if}
          {#if hasLoopback}
            <button
              type="button"
              role="menuitemradio"
              aria-checked={networkFilter === 'scope:loopback'}
              on:click={() => pickFilter('scope:loopback')}
              class="w-full flex items-center justify-between px-3 py-1.5 text-sm text-left hover:bg-fjord-inset {networkFilter === 'scope:loopback' ? 'text-fjord-fg font-medium' : 'text-fjord-fg-secondary'}"
            >
              <span>Localhost <span class="font-mono text-xs text-fjord-fg-dim">127.0.0.1</span></span>
              {#if networkFilter === 'scope:loopback'}<Icon name="check" size={13} class="text-fjord-accent" />{/if}
            </button>
          {/if}
          {#each distinctHostIPs as ip (ip)}
            {@const key = `ip:${ip}`}
            <button
              type="button"
              role="menuitemradio"
              aria-checked={networkFilter === key}
              on:click={() => pickFilter(key)}
              class="w-full flex items-center justify-between px-3 py-1.5 text-sm text-left hover:bg-fjord-inset {networkFilter === key ? 'text-fjord-fg font-medium' : 'text-fjord-fg-secondary'}"
            >
              <span class="font-mono">{ip}</span>
              {#if networkFilter === key}<Icon name="check" size={13} class="text-fjord-accent" />{/if}
            </button>
          {/each}
        {/if}
      </MenuField>
    </div>

    <div class="flex items-center gap-3 shrink-0">
      {#if hasStopped}
        <label class="flex items-center gap-1.5 text-xs text-fjord-fg-muted cursor-pointer select-none">
          <input type="checkbox" bind:checked={showStopped} class="accent-fjord-accent" />
          Stopped
        </label>
      {/if}

      <div class="inline-flex rounded-lg border border-fjord-border bg-fjord-inset p-0.5 text-xs" title="Group rows by port or by stack">
        <button
          type="button"
          on:click={() => (viewMode = 'port')}
          class="rounded-md px-2.5 py-1 transition-colors flex items-center gap-1.5 {viewMode === 'port'
            ? 'bg-fjord-border font-semibold text-fjord-fg'
            : 'text-fjord-fg-muted hover:text-fjord-fg'}"
        ><Icon name="list" size={12} /> By port</button>
        <button
          type="button"
          on:click={() => (viewMode = 'stack')}
          class="rounded-md px-2.5 py-1 transition-colors flex items-center gap-1.5 {viewMode === 'stack'
            ? 'bg-fjord-border font-semibold text-fjord-fg'
            : 'text-fjord-fg-muted hover:text-fjord-fg'}"
        ><Icon name="stack" size={12} /> By stack</button>
      </div>
    </div>
  </div>

  {#if filtered.length === 0}
    <div class="border border-fjord-border rounded-xl px-4 py-8 text-center text-sm text-fjord-fg-dim">
      {#if rows.length === 0}
        No containers are publishing ports on this host.
      {:else}
        No published ports match the current filter.
      {/if}
    </div>
  {:else if viewMode === 'port'}
    <div class="border border-fjord-border rounded-xl overflow-hidden">
      <div class="hidden sm:grid {gridCols} gap-3 px-4 py-2 bg-fjord-inset/60 border-b border-fjord-border text-xs font-medium text-fjord-fg-dim select-none">
        <button
          type="button"
          on:click={() => toggleSort('port')}
          class="flex items-center gap-1 text-left hover:text-fjord-fg transition-colors"
        >
          <span>Port</span>
          {#if sortBy === 'port'}
            <Icon name={sortAsc ? 'chevron-up' : 'chevron-down'} size={12} />
          {/if}
        </button>
        <button
          type="button"
          on:click={() => toggleSort('bind')}
          class="flex items-center gap-1 text-left hover:text-fjord-fg transition-colors"
        >
          <span>Bound on</span>
          {#if sortBy === 'bind'}
            <Icon name={sortAsc ? 'chevron-up' : 'chevron-down'} size={12} />
          {/if}
        </button>
        <button
          type="button"
          on:click={() => toggleSort('stack')}
          class="flex items-center gap-1 text-left hover:text-fjord-fg transition-colors"
        >
          <span>Stack</span>
          {#if sortBy === 'stack'}
            <Icon name={sortAsc ? 'chevron-up' : 'chevron-down'} size={12} />
          {/if}
        </button>
        <button
          type="button"
          on:click={() => toggleSort('container')}
          class="flex items-center gap-1 text-left hover:text-fjord-fg transition-colors"
        >
          <span>Container</span>
          {#if sortBy === 'container'}
            <Icon name={sortAsc ? 'chevron-up' : 'chevron-down'} size={12} />
          {/if}
        </button>
        <div class="text-right">{showEngines ? 'Engine' : ''}</div>
      </div>

      <div class="divide-y divide-fjord-border">
        {#each filtered as r (rowIdentity(r))}
          {@const key = rowIdentity(r)}
          {@const iconUrl = rowIcon(r, $appIcons)}
          {@const conflict = conflictKeys.has(key)}
          <div class="group grid grid-cols-1 {gridCols} gap-1.5 sm:gap-3 items-center px-4 py-2.5 text-sm transition-colors {conflict ? 'bg-fjord-warning/5 hover:bg-fjord-warning/10' : 'hover:bg-fjord-inset/35'} {r.state !== 'running' ? 'opacity-65' : ''}">
            <div class="font-mono flex items-center gap-1.5 flex-wrap">
              <span class="text-fjord-fg font-semibold tabular-nums">{r.hostPort}</span>
              <span class="text-[11px] px-1.5 py-0.2 rounded {r.protocol === 'udp' ? 'bg-fjord-warning/15 text-fjord-warning' : 'text-fjord-fg-dim'}">{r.protocol}</span>
              {#if r.containerPort && r.containerPort !== r.hostPort}
                <span class="text-fjord-fg-faint text-xs tabular-nums" title="Maps to container port {r.containerPort}">&rarr; {r.containerPort}</span>
              {/if}
              {#if conflict}
                <span class="text-[10px] font-sans font-semibold uppercase tracking-wide px-1.5 py-0.5 rounded bg-fjord-warning/20 text-fjord-warning">conflict</span>
              {/if}
            </div>

            <div class="font-mono text-xs flex items-center gap-1.5 flex-wrap">
              {#if isWildcard(r.hostIp)}
                <span class="text-fjord-fg-secondary">0.0.0.0 [::]</span>
              {:else if isLoopback(r.hostIp)}
                <span class="bg-fjord-border/80 text-fjord-fg-muted px-1.5 py-0.5 rounded" title="Reachable only from this host">{r.hostIp}</span>
              {:else}
                <span class="bg-fjord-accent/15 text-fjord-accent px-1.5 py-0.5 rounded">{r.hostIp}</span>
              {/if}
              {#if r.hostNet || rowNet(r) === 'host'}
                <span class="font-sans text-[10px] font-medium bg-fjord-border/70 text-fjord-fg-dim px-1.5 py-0.5 rounded" title="Service runs on the host network stack">host</span>
              {/if}
            </div>

            <div class="min-w-0 flex items-center gap-2">
              <span class="w-2 h-2 rounded-full shrink-0 {dotCls(r.state)}" title={r.state}></span>
              {#if iconUrl}
                <img src={iconUrl} alt="" class="w-4 h-4 rounded shrink-0 object-contain" />
              {:else if r.stack || r.displayName}
                <span
                  class="w-4 h-4 rounded shrink-0 flex items-center justify-center text-[8px] font-bold tracking-tighter text-white"
                  style="background: {tile(r.displayName || r.stack || r.container)}"
                >{initial(r.displayName || r.stack || r.container)}</span>
              {:else}
                <span class="w-4 h-4 rounded shrink-0 bg-fjord-border flex items-center justify-center text-fjord-fg-muted">
                  <EngineMark engine={r.engine} size={11} />
                </span>
              {/if}

              {#if r.stack}
                <button
                  type="button"
                  on:click={() => r.stack && dispatch('selectStack', r.stack)}
                  class="text-fjord-fg hover:text-fjord-accent font-medium truncate text-left transition-colors"
                >{r.displayName || r.stack}</button>
              {:else}
                <span class="text-fjord-fg-dim text-xs bg-fjord-border px-1.5 py-0.5 rounded">unmanaged</span>
              {/if}
              {#if r.state !== 'running'}
                <span class="text-[11px] text-fjord-fg-faint shrink-0">{r.state}</span>
              {/if}
            </div>

            <div class="font-mono text-xs text-fjord-fg-muted truncate" title={r.container}>
              {r.container}
            </div>

            <div class="flex items-center justify-end gap-1">
              <div class="flex items-center gap-0.5 opacity-100 sm:opacity-0 sm:group-hover:opacity-100 focus-within:opacity-100 transition-opacity">
                <button
                  type="button"
                  on:click={() => copyEndpoint(r)}
                  aria-label="Copy {targetHostFor(r)}:{r.hostPort}"
                  title="Copy {targetHostFor(r)}:{r.hostPort}"
                  class="p-1 rounded hover:bg-fjord-border text-fjord-fg-dim hover:text-fjord-fg transition-colors"
                >
                  <Icon name={copiedKey === key ? 'check' : 'copy'} size={13} class={copiedKey === key ? 'text-fjord-success' : ''} />
                </button>
                {#if canOpenPort(r)}
                  <a
                    href={openUrlFor(r)}
                    target="_blank"
                    rel="noopener noreferrer"
                    title="Open {openUrlFor(r)}"
                    class="p-1 rounded hover:bg-fjord-border text-fjord-fg-dim hover:text-fjord-accent transition-colors"
                  >
                    <Icon name="external" size={13} />
                  </a>
                {/if}
              </div>
              {#if showEngines}
                <span class="hidden sm:inline group-hover:hidden font-mono text-xs text-fjord-fg-dim">{r.engine}</span>
              {/if}
            </div>
          </div>
        {/each}
      </div>
    </div>
  {:else}
    <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
      {#each grouped as g (g.key)}
        {@const iconUrl = g.stack || g.appId
          ? iconFor($appIcons, {
              name: g.stack || g.appId || '',
              icon: g.icon,
              iconRev: g.iconRev,
              displayName: g.label,
              state: g.appId ? { origin: { app_id: g.appId } } : undefined,
            })
          : ''}
        <div class="px-4 py-3 flex flex-col sm:flex-row sm:items-center gap-2.5 sm:gap-4 hover:bg-fjord-inset/25 transition-colors {g.hasConflict ? 'bg-fjord-warning/5' : ''} {g.state !== 'running' ? 'opacity-65' : ''}">
          <div class="sm:w-60 shrink-0 min-w-0 flex items-center gap-2.5">
            <span class="w-2 h-2 rounded-full shrink-0 {dotCls(g.state)}" title={g.state}></span>
            {#if iconUrl}
              <img src={iconUrl} alt="" class="w-5 h-5 rounded shrink-0 object-contain" />
            {:else if g.stack}
              <span
                class="w-5 h-5 rounded shrink-0 flex items-center justify-center text-[9px] font-bold tracking-tighter text-white"
                style="background: {tile(g.label)}"
              >{initial(g.label)}</span>
            {:else}
              <span class="w-5 h-5 rounded shrink-0 bg-fjord-border flex items-center justify-center text-fjord-fg-muted">
                <EngineMark engine={g.engine} size={12} />
              </span>
            {/if}

            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-1.5">
                {#if g.stack}
                  <button
                    type="button"
                    on:click={() => g.stack && dispatch('selectStack', g.stack)}
                    class="text-sm font-medium text-fjord-fg hover:text-fjord-accent truncate text-left transition-colors"
                  >{g.label}</button>
                {:else}
                  <span class="font-mono text-sm text-fjord-fg-secondary truncate">{g.label}</span>
                  <span class="text-[10px] bg-fjord-border text-fjord-fg-muted px-1.5 py-0.5 rounded shrink-0">unmanaged</span>
                {/if}
              </div>
              <div class="text-[11px] text-fjord-fg-faint font-mono truncate">
                {g.ports.length === 1 ? g.ports[0].container : `${g.ports[0].container}`}{showEngines ? ` · ${g.engine}` : ''}{g.state !== 'running' ? ` · ${g.state}` : ''}
              </div>
            </div>
          </div>

          <div class="flex-1 flex flex-wrap gap-1.5">
            {#each g.ports as p (rowIdentity(p))}
              {@const pConflict = conflictKeys.has(rowIdentity(p))}
              <div
                class="inline-flex items-center gap-1.5 font-mono text-xs px-2.5 py-1 rounded-lg border transition-colors {pConflict
                  ? 'border-fjord-warning/50 bg-fjord-warning/10'
                  : 'border-fjord-border bg-fjord-inset hover:border-fjord-fg-faint'}"
                title="{p.container} ({formatBind(p.hostIp)}:{p.hostPort} -> {p.containerPort}/{p.protocol})"
              >
                {#if !isWildcard(p.hostIp)}
                  <span class="{isLoopback(p.hostIp) ? 'text-fjord-fg-dim' : 'text-fjord-accent'}">{p.hostIp}:</span>
                {/if}
                <span class="text-fjord-fg font-semibold tabular-nums">{p.hostPort}</span>
                <span class="{p.protocol === 'udp' ? 'text-fjord-warning' : 'text-fjord-fg-dim'}">/{p.protocol}</span>
                {#if p.containerPort && p.containerPort !== p.hostPort}
                  <span class="text-fjord-fg-faint tabular-nums">&rarr; {p.containerPort}</span>
                {/if}
                {#if p.hostNet || rowNet(p) === 'host'}
                  <span class="font-sans text-[10px] text-fjord-fg-dim">host</span>
                {/if}
                <button
                  type="button"
                  on:click={() => copyEndpoint(p)}
                  aria-label="Copy {targetHostFor(p)}:{p.hostPort}"
                  title="Copy {targetHostFor(p)}:{p.hostPort}"
                  class="ml-0.5 text-fjord-fg-faint hover:text-fjord-fg"
                ><Icon name={copiedKey === rowIdentity(p) ? 'check' : 'copy'} size={11} class={copiedKey === rowIdentity(p) ? 'text-fjord-success' : ''} /></button>
                {#if canOpenPort(p)}
                  <a
                    href={openUrlFor(p)}
                    target="_blank"
                    rel="noopener noreferrer"
                    title="Open {openUrlFor(p)}"
                    class="text-fjord-fg-faint hover:text-fjord-accent"
                  ><Icon name="external" size={11} /></a>
                {/if}
              </div>
            {/each}
          </div>
        </div>
      {/each}
    </div>
  {/if}
</div>
