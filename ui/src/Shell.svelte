<script lang="ts">
  import { checkSession, fetchWithStepUp, requestStepUp, STEP_UP_CANCELLED, stepUpStatus } from './auth';
  import Icon from './Icon.svelte';
  import InstallCheckButton from './InstallCheckButton.svelte';
  import { toast } from './toast';
  import { createEventDispatcher, onMount, onDestroy, tick } from 'svelte';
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
    name?: string;
    container: string;
    attached: number;
  };

  const dispatch = createEventDispatcher<{ count: number }>();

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
  let currentName = '';
  let editingId = '';
  let draftName = '';
  let renameInputEl: HTMLInputElement | null = null;
  let cancellingRename = false;
  // Suppress synthetic xterm.js query responses (DSR `\x1b[row;colR`, DA, OSC)
  // generated while parsing replayed scrollback so they never leak into stdin.
  let expectReplay = false;
  let replayClearTimer: ReturnType<typeof setTimeout> | null = null;
  let replaying = 0;

  $: storageKey = `fjord.shellId.${stack}/${container}`;
  $: dispatch('count', shells.length);

  export async function focus() {
    await tick();
    try {
      fit?.fit();
      sendResize();
    } catch {}
    term?.focus();
  }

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
        const cur = shells.find((s) => s.id === currentId);
        if (cur) currentName = cur.name || '';
        return shells;
      }
    } catch {}
    return shells;
  }

  function tabLabel(s: { num: number; name?: string }): string {
    return s.name?.trim() ? s.name.trim() : String(s.num);
  }

  async function startRename(s: { id: string; num: number; name?: string }) {
    if (!s.id) return;
    cancellingRename = false;
    editingId = s.id;
    draftName = s.name || '';
    await tick();
    renameInputEl?.focus();
    renameInputEl?.select();
  }

  function startRenameCurrent() {
    if (!currentId) return;
    const cur = shells.find((s) => s.id === currentId) ?? { id: currentId, num: currentNum, name: currentName };
    startRename(cur);
  }

  function cancelRename() {
    cancellingRename = true;
    editingId = '';
    draftName = '';
    tick().then(() => term?.focus());
  }

  const MIN_FONT_SIZE = 11;
  const MAX_FONT_SIZE = 20;
  const DEFAULT_FONT_SIZE = 13;
  const FONT_SIZE_KEY = 'fjord.shellFontSize';
  let fontSize = loadFontSize();

  function loadFontSize(): number {
    try {
      const n = Number(localStorage.getItem(FONT_SIZE_KEY));
      if (Number.isFinite(n) && n >= MIN_FONT_SIZE && n <= MAX_FONT_SIZE) return Math.round(n);
    } catch {}
    return DEFAULT_FONT_SIZE;
  }

  function setFontSize(next: number) {
    const clamped = Math.min(MAX_FONT_SIZE, Math.max(MIN_FONT_SIZE, Math.round(next)));
    if (clamped === fontSize && term?.options.fontSize === clamped) return;
    fontSize = clamped;
    try {
      localStorage.setItem(FONT_SIZE_KEY, String(clamped));
    } catch {}
    if (term) {
      term.options.fontSize = clamped;
      try {
        fit?.fit();
        sendResize();
      } catch {}
    }
  }

  function handleZoomKey(e: KeyboardEvent): boolean {
    if (e.type !== 'keydown' || !(e.ctrlKey || e.metaKey) || e.altKey) return false;
    if (e.key === '+' || e.key === '=') {
      e.preventDefault();
      setFontSize(fontSize + 1);
      return true;
    }
    if (e.key === '-' || e.key === '_') {
      e.preventDefault();
      setFontSize(fontSize - 1);
      return true;
    }
    if (e.key === '0') {
      e.preventDefault();
      setFontSize(DEFAULT_FONT_SIZE);
      return true;
    }
    return false;
  }

  async function commitRename() {
    if (cancellingRename) {
      cancellingRename = false;
      return;
    }
    const id = editingId;
    if (!id) return;
    const nextName = draftName.trim();
    const prevName = currentName;
    const prevShells = shells;
    editingId = '';
    draftName = '';
    if (id === currentId) currentName = nextName;
    shells = shells.map((s) => (s.id === id ? { ...s, name: nextName || undefined } : s));
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(stack)}/shells/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: nextName }),
      });
      if (!r.ok) {
        if (id === currentId) currentName = prevName;
        shells = prevShells;
        const msg = (await r.text().catch(() => '')).trim();
        toast(msg ? `Could not rename shell: ${msg}` : 'Could not rename shell', { kind: 'error' });
        return;
      }
      await refreshShells();
    } catch (err) {
      if (id === currentId) currentName = prevName;
      shells = prevShells;
      const msg = err instanceof Error ? err.message : String(err);
      toast(msg ? `Could not rename shell: ${msg}` : 'Could not rename shell', { kind: 'error' });
    } finally {
      term?.focus();
    }
  }

  function retry() {
    staleDetail = '';
    attempts = 0;
    state = 'connecting';
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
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
    if (!id || (id === currentId && state === 'connected')) {
      term?.focus();
      return;
    }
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
    try {
      const r = await fetchWithStepUp(
        `/api/stacks/${encodeURIComponent(stack)}/shells/${encodeURIComponent(id)}`,
        { method: 'DELETE' },
        'Confirm your password to close this shell.',
      );
      if (!r.ok && r.status !== 404) {
        const msg = (await r.text().catch(() => '')).trim();
        if (msg && msg !== STEP_UP_CANCELLED) {
          toast(msg, { kind: 'error' });
        }
        return;
      }
    } catch {
      toast('Could not close shell', { kind: 'error' });
      return;
    }
    if (destroyed || currentId !== id) return;
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    const prev = ws;
    ws = null;
    prev?.close();
    try {
      await fetchWithStepUp(
        `/api/stacks/${encodeURIComponent(stack)}/shells/${encodeURIComponent(id)}`,
        { method: 'DELETE' },
        'Confirm your password to close this shell.',
      );
    } catch (e) {
      if (e instanceof Error && e.message === STEP_UP_CANCELLED) return;
      toast('Could not close shell', { kind: 'error' });
    }
    if (destroyed || currentId !== id) return;
    const rem = (await refreshShells()).filter((s) => s.id !== id);
    if (destroyed || currentId !== id) return;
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
    if (ws?.readyState === WebSocket.OPEN && term && term.cols > 0 && term.rows > 0) {
      ws.send('1' + JSON.stringify({ Cols: term.cols, Rows: term.rows }));
    }
  }

  let destroyed = false;
  let attempts = 0;
  let lastAutoRespawnAt = 0;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  let connectSeq = 0;
  const MAX_ATTEMPTS = 8;

  async function connect(opts: { id?: string; forceNew?: boolean; name?: string } = {}) {
    const seq = ++connectSeq;
    const status = await stepUpStatus();
    if (destroyed || seq !== connectSeq) return;
    if (status === 'signed-out') {
      state = 'closed';
      return;
    }
    if (status === 'error') {
      if (attempts < MAX_ATTEMPTS) {
        attempts++;
        state = 'connecting';
        reconnectTimer = setTimeout(() => connect(opts), Math.min(500 * attempts, 3000));
      } else {
        state = 'closed';
        term?.write('\r\n\x1b[90m[disconnected - click Reconnect to reattach]\x1b[0m\r\n');
      }
      return;
    }
    if (status === 'inactive') {
      const confirmed = await requestStepUp('Confirm your password to open a shell.');
      if (destroyed || seq !== connectSeq) return;
      if (!confirmed) {
        state = 'closed';
        term?.write('\r\n\x1b[90m[password confirmation cancelled - click Reconnect to try again]\x1b[0m\r\n');
        return;
      }
    }
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    const q = new URLSearchParams({ container, persist: '1' });
    if (opts.forceNew) {
      q.set('new', '1');
      if (opts.name?.trim()) q.set('name', opts.name.trim());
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
            currentName = meta.name || '';
            saveCurrentId(meta.id);
            if (replayClearTimer) {
              clearTimeout(replayClearTimer);
              replayClearTimer = null;
            }
            expectReplay = !!meta.reattached;
            if (meta.reattached) {
              term?.reset();
              replayClearTimer = setTimeout(() => {
                expectReplay = false;
                replayClearTimer = null;
              }, 250);
            }
            sendResize();
            refreshShells();
            return;
          }
        } catch {}
      }
      if (typeof e.data !== 'string') attempts = 0;
      const isReplayChunk = expectReplay && typeof e.data !== 'string';
      if (isReplayChunk) {
        if (replayClearTimer) clearTimeout(replayClearTimer);
        replayClearTimer = setTimeout(() => {
          expectReplay = false;
          replayClearTimer = null;
        }, 80);
      }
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
        const endedName = (shells.find((s) => s.id === endedId)?.name || currentName || '').trim();
        const rem = (await refreshShells()).filter((s) => s.id !== endedId);
        if (destroyed || ws !== sock) return;
        if (rem.length > 0) {
          saveCurrentId(rem[0].id);
          term?.reset();
          connect({ id: rem[0].id });
          return;
        }
        saveCurrentId('');
        if (e.code === 4003 && Date.now() - lastAutoRespawnAt > 1500) {
          lastAutoRespawnAt = Date.now();
          attempts = 0;
          state = 'connecting';
          term?.write('\r\n\x1b[90m[restarting shell…]\x1b[0m\r\n');
          connect({ forceNew: true, name: endedName || undefined });
          return;
        }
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
      fontSize,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      cursorBlink: true,
      scrollback: 5000,
      theme: xtermTheme(el.parentElement!),
    });
    term.attachCustomKeyEventHandler((e) => !handleZoomKey(e));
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
      } else if (state === 'exited' && (d === '\r' || d === '\n')) {
        openNewShell();
      } else if (state === 'closed' && currentId && (d === '\r' || d === '\n')) {
        retry();
      }
    });
    ro = new ResizeObserver(() => {
      if (!el || el.clientWidth === 0 || el.clientHeight === 0) return;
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
    if (replayClearTimer) clearTimeout(replayClearTimer);
    ro?.disconnect();
    const sock = ws;
    ws = null;
    sock?.close();
    term?.dispose();
  });
