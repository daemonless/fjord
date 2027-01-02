<script lang="ts">
  import { createEventDispatcher, onMount, onDestroy, tick } from 'svelte';
  import Terminal from './Terminal.svelte';
  import LogView from './LogView.svelte';
  import Shell from './Shell.svelte';
  import Icon from './Icon.svelte';
  import { saveSplitDock, type PanelDock, type SplitDock } from './panelDock';
  import { primaryContainer, serviceLabel, type Stack } from './stacks';

  export let stack: Stack;
  export let hostOS = '';
  export let open = true;
  export let tab: 'output' | 'logs' | 'shell' = 'output';
  export let dock: SplitDock = 'bottom';
  export let maximized = false;
  export let activeShellCount = 0;
  export let outputLogs = '';
  export let termStatus: 'idle' | 'running' | 'error' = 'idle';
  export let statusMessage = '';

  const dispatch = createEventDispatcher<{
    dragmove: { clientX: number; clientY: number };
    dragend: { clientX: number; clientY: number };
    dragcancel: void;
  }>();

  let shellRef: Shell | null = null;
  let containerLogs: Record<string, string> = {};

  const clamp = (v: number, lo: number, hi: number) => Math.min(hi, Math.max(lo, v));
  const loadSize = (key: string, def: number) => {
    try {
      return Number(localStorage.getItem(key)) || def;
    } catch {
      return def;
    }
  };
  const saveSize = (key: string, v: number) => {
    try {
      localStorage.setItem(key, String(v));
    } catch {}
  };

  let drawerHeight = loadSize('fjord.drawerH', 264);
  function setDrawer(h: number) {
    drawerHeight = clamp(h, 136, 680);
    saveSize('fjord.drawerH', drawerHeight);
  }

  let drawerWidth = loadSize('fjord.drawerW', 540);
  function setDrawerWidth(w: number) {
    drawerWidth = clamp(w, 320, 960);
    saveSize('fjord.drawerW', drawerWidth);
  }

  function setDrawerOpen(v: boolean) {
    open = v;
    if (!v) maximized = false;
    try {
      localStorage.setItem('fjord.drawerOpen', v ? '1' : '0');
    } catch {}
  }

  export function applyDropDock(target: PanelDock) {
    if (target === 'full') {
      maximized = true;
    } else {
      maximized = false;
      dock = target;
      saveSplitDock(target);
    }
    open = true;
    try {
      localStorage.setItem('fjord.drawerOpen', '1');
    } catch {}
    if (tab === 'shell') {
      tick().then(() => shellRef?.focus());
    }
  }

  export function setDockTarget(target: PanelDock) {
    if (target === 'full') {
      maximized = !maximized;
    } else {
      maximized = false;
      dock = target;
      saveSplitDock(target);
    }
    open = true;
    try {
      localStorage.setItem('fjord.drawerOpen', '1');
    } catch {}
    if (tab === 'shell') {
      tick().then(() => shellRef?.focus());
    }
  }

  export async function focusShell() {
    stopLogs();
    tab = 'shell';
    open = true;
    try {
      localStorage.setItem('fjord.drawerTab', 'shell');
      localStorage.setItem('fjord.drawerOpen', '1');
    } catch {}
    await tick();
    shellRef?.focus();
  }

  // Drag-to-resize action: reports incremental pointer deltas to onMove.
  function resizer(node: HTMLElement, opts: { axis: 'x' | 'y'; onMove: (delta: number) => void }) {
    let last = 0;
    const pos = (e: PointerEvent) => (opts.axis === 'x' ? e.clientX : e.clientY);
    function move(e: PointerEvent) {
      const cur = pos(e);
      opts.onMove(cur - last);
      last = cur;
    }
    function up(e: PointerEvent) {
      node.releasePointerCapture(e.pointerId);
      node.removeEventListener('pointermove', move);
      node.removeEventListener('pointerup', up);
      document.body.style.cursor = '';
      document.body.style.userSelect = '';
    }
    function down(e: PointerEvent) {
      e.preventDefault();
      last = pos(e);
      node.setPointerCapture(e.pointerId);
      node.addEventListener('pointermove', move);
      node.addEventListener('pointerup', up);
      document.body.style.cursor = opts.axis === 'x' ? 'col-resize' : 'row-resize';
      document.body.style.userSelect = 'none';
    }
    node.addEventListener('pointerdown', down);
    return { destroy: () => node.removeEventListener('pointerdown', down) };
  }

  // code-server-style drag-to-dock on the panel header bar.
  let dragCleanup: (() => void) | null = null;
  function onHeaderPointerDown(e: PointerEvent) {
    if (e.button !== 0) return;
    if (typeof window !== 'undefined' && !window.matchMedia('(min-width: 1024px)').matches) return;
    const target = e.target as HTMLElement | null;
    if (target?.closest('button, select, input, a, label')) return;
    const startX = e.clientX;
    const startY = e.clientY;
    let dragging = false;

    function cleanup() {
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onUp);
      window.removeEventListener('pointercancel', onCancel);
      window.removeEventListener('keydown', onEsc);
      document.body.style.cursor = '';
      document.body.style.userSelect = '';
      dragCleanup = null;
    }

    function onMove(ev: PointerEvent) {
      if (!dragging) {
        if (Math.hypot(ev.clientX - startX, ev.clientY - startY) < 6) return;
        dragging = true;
        document.body.style.cursor = 'grabbing';
        document.body.style.userSelect = 'none';
      }
      dispatch('dragmove', { clientX: ev.clientX, clientY: ev.clientY });
    }

    function onUp(ev: PointerEvent) {
      const wasDragging = dragging;
      cleanup();
      if (wasDragging) {
        dispatch('dragend', { clientX: ev.clientX, clientY: ev.clientY });
      }
    }

    function onCancel() {
      const wasDragging = dragging;
      cleanup();
      if (wasDragging) dispatch('dragcancel');
    }

    function onEsc(ev: KeyboardEvent) {
      if (ev.key === 'Escape' && dragging) {
        ev.preventDefault();
        cleanup();
        dispatch('dragcancel');
      }
    }

    dragCleanup?.();
    dragCleanup = cleanup;
    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onUp);
    window.addEventListener('pointercancel', onCancel);
    window.addEventListener('keydown', onEsc);
  }

  function onHeaderDblClick(e: MouseEvent) {
    const target = e.target as HTMLElement | null;
    if (target?.closest('button, select, input, a, label')) return;
    setDockTarget('full');
  }

  const DOWN_STATES = new Set(['stopped', 'exited', 'created', 'configured', 'dead']);

  let shellPick = '';
  $: shellContainers = stack.status?.containers ?? [];
  $: shellContainer =
    shellPick && shellContainers.some((c) => c.name === shellPick)
      ? shellPick
      : primaryContainer(stack.compose ?? '', shellContainers);
  // A Podman persistent jail stopped in place keeps its container with state
  // "exited" rather than disappearing from containers[]. Treat all non-running
  // lifecycle states as down so Shell never reconnect-loops against a stopped jail.
  $: shellContainerUp = !DOWN_STATES.has(
    shellContainers.find((c) => c.name === shellContainer)?.state ?? 'stopped',
  );

  // Probe active persistent shells when switching stacks so the Shell badge
  // shows live sessions even before clicking the Shell tab.
  let probedFor = '';
  $: {
    const key = shellContainerUp && shellContainer ? `${stack.name}/${shellContainer}` : '';
    if (!key) {
      probedFor = '';
      activeShellCount = 0;
    } else if (key !== probedFor) {
      probedFor = key;
      const sName = stack.name;
      const cName = shellContainer;
      fetch(`/api/stacks/${encodeURIComponent(sName)}/shells?container=${encodeURIComponent(cName)}`, {
        cache: 'no-store',
      })
        .then((r) => (r.ok ? r.json() : null))
        .then((d) => {
          if (probedFor === `${sName}/${cName}` && Array.isArray(d?.shells)) {
            activeShellCount = d.shells.length;
          }
        })
        .catch(() => {});
    }
  }

  let logController: AbortController | null = null;
  let logStacking = '';

  let logsSel: Record<string, boolean> = {};
  let logsMenuOpen = false;
  $: logsSelected = shellContainers.filter((c) => logsSel[c.name] !== false).map((c) => c.name);
  $: logsAll = shellContainers.length > 0 && logsSelected.length === shellContainers.length;
  $: logsWaitingForContainers = (termStatus === 'running' || !!stack.busy) && shellContainers.length === 0;
  // Latch auto-start only when the Logs tab was actively waiting for
  // containers to appear; clears on fire so an empty exited log stream or
  // manual stop never triggers a fetch loop.
  let waitingLogsFor = '';
  $: if (open && tab === 'logs' && logsWaitingForContainers) {
    waitingLogsFor = stack.name;
  } else if (waitingLogsFor === stack.name && (!open || tab !== 'logs')) {
    waitingLogsFor = '';
  } else if (open && tab === 'logs' && !logsWaitingForContainers && waitingLogsFor === stack.name && shellContainers.length > 0) {
    waitingLogsFor = '';
    streamLogs(stack.name);
  }

  function setLogs(pick: (name: string) => boolean) {
    for (const c of shellContainers) logsSel[c.name] = pick(c.name);
    logsSel = logsSel;
    streamLogs(stack.name);
  }

  export async function streamLogs(name: string) {
    logController?.abort();
    const ctrl = new AbortController();
    logController = ctrl;
    logStacking = name;
    containerLogs[name] = '';
    open = true;
    const selected = shellContainers.filter((c) => logsSel[c.name] !== false).map((c) => c.name);
    const all = selected.length === shellContainers.length;
    if (shellContainers.length > 1 && selected.length === 0) {
      containerLogs[name] = '[no services selected: pick one under Services, or All]\n';
      if (logController === ctrl) logStacking = '';
      return;
    }
    try {
      const scope = all ? '' : selected.map((c) => `&container=${encodeURIComponent(c)}`).join('');
      const res = await fetch(`/api/stacks/${encodeURIComponent(name)}/logs?follow=1&tail=200${scope}`, { signal: ctrl.signal });
      if (!res.ok) {
        containerLogs[name] += `[ERROR]: ${(await res.text()).trim() || `HTTP ${res.status}`}\n`;
        return;
      }
      const reader = res.body?.getReader();
      if (reader) {
        const decoder = new TextDecoder('utf-8');
        while (true) {
          const { done, value } = await reader.read();
          if (done) {
            const tail = decoder.decode();
            if (tail) containerLogs[name] += tail;
            break;
          }
          containerLogs[name] += decoder.decode(value, { stream: true });
        }
      }
    } catch (err: any) {
      if (err?.name !== 'AbortError') containerLogs[name] += `[ERROR]: ${err?.message || err}\n`;
    } finally {
      if (logController === ctrl && logStacking === name) logStacking = '';
    }
  }

  export function stopLogs() {
    logController?.abort();
    logController = null;
    logStacking = '';
  }

  export function resetLogs() {
    stopLogs();
    logsSel = {};
    logsMenuOpen = false;
  }

  export function followLogsIfActive(name: string) {
    if (open && tab === 'logs' && !logsWaitingForContainers && logStacking !== name) streamLogs(name);
  }

  async function showTab(name: string, nextTab: 'output' | 'logs' | 'shell') {
    tab = nextTab;
    open = true;
    try {
      localStorage.setItem('fjord.drawerTab', nextTab);
    } catch {}
    if (nextTab === 'logs') {
      if (!logsWaitingForContainers && logStacking !== name) streamLogs(name);
    } else {
      stopLogs();
      if (nextTab === 'shell') {
        await tick();
        shellRef?.focus();
      }
    }
  }

  function onHorizontalSashKeydown(e: KeyboardEvent) {
    if (e.key === 'ArrowUp') setDrawer(drawerHeight + 16);
    else if (e.key === 'ArrowDown') setDrawer(drawerHeight - 16);
    else if (e.key === 'Enter') setDrawer(264);
  }

  onMount(() => {
    if (open && tab === 'logs' && !logsWaitingForContainers) streamLogs(stack.name);
  });

  onDestroy(() => {
    dragCleanup?.();
    stopLogs();
  });
