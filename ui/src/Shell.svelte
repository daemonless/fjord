<script lang="ts">
  import { checkSession } from './auth';
  import InstallCheckButton from './InstallCheckButton.svelte';
  import { onMount, onDestroy } from 'svelte';
  import { onThemeChange } from './theme';
  import { xtermTheme } from './termTheme';
  import { Terminal } from '@xterm/xterm';
  import { FitAddon } from '@xterm/addon-fit';
  import '@xterm/xterm/css/xterm.css';

  export let stack: string;
  export let container: string; // container to exec into

  type ShellTab = {
    id: string;
    num: number;
    container: string;
    attached: number;
  };

  let el: HTMLDivElement;
  let term: Terminal;
  let fit: FitAddon;
  let ws: WebSocket | null = null;
  let ro: ResizeObserver;
  let unwatchTheme: () => void;
  let state: 'connecting' | 'connected' | 'exited' | 'closed' | 'error' | 'stale' = 'connecting';
  // 4002: podman's API service predates podman; the reason is the doctor's
  // detail. The panel offers the restart and tries the shell again after.
  let staleDetail = '';

  let shells: ShellTab[] = [];
  let currentId = '';
  let currentNum = 1;
  // Suppress synthetic xterm.js query responses (DSR `\x1b[row;colR`, DA, OSC)
  // generated while parsing replayed scrollback so they never leak into stdin.
  let expectReplay = false;
  let replaying = 0;

  $: storageKey = `fjord.shellId.${stack}/${container}`;

  function loadSavedId(): string {
    try {
      return localStorage.getItem(storageKey) || '';
    } catch {
      return '';
    }
  }

  function saveCurrentId(id: string) {
    currentId = id;
    try {
      if (id) localStorage.setItem(storageKey, id);
      else localStorage.removeItem(storageKey);
    } catch {}
  }

  async function refreshShells(): Promise<ShellTab[]> {
    try {
      const r = await fetch(
        `/api/stacks/${encodeURIComponent(stack)}/shells?container=${encodeURIComponent(container)}`,
        { cache: 'no-store' },
      );
      if (r.ok) {
        const d = await r.json();
        shells = Array.isArray(d?.shells) ? d.shells : [];
        return shells;
      }
    } catch {}
    return shells;
  }

  function retry() {
    staleDetail = '';
    attempts = 0;
    state = 'connecting';
    term?.reset();
    connect({ id: currentId });
  }

  function openNewShell() {
    staleDetail = '';
    attempts = 0;
    state = 'connecting';
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    const prev = ws;
    ws = null;
    prev?.close();
    term?.reset();
    connect({ forceNew: true });
  }

  function switchShell(id: string) {
    if (!id || (id === currentId && state === 'connected')) return;
    staleDetail = '';
    attempts = 0;
    state = 'connecting';
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    saveCurrentId(id);
    const prev = ws;
    ws = null;
    prev?.close();
    term?.reset();
    connect({ id });
  }

  async function closeCurrentShell() {
    const id = currentId;
    if (!id) return;
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    const prev = ws;
    ws = null;
    prev?.close();
    try {
      await fetch(`/api/stacks/${encodeURIComponent(stack)}/shells/${encodeURIComponent(id)}`, {
        method: 'DELETE',
      });
    } catch {}
    const rem = (await refreshShells()).filter((s) => s.id !== id);
    if (rem.length > 0) {
      saveCurrentId(rem[0].id);
      term?.reset();
      connect({ id: rem[0].id });
    } else {
      saveCurrentId('');
      state = 'exited';
      term?.write('\r\n\x1b[90m[shell closed - press Enter or click New shell to open another]\x1b[0m\r\n');
    }
  }

  function sendResize() {
    if (ws?.readyState === WebSocket.OPEN && term) {
      ws.send('1' + JSON.stringify({ Cols: term.cols, Rows: term.rows }));
    }
  }

  let destroyed = false;
  let attempts = 0;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  const MAX_ATTEMPTS = 8;

  function connect(opts: { id?: string; forceNew?: boolean } = {}) {
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    const q = new URLSearchParams({ container, persist: '1' });
    if (opts.forceNew) {
      q.set('new', '1');
    } else if (opts.id) {
      q.set('id', opts.id);
    }
    const url = `${proto}://${location.host}/api/stacks/${encodeURIComponent(stack)}/exec?${q.toString()}`;
    const sock = new WebSocket(url);
    ws = sock;
    sock.binaryType = 'arraybuffer';
    // A refused upgrade (401: the session ended) looks like any close.
    sock.addEventListener('close', () => checkSession());
    sock.onopen = () => {
      if (ws !== sock) return;
      state = 'connected';
      sendResize();
      term.focus();
    };
    // Flow control: xterm renders far slower than the socket can deliver
    // (a runaway `cat` streams tens of MB/s). Unbounded term.write queuing
    // balloons the tab until the browser kills the WebSocket -- so cap the
    // pending queue and drop overflow with an honest notice.
    let pending = 0;
    let dropped = 0;
    const MAX_PENDING = 2 * 1024 * 1024;
    sock.onmessage = (e) => {
      if (ws !== sock) return;
      if (typeof e.data === 'string' && e.data.startsWith('{')) {
        try {
          const meta = JSON.parse(e.data);
          if (meta?.type === 'session' && meta.id) {
            attempts = 0;
            currentNum = meta.num || 1;
            saveCurrentId(meta.id);
            expectReplay = !!meta.reattached;
            if (meta.reattached) {
              term?.reset();
            }
            sendResize();
            refreshShells();
            return;
          }
        } catch {}
      }
      if (typeof e.data !== 'string') attempts = 0;
      const isReplayChunk = expectReplay && typeof e.data !== 'string';
      expectReplay = false;
      const data = typeof e.data === 'string' ? e.data : new Uint8Array(e.data);
      const size = typeof data === 'string' ? data.length : data.byteLength;
      if (pending > MAX_PENDING) {
        dropped += size;
        return;
      }
      pending += size;
      if (isReplayChunk) replaying++;
      term.write(data, () => {
        if (isReplayChunk) replaying = Math.max(0, replaying - 1);
        pending -= size;
        if (dropped > 0 && pending < 65536) {
          term.write(`\r\n\x1b[33m[fjord: display couldn't keep up -- ${(dropped / 1048576).toFixed(1)} MB of output not rendered]\x1b[0m\r\n`);
          dropped = 0;
        }
      });
    };
    sock.onclose = async (e) => {
      if (destroyed || ws !== sock) return;
      if (e.code === 4001) {
        state = 'closed';
        saveCurrentId('');
        term?.reset();
        term?.write('This image has no shell, so there is nothing to open here.\r\n');
        return;
      }
      if (e.code === 4002) {
        state = 'stale';
        staleDetail = e.reason || '';
        term?.reset();
        return;
      }
      // 4003: shell process exited (^D / exit); 4004: explicitly closed.
      if (e.code === 4003 || e.code === 4004) {
        const endedId = currentId;
        const rem = (await refreshShells()).filter((s) => s.id !== endedId);
        if (destroyed || ws !== sock) return;
        if (rem.length > 0) {
          saveCurrentId(rem[0].id);
          term?.reset();
          connect({ id: rem[0].id });
          return;
        }
        saveCurrentId('');
        state = 'exited';
        const why = e.code === 4004 ? 'shell closed' : 'shell ended';
        term?.write(`\r\n\x1b[90m[${why} - press Enter or click New shell to open another]\x1b[0m\r\n`);
        return;
      }
      // Network or connection drop: reconnect to the same daemon-held shell.
      if (attempts < MAX_ATTEMPTS) {
        attempts++;
        state = 'connecting';
        reconnectTimer = setTimeout(() => connect({ id: currentId }), Math.min(500 * attempts, 3000));
      } else {
        state = 'closed';
        term?.write('\r\n\x1b[90m[disconnected - click Reconnect to reattach]\x1b[0m\r\n');
      }
    };
    sock.onerror = () => {
      if (ws === sock) state = 'error';
    };
  }

  onMount(() => {
    term = new Terminal({
      fontSize: 12,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      cursorBlink: true,
      scrollback: 5000,
      theme: xtermTheme(el.parentElement!),
    });
    unwatchTheme = onThemeChange(() => {
      if (term) term.options.theme = xtermTheme(el.parentElement!);
    });
    fit = new FitAddon();
    term.loadAddon(fit);
    term.open(el);
    try {
      fit.fit();
    } catch {}
    term.onData((d) => {
      if (replaying > 0 && d.startsWith('\x1b')) {
        return;
      }
      if (ws?.readyState === WebSocket.OPEN) {
        ws.send('0' + d);
      } else if ((state === 'exited' || state === 'closed') && (d === '\r' || d === '\n')) {
        openNewShell();
      }
    });
    ro = new ResizeObserver(() => {
      try {
        fit.fit();
        sendResize();
      } catch {}
    });
    ro.observe(el);
    const saved = loadSavedId();
    currentId = saved;
    connect({ id: saved || undefined });
  });

  onDestroy(() => {
    unwatchTheme?.();
    destroyed = true;
    if (reconnectTimer) clearTimeout(reconnectTimer);
    ro?.disconnect();
    const sock = ws;
    ws = null;
    sock?.close();
    term?.dispose();
  });