</script>

<!-- svelte-ignore a11y-no-static-element-interactions -->
<div
  class="flex-1 flex flex-col min-h-0 bg-fjord-card border border-fjord-border rounded-xl overflow-hidden"
  on:keydown={(e) => {
    if (!e.defaultPrevented) handleZoomKey(e);
  }}
>
  <div class="flex flex-wrap items-center gap-2 px-3 py-1.5 border-b border-fjord-border text-[11px] text-fjord-fg-dim">
    <span class="font-mono text-fjord-fg-muted truncate min-w-0 max-w-[30%]">{container}</span>
    {#if shells.length > 0}
      <div class="flex items-center gap-1 ml-1 min-w-0">
        {#each shells as s (s.id)}
          {#if editingId === s.id}
            <input
              bind:this={renameInputEl}
              data-shell-name-input
              type="text"
              maxlength="32"
              bind:value={draftName}
              placeholder={String(s.num)}
              on:blur={commitRename}
              on:keydown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault();
                  commitRename();
                } else if (e.key === 'Escape') {
                  e.preventDefault();
                  cancelRename();
                }
              }}
              class="w-24 px-1.5 py-0.5 rounded bg-fjord-inset border border-fjord-accent text-[11px] font-mono text-fjord-fg focus:outline-none"
            />
          {:else}
            <button
              type="button"
              data-shell-tab={s.num}
              on:click={() => switchShell(s.id)}
              on:dblclick|stopPropagation={() => startRename(s)}
              class="px-1.5 py-0.5 rounded font-mono max-w-32 truncate transition-colors {s.id === currentId
                ? 'bg-fjord-accent/20 text-fjord-accent font-semibold'
                : 'bg-fjord-inset text-fjord-fg-muted hover:text-fjord-fg'}"
              title={s.name ? `Shell ${s.num}: ${s.name} (double-click to rename)` : `Shell ${s.num} (double-click to rename)`}
            >{tabLabel(s)}</button>
          {/if}
        {/each}
      </div>
    {:else if state === 'connected'}
      {#if editingId === currentId && currentId}
        <input
          bind:this={renameInputEl}
          data-shell-name-input
          type="text"
          maxlength="32"
          bind:value={draftName}
          placeholder={String(currentNum)}
          on:blur={commitRename}
          on:keydown={(e) => {
            if (e.key === 'Enter') {
              e.preventDefault();
              commitRename();
            } else if (e.key === 'Escape') {
              e.preventDefault();
              cancelRename();
            }
          }}
          class="w-24 px-1.5 py-0.5 rounded bg-fjord-inset border border-fjord-accent text-[11px] font-mono text-fjord-fg focus:outline-none"
        />
      {:else}
        <button
          type="button"
          data-shell-tab={currentNum}
          on:dblclick|stopPropagation={startRenameCurrent}
          title="Double-click to rename shell"
          class="px-1.5 py-0.5 rounded font-mono max-w-32 truncate bg-fjord-accent/20 text-fjord-accent font-semibold"
        >{currentName || currentNum}</button>
      {/if}
    {/if}
    {#if currentId && !editingId && (state === 'connected' || shells.length > 0)}
      <button
        type="button"
        data-rename-shell
        on:click={startRenameCurrent}
        title="Rename active shell (clear to reset to {currentNum})"
        aria-label="Rename shell"
        class="p-1 rounded hover:bg-fjord-border/60 text-fjord-fg-dim hover:text-fjord-fg transition-colors"
      ><Icon name="pencil" size={11} /></button>
    {/if}
    {#if shells.length < 4 && (state === 'connected' || shells.length > 0)}
      <button
        type="button"
        on:click={openNewShell}
        title="Open another shell session (up to 4)"
        aria-label="Open another shell"
        class="px-1.5 py-0.5 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-muted hover:text-fjord-fg font-mono transition-colors"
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
          class="ml-1 px-1.5 py-0.5 rounded hover:bg-fjord-danger/15 text-fjord-fg-muted hover:text-fjord-danger transition-colors"
        >Close shell</button>
      {/if}
    {:else if state === 'connecting'}
      <span>connecting…</span>
    {:else if state === 'exited'}
      <span class="text-fjord-fg-dim">● ended</span>
      <button
        type="button"
        on:click={openNewShell}
        class="ml-1 px-1.5 py-0.5 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg transition-colors"
      >New shell</button>
    {:else if state === 'error'}
      <span class="text-fjord-danger">● connection error</span>
      <button
        type="button"
        on:click={retry}
        class="ml-1 px-1.5 py-0.5 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg transition-colors"
      >Reconnect</button>
    {:else if state === 'stale'}
      <span class="text-fjord-warning">● podman's service needs a restart</span>
    {:else}
      <span class="text-fjord-fg-dim">● closed</span>
      <button
        type="button"
        on:click={retry}
        class="ml-1 px-1.5 py-0.5 rounded bg-fjord-inset hover:bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg transition-colors"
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