</script>

<!-- Terminal drawer -->
{#if open}
  {#if !maximized && dock === 'bottom'}
    <div
      role="slider"
      aria-orientation="horizontal"
      aria-label="Output height"
      aria-valuenow={drawerHeight}
      aria-valuemin={136}
      aria-valuemax={680}
      tabindex="0"
      class="group relative h-px shrink-0 my-2 bg-fjord-border cursor-row-resize focus:outline-none focus:bg-fjord-accent"
      use:resizer={{ axis: 'y', onMove: (d) => setDrawer(drawerHeight - d) }}
      on:dblclick={() => setDrawer(264)}
      on:keydown={onHorizontalSashKeydown}
      title="Drag to resize · double-click to reset"
    >
      <div class="absolute inset-x-0 -top-1.5 -bottom-1.5 group-hover:bg-fjord-accent/60 transition-colors"></div>
    </div>
  {:else if !maximized && (dock === 'right' || dock === 'left')}
    <!-- Mobile fallback sash when lg:flex-row collapses to flex-col -->
    <div
      role="slider"
      aria-orientation="horizontal"
      aria-label="Output height"
      aria-valuenow={drawerHeight}
      aria-valuemin={136}
      aria-valuemax={680}
      tabindex="0"
      class="lg:hidden group relative h-px shrink-0 my-2 bg-fjord-border cursor-row-resize focus:outline-none focus:bg-fjord-accent"
      use:resizer={{ axis: 'y', onMove: (d) => setDrawer(drawerHeight - d) }}
      on:dblclick={() => setDrawer(264)}
      on:keydown={onHorizontalSashKeydown}
      title="Drag to resize · double-click to reset"
    >
      <div class="absolute inset-x-0 -top-1.5 -bottom-1.5 group-hover:bg-fjord-accent/60 transition-colors"></div>
    </div>
    <!-- Desktop vertical sash between editor and side-docked panel -->
    <div
      role="slider"
      aria-orientation="vertical"
      aria-label="Panel width"
      aria-valuenow={drawerWidth}
      aria-valuemin={320}
      aria-valuemax={960}
      tabindex="0"
      class="hidden lg:block group relative w-px shrink-0 mx-3 bg-fjord-border cursor-col-resize focus:outline-none focus:bg-fjord-accent"
      use:resizer={{ axis: 'x', onMove: (d) => setDrawerWidth(dock === 'left' ? drawerWidth + d : drawerWidth - d) }}
      on:dblclick={() => setDrawerWidth(540)}
      on:keydown={(e) => {
        const sign = dock === 'left' ? 1 : -1;
        if (e.key === 'ArrowRight') setDrawerWidth(drawerWidth + 16 * sign);
        else if (e.key === 'ArrowLeft') setDrawerWidth(drawerWidth - 16 * sign);
        else if (e.key === 'Enter') setDrawerWidth(540);
      }}
      title="Drag to resize · double-click to reset"
    >
      <div class="absolute inset-y-0 -left-1.5 -right-1.5 group-hover:bg-fjord-accent/60 transition-colors"></div>
    </div>
  {/if}

  <div
    data-panel-dock={maximized ? 'full' : dock}
    style="--drawer-w:{drawerWidth}px; --drawer-h:{drawerHeight}px"
    class="@container {maximized
      ? 'flex-1 min-h-0 pt-2'
      : dock === 'right' || dock === 'left'
        ? 'shrink-0 h-[var(--drawer-h)] lg:h-full lg:w-[min(65%,var(--drawer-w))]'
        : 'shrink-0 h-[var(--drawer-h)]'} flex flex-col min-h-0"
  >
    <!-- Draggable panel header bar (code-server style: drag bar to dock anywhere, double-click to toggle Full, or use dock buttons) -->
    <!-- svelte-ignore a11y-no-static-element-interactions -->
    <div
      data-panel-bar
      on:pointerdown={onHeaderPointerDown}
      on:dblclick={onHeaderDblClick}
      class="flex items-center justify-between gap-1 min-w-0 mb-1 select-none"
    >
      <div class="flex items-center gap-0.5 @md:gap-1 min-w-0 flex-1">
        <span
          data-panel-grip
          title="Drag panel to Bottom, Left, Right, or Full · double-click bar to toggle Full"
          class="hidden lg:inline-flex cursor-grab active:cursor-grabbing text-fjord-fg-faint hover:text-fjord-fg-muted px-0.5 @md:px-1 py-1 rounded shrink-0"
        ><Icon name="grip" size={13} /></span>

        <button
          type="button"
          on:click={() => showTab(stack.name, 'output')}
          class="flex items-center gap-1 @md:gap-1.5 px-1 @md:px-2.5 py-1 rounded-t-md text-xs font-medium whitespace-nowrap shrink-0 transition-colors {tab === 'output'
            ? 'bg-fjord-card text-fjord-fg border-b-2 border-fjord-accent'
            : 'text-fjord-fg-muted hover:text-fjord-fg'}"
        >
          <Icon name="list" size={13} /> Output
          {#if termStatus === 'running'}
            <span class="w-1.5 h-1.5 rounded-full bg-fjord-warning animate-ping"></span>
          {/if}
        </button>

        <button
          type="button"
          on:click={() => showTab(stack.name, 'logs')}
          class="px-1 @md:px-2.5 py-1 rounded-t-md text-xs font-medium whitespace-nowrap shrink-0 transition-colors flex items-center gap-1 @md:gap-1.5 {tab === 'logs'
            ? 'bg-fjord-card text-fjord-fg border-b-2 border-fjord-accent'
            : 'text-fjord-fg-muted hover:text-fjord-fg'}"
        >
          <Icon name="logs" size={13} /> Logs
          {#if logStacking === stack.name}
            <span class="w-1.5 h-1.5 rounded-full bg-fjord-warning animate-pulse"></span>
          {/if}
        </button>

        <button
          type="button"
          on:click={() => showTab(stack.name, 'shell')}
          class="flex items-center gap-1 @md:gap-1.5 px-1 @md:px-2.5 py-1 rounded-t-md text-xs font-medium whitespace-nowrap shrink-0 transition-colors {tab === 'shell'
            ? 'bg-fjord-card text-fjord-fg border-b-2 border-fjord-accent'
            : 'text-fjord-fg-muted hover:text-fjord-fg'}"
        >
          <Icon name="terminal" size={13} /> Shell
          {#if activeShellCount > 0}
            <span
              title="{activeShellCount} active persistent shell{activeShellCount === 1 ? '' : 's'}"
              class="inline-flex items-center gap-0.5 @md:gap-1 px-1 @md:px-1.5 py-0.25 rounded-full text-[10px] font-mono {tab === 'shell'
                ? 'bg-fjord-success/15 text-fjord-success'
                : 'bg-fjord-inset text-fjord-fg-secondary'}"
            >
              <span class="w-1.5 h-1.5 rounded-full bg-fjord-success"></span>{#if activeShellCount > 1}{activeShellCount}{/if}
            </span>
          {/if}
        </button>

        <div
          class="flex-1 self-stretch min-w-1 cursor-grab active:cursor-grabbing"
          title="Drag panel to Bottom, Left, Right, or Full · double-click to toggle Full"
        ></div>
      </div>

      <div class="flex items-center gap-1 shrink-0">
        <!-- Dock position buttons (icon-only on narrow drawers and phones; labeled when room allows) -->
        <div class="inline-flex items-center rounded-md bg-fjord-inset border border-fjord-border p-0.5 text-[11px]" role="group" aria-label="Panel position">
          <button
            type="button"
            data-dock-btn="bottom"
            aria-pressed={!maximized && dock === 'bottom'}
            on:click={() => setDockTarget('bottom')}
            title="Dock panel at bottom"
            class="flex items-center justify-center gap-1 min-w-[28px] min-h-[28px] sm:min-w-0 sm:min-h-0 px-1.5 py-0.5 rounded transition-colors {!maximized && dock === 'bottom'
              ? 'bg-fjord-card text-fjord-fg font-medium shadow-sm'
              : 'text-fjord-fg-muted hover:text-fjord-fg'}"
          ><Icon name="panel-bottom" size={12} /><span class="hidden @2xl:inline">Bottom</span></button>
          <button
            type="button"
            data-dock-btn="left"
            aria-pressed={!maximized && dock === 'left'}
            on:click={() => setDockTarget('left')}
            title="Dock panel on the left"
            class="hidden lg:flex items-center gap-1 px-1 @md:px-1.5 py-0.5 rounded transition-colors {!maximized && dock === 'left'
              ? 'bg-fjord-card text-fjord-fg font-medium shadow-sm'
              : 'text-fjord-fg-muted hover:text-fjord-fg'}"
          ><Icon name="panel-left" size={12} /><span class="hidden @2xl:inline">Left</span></button>
          <button
            type="button"
            data-dock-btn="right"
            aria-pressed={!maximized && dock === 'right'}
            on:click={() => setDockTarget('right')}
            title="Dock panel on the right"
            class="hidden lg:flex items-center gap-1 px-1 @md:px-1.5 py-0.5 rounded transition-colors {!maximized && dock === 'right'
              ? 'bg-fjord-card text-fjord-fg font-medium shadow-sm'
              : 'text-fjord-fg-muted hover:text-fjord-fg'}"
          ><Icon name="panel-right" size={12} /><span class="hidden @2xl:inline">Right</span></button>
          <button
            type="button"
            data-dock-btn="full"
            aria-pressed={maximized}
            on:click={() => setDockTarget('full')}
            title={maximized ? 'Return to split view' : 'Expand panel to full pane'}
            class="flex items-center justify-center gap-1 min-w-[28px] min-h-[28px] sm:min-w-0 sm:min-h-0 px-1.5 py-0.5 rounded transition-colors {maximized
              ? 'bg-fjord-card text-fjord-fg font-medium shadow-sm'
              : 'text-fjord-fg-muted hover:text-fjord-fg'}"
          ><Icon name={maximized ? 'minimize' : 'maximize'} size={12} /><span class="hidden @2xl:inline">Full</span></button>
        </div>

        <button
          type="button"
          on:click={() => {
            stopLogs();
            setDrawerOpen(false);
          }}
          class="flex items-center gap-0.5 @md:gap-1 px-1 @md:px-2 py-0.5 rounded text-xs font-medium whitespace-nowrap text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border/50 transition-colors"
        ><Icon name="chevron-down" size={12} /> Hide</button>
      </div>
    </div>

    {#if shellContainers.length > 1 && (tab === 'logs' || tab === 'shell')}
      <div class="flex items-center gap-2 mb-1">
        {#if tab === 'logs'}
          <div class="relative">
            <button
              type="button"
              on:click={() => (logsMenuOpen = !logsMenuOpen)}
              title="Choose which services' logs to show"
              class="bg-fjord-bg border border-fjord-border rounded px-2 py-0.5 text-[11px] font-mono focus:outline-none {logsAll
                ? 'text-fjord-fg-secondary'
                : 'text-fjord-accent border-fjord-accent/50'}"
            >
              <span class="flex items-center gap-1">
                {logsAll ? 'Services' : `${logsSelected.length}/${shellContainers.length} services`}
                <Icon name="chevron-down" size={11} />
              </span>
            </button>
            {#if logsMenuOpen}
              <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
              <div class="fixed inset-0 z-20" on:click={() => (logsMenuOpen = false)}></div>
              <div class="absolute z-30 top-full left-0 mt-1 bg-fjord-card border border-fjord-border rounded-lg shadow-2xl p-2 min-w-48">
                <div class="flex items-center gap-3 px-1.5 pb-1.5 mb-1 border-b border-fjord-border text-xs">
                  <button type="button" on:click={() => setLogs(() => true)} disabled={logsAll} class="text-fjord-accent hover:underline disabled:text-fjord-fg-faint disabled:no-underline">All</button>
                  <button type="button" on:click={() => setLogs(() => false)} disabled={logsSelected.length === 0} class="text-fjord-accent hover:underline disabled:text-fjord-fg-faint disabled:no-underline">None</button>
                </div>
                {#each shellContainers as c}
                  <label class="group flex items-center gap-2 px-1.5 py-1 rounded text-xs text-fjord-fg-secondary cursor-pointer hover:bg-fjord-border/50 hover:text-fjord-fg select-none">
                    <input
                      type="checkbox"
                      checked={logsSel[c.name] !== false}
                      on:change={(e) => {
                        logsSel[c.name] = e.currentTarget.checked;
                        logsSel = logsSel;
                        streamLogs(stack.name);
                      }}
                      class="accent-fjord-accent"
                    />
                    <span class="font-mono flex-1">{serviceLabel(stack.name, c.name)}</span>
                    <button
                      type="button"
                      on:click|preventDefault|stopPropagation={() => setLogs((n) => n === c.name)}
                      title="Show only {serviceLabel(stack.name, c.name)}"
                      class="opacity-0 group-hover:opacity-100 focus:opacity-100 text-[11px] text-fjord-accent hover:underline">only</button
                    >
                  </label>
                {/each}
              </div>
            {/if}
          </div>
        {:else if tab === 'shell'}
          <select
            value={shellContainer}
            on:change={(e) => (shellPick = e.currentTarget.value)}
            title="Service to open a shell in"
            class="bg-fjord-bg border border-fjord-border rounded px-2 py-0.5 text-[11px] text-fjord-fg-secondary font-mono focus:outline-none focus:border-fjord-accent"
          >
            {#each shellContainers as c}
              <option value={c.name}>{serviceLabel(stack.name, c.name)}</option>
            {/each}
          </select>
        {/if}
      </div>
    {/if}

    {#if tab === 'logs'}
      {#if logsWaitingForContainers}
        <div
          class="flex-1 flex items-center justify-center gap-2 text-sm text-fjord-fg-dim bg-fjord-card border border-fjord-border rounded-xl"
        >
          <span>Waiting for containers to start.</span>
          <button
            type="button"
            on:click={() => showTab(stack.name, 'output')}
            class="font-medium text-fjord-accent hover:text-fjord-accent-hover transition-colors"
          >View Output</button>
        </div>
      {:else}
        <LogView text={containerLogs[stack.name] || ''} streaming={logStacking === stack.name} />
      {/if}
    {:else if tab === 'shell'}
      {#if shellContainer && shellContainerUp}
        {#key stack.name + '/' + shellContainer}
          <Shell
            bind:this={shellRef}
            stack={stack.name}
            container={shellContainer}
            on:count={(e) => (activeShellCount = e.detail)}
          />
        {/key}
      {:else}
        <div
          class="flex-1 flex items-center justify-center text-sm text-fjord-fg-dim bg-fjord-card border border-fjord-border rounded-xl"
        >
          Start the {stack.state?.persistent_jail ? (hostOS === 'freebsd' ? 'jail' : 'container') : 'stack'} to open a shell.
        </div>
      {/if}
    {:else}
      {#key stack.name}
        <Terminal bind:logs={outputLogs} status={termStatus} {statusMessage} />
      {/key}
    {/if}
  </div>
{:else}
  <div class="shrink-0 mt-3 flex items-center gap-2">
    <button
      type="button"
      on:click={() => setDrawerOpen(true)}
      class="flex items-center gap-2 px-4 py-2 border border-fjord-border rounded-lg text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg hover:border-fjord-accent/40 transition-colors"
    >
      <Icon name="chevron-up" size={12} /> Panel
      {#if termStatus === 'running'}
        <span class="w-1.5 h-1.5 rounded-full bg-fjord-warning animate-ping"></span>
      {:else if activeShellCount > 0}
        <span class="inline-flex items-center gap-1 text-fjord-success">
          · <span class="w-1.5 h-1.5 rounded-full bg-fjord-success"></span>
          {activeShellCount} shell{activeShellCount === 1 ? '' : 's'}
        </span>
      {:else if outputLogs}
        <span class="text-fjord-fg-dim">· last output</span>
      {/if}
    </button>
    {#if shellContainerUp}
      <button
        type="button"
        on:click={focusShell}
        class="flex items-center gap-1.5 px-3 py-2 border border-fjord-border rounded-lg text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent/40 transition-colors"
      ><Icon name="terminal" size={12} /> Shell</button>
    {/if}
  </div>
{/if}
