<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import { Terminal } from '@xterm/xterm';
  import { FitAddon } from '@xterm/addon-fit';
  import '@xterm/xterm/css/xterm.css';
  import { onThemeChange } from './theme';
  import { xtermTheme } from './termTheme';

  export let logs = '';
  export let status: 'idle' | 'running' | 'error' = 'idle';
  export let statusMessage = '';

  let el: HTMLDivElement;
  let term: Terminal | null = null;
  let fit: FitAddon;
  let written = 0; // how much of `logs` we've already written to the terminal
  let copied = false;
  let copiedTimer: ReturnType<typeof setTimeout> | null = null;
  let ro: ResizeObserver;
  let unwatchTheme: () => void;

  function safeFit() {
    if (!el || el.clientWidth === 0 || el.clientHeight === 0) return;
    try {
      fit?.fit();
    } catch {}
  }

  onMount(() => {
    term = new Terminal({
      convertEol: true, // podman emits bare \n; treat as newline
      fontSize: 12,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      scrollback: 5000,
      disableStdin: true,
      cursorInactiveStyle: 'none',
      theme: xtermTheme(el.parentElement!),
    });
    unwatchTheme = onThemeChange(() => {
      if (term) term.options.theme = xtermTheme(el.parentElement!);
    });
    fit = new FitAddon();
    term.loadAddon(fit);
    term.open(el);
    safeFit();
    if (logs) {
      term.write(logs);
      written = logs.length;
    }
    ro = new ResizeObserver(safeFit);
    ro.observe(el);
  });

  onDestroy(() => {
    if (copiedTimer) clearTimeout(copiedTimer);
    unwatchTheme?.();
    ro?.disconnect();
    term?.dispose();
  });

  // Write only newly-appended output so \r-based progress lines (podman pull)
  // overwrite in place instead of piling up. A shorter `logs` means it was
  // cleared, so reset the emulator.
  // A stack with no output yet binds undefined here. A throw in this block
  // stops the page's whole update: the rest of it keeps the last stack's text.
  $: output = logs ?? '';
  $: if (term) {
    if (output.length < written) {
      term.reset();
      written = 0;
    }
    if (output.length > written) {
      term.write(output.slice(written));
      written = output.length;
    }
  }

  function clearLogs() {
    logs = '';
  }
  async function copyLogs() {
    if (!logs) return;
    // navigator.clipboard only exists in secure contexts (HTTPS/localhost).
    // fjord is usually served over plain http on the LAN, so fall back to the
    // legacy execCommand path via a temporary textarea.
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(logs);
      } else {
        const ta = document.createElement('textarea');
        ta.value = logs;
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.focus();
        ta.select();
        document.execCommand('copy');
        document.body.removeChild(ta);
      }
      copied = true;
      if (copiedTimer) clearTimeout(copiedTimer);
      copiedTimer = setTimeout(() => {
        copied = false;
        copiedTimer = null;
      }, 2000);
    } catch {
      // clipboard blocked entirely -- leave the button state unchanged
    }
  }
</script>

<div class="flex-1 bg-fjord-card border border-fjord-border rounded-xl shadow-xl flex flex-col overflow-hidden">
  <div
    class="bg-fjord-border/50 px-4 py-2.5 flex items-center justify-between border-b border-fjord-border text-xs font-semibold text-fjord-fg-secondary"
  >
    <div class="flex items-center gap-3">
      <span>Output</span>
      {#if status === 'running'}
        <span
          class="flex items-center gap-1.5 text-fjord-warning bg-fjord-warning/10 px-2 py-0.5 rounded text-[10px] font-mono font-normal"
        >
          <span class="w-1.5 h-1.5 rounded-full bg-fjord-warning animate-ping"></span>
          {statusMessage || 'Executing…'}
        </span>
      {:else if status === 'error'}
        <span
          class="text-fjord-danger bg-fjord-danger/10 px-2 py-0.5 rounded text-[10px] font-mono font-normal truncate max-w-[60ch]"
          title={statusMessage || 'Error'}
        >
          {statusMessage || 'Error'}
        </span>
      {:else if logs}
        <span class="text-fjord-success bg-fjord-success/10 px-2 py-0.5 rounded text-[10px] font-mono font-normal">
          Done
        </span>
      {/if}
    </div>
    {#if logs}
      <div class="flex items-center gap-2">
        <button
          on:click={copyLogs}
          class="text-fjord-fg-muted hover:text-fjord-fg transition-colors px-2 py-0.5 rounded bg-fjord-border/40 hover:bg-fjord-border text-[11px] font-normal"
        >
          {copied ? 'Copied' : 'Copy'}
        </button>
        <button
          on:click={clearLogs}
          class="text-fjord-fg-muted hover:text-fjord-fg transition-colors px-2 py-0.5 rounded bg-fjord-border/40 hover:bg-fjord-border text-[11px] font-normal"
        >
          Clear
        </button>
      </div>
    {/if}
  </div>

  <div class="flex-1 bg-fjord-inset relative overflow-hidden">
    <!-- Inset, not padded: xterm's fit counts its parent's padding as room for
         rows, and the last line was cut off at the bottom. -->
    <div bind:this={el} class="absolute inset-2"></div>
    {#if !logs}
      <p class="absolute top-3 left-4 text-fjord-fg-faint text-sm font-mono italic pointer-events-none">
        Waiting for output…
      </p>
    {/if}
  </div>
</div>