</script>

<div class="flex-1 flex flex-col min-h-0 bg-fjord-card border border-fjord-border rounded-xl overflow-hidden">
  <div class="flex items-center gap-2 px-3 py-1 border-b border-fjord-border text-[11px] text-fjord-fg-dim">
    <span class="font-mono text-fjord-fg-muted">{container}</span>
    {#if shells.length > 1}
      <div class="flex items-center gap-1 ml-1">
        {#each shells as s (s.id)}
          <button
            type="button"
            on:click={() => switchShell(s.id)}
            class="px-1.5 py-0.25 rounded font-mono transition-colors {s.id === currentId
              ? 'bg-fjord-accent/20 text-fjord-accent font-semibold'
              : 'bg-fjord-inset text-fjord-fg-muted hover:text-fjord-fg'}"
            title="Switch to shell {s.num}"
          >#{s.num}</button>
        {/each}
      </div>
    {/if}
    {#if shells.length < 4 && (state === 'connected' || shells.length > 0)}
      <button
        type="button"
        on:click={openNewShell}
        title="Open another shell"
        aria-label="Open another shell"
        class="px-1.5 py-0.25 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-muted hover:text-fjord-fg font-mono transition-colors"
      >+</button>
    {/if}
    <span class="flex-1"></span>
    {#if state === 'connected'}
      <span class="text-fjord-success">● connected</span>
      {#if currentId}
        <button
          type="button"
          on:click={closeCurrentShell}
          title="End this shell session"
          class="ml-1 px-1.5 py-0.25 rounded hover:bg-fjord-danger/15 text-fjord-fg-muted hover:text-fjord-danger transition-colors"
        >Close shell</button>
      {/if}
    {:else if state === 'connecting'}
      <span>connecting…</span>
    {:else if state === 'exited'}
      <span class="text-fjord-fg-dim">● ended</span>
      <button
        type="button"
        on:click={openNewShell}
        class="ml-1 px-1.5 py-0.25 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg transition-colors"
      >New shell</button>
    {:else if state === 'error'}
      <span class="text-fjord-danger">● connection error</span>
      <button
        type="button"
        on:click={retry}
        class="ml-1 px-1.5 py-0.25 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg transition-colors"
      >Reconnect</button>
    {:else if state === 'stale'}
      <span class="text-fjord-warning">● podman's service needs a restart</span>
    {:else}
      <span class="text-fjord-fg-dim">● closed</span>
      <button
        type="button"
        on:click={retry}
        class="ml-1 px-1.5 py-0.25 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg transition-colors"
      >Reconnect</button>
    {/if}
  </div>
  <!-- Padded around, not on, xterm's parent: fit counts that padding as room
       for rows and the bottom line was cut off. -->
  <div class="flex-1 min-h-0 relative">
    <div bind:this={el} class="absolute inset-1.5"></div>
    {#if state === 'stale'}
      <div class="absolute inset-0 flex items-center justify-center p-6 bg-fjord-card/95">
        <div class="max-w-md flex flex-col gap-3">
          <div class="text-sm font-semibold text-fjord-fg">podman's API service is older than podman</div>
          <p class="text-sm text-fjord-fg-secondary">podman was updated under a service that kept running, and that service cannot open a shell any more. Everything else keeps working. Restarting the service fixes it and leaves the containers alone.</p>
          {#if staleDetail}<p class="text-xs text-fjord-fg-dim font-mono">{staleDetail}</p>{/if}
          <div class="flex items-center gap-3 flex-wrap">
            <InstallCheckButton id="podman-stale" name="podman's API service" label="Restart it" busyLabel="Restarting…" on:installed={retry} />
            <span class="text-xs text-fjord-fg-dim">or, as root: <code class="font-mono">service podman_service restart</code></span>
          </div>
        </div>
      </div>
    {/if}
  </div>
</div>
