<script lang="ts">
  import { createEventDispatcher, onDestroy, onMount } from 'svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import { toast } from './toast';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';

  export let start = '/containers';
  export let disallowRoot = false;
  const dispatch = createEventDispatcher<{ select: string; close: void }>();

  let path = start;
  let parent = '';
  let entries: { name: string; isDir: boolean }[] = [];
  let loading = true;
  let error = '';
  let newFolder = '';
  let missingRequested = '';
  let creating = false;

  function cleanTail(raw: string): string {
    return raw.trim().replace(/^\/+|\/+$/g, '');
  }

  $: trimmedNew = cleanTail(newFolder);
  $: targetNewPath = trimmedNew ? `${path === '/' ? '' : path.replace(/\/$/, '')}/${trimmedNew}` : '';
  $: existingMatch = Boolean(
    trimmedNew && !trimmedNew.includes('/') && entries.some((e) => e.name === trimmedNew),
  );
  $: breadcrumbs = (() => {
    const parts = path.split('/').filter(Boolean);
    const out: { label: string; target: string }[] = [{ label: '/', target: '/' }];
    let cur = '';
    for (const p of parts) {
      cur += `/${p}`;
      out.push({ label: p, target: cur });
    }
    return out;
  })();
  $: rootBlocked = disallowRoot && !trimmedNew && path === '/';

  async function load(p: string, clearNew = false) {
    loading = true;
    error = '';
    if (clearNew) {
      newFolder = '';
      missingRequested = '';
    }
    try {
      const res = await fetch(`/api/browse?path=${encodeURIComponent(p)}`);
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      const d = await res.json();
      path = d.path;
      parent = d.parent;
      entries = d.entries;
      // If the server climbed to an existing ancestor (the requested dir doesn't
      // exist yet), pre-fill the missing tail so one click creates + selects it.
      if (d.requested && d.requested !== d.path) {
        missingRequested = d.requested;
        newFolder = d.requested.slice(d.path.replace(/\/$/, '').length).replace(/^\/+/, '');
      } else {
        missingRequested = '';
      }
    } catch (e: any) {
      error = e.message;
      entries = [];
    } finally {
      loading = false;
    }
  }

  let prevFocus: HTMLElement | null = null;

  function onKeydown(e: KeyboardEvent) {
    if (e.key !== 'Escape' || e.defaultPrevented || creating) return;
    e.preventDefault();
    e.stopPropagation();
    dispatch('close');
  }

  onMount(() => {
    if (typeof document !== 'undefined') {
      prevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
    load(start);
  });

  onDestroy(() => {
    if (prevFocus?.isConnected) prevFocus.focus();
  });

  async function createDir(name: string): Promise<string | null> {
    creating = true;
    try {
      const res = await fetchWithStepUp(
        '/api/browse',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ path, name }),
        },
        'Confirm your password to create this folder.',
      );
      if (!res.ok) {
        const msg = (await res.text()).trim();
        if (isStepUpCancelled(res.status, msg)) return null;
        throw new Error(msg || `HTTP ${res.status}`);
      }
      const d = await res.json();
      return d.path as string;
    } catch (e: any) {
      toast(e.message || 'Could not create folder', { kind: 'error' });
      return null;
    } finally {
      creating = false;
    }
  }

  // "+ New" creates the folder and opens it so you can keep browsing or create subfolders.
  async function makeAndOpenFolder() {
    if (!trimmedNew || creating) return;
    if (existingMatch) {
      await load(targetNewPath, true);
      return;
    }
    const created = await createDir(trimmedNew);
    if (created) {
      newFolder = '';
      missingRequested = '';
      await load(created, true);
    }
  }

  // Primary footer action: if a new folder name is typed in the box, create it
  // (when needed) and select it in one click; otherwise select the current path.
  async function confirmSelection() {
    if (creating || rootBlocked) return;
    if (trimmedNew) {
      if (existingMatch) {
        dispatch('select', targetNewPath);
        return;
      }
      const created = await createDir(trimmedNew);
      if (created) {
        dispatch('select', created);
      }
      return;
    }
    dispatch('select', path);
  }
</script>

<svelte:window on:keydown={onKeydown} />

<!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
<div
  class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-[60] p-4"
  on:click|self={() => !creating && dispatch('close')}
  role="dialog"
  aria-modal="true"
  aria-labelledby="dir-picker-title"
  tabindex="-1"
>
  <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-lg flex flex-col" style="max-height: 80vh">
    <div class="p-4 border-b border-fjord-border space-y-1">
      <h3 id="dir-picker-title" class="text-base font-bold text-fjord-fg">Choose a directory</h3>
      <div class="flex items-center gap-1 flex-wrap text-xs font-mono text-fjord-fg-muted">
        {#each breadcrumbs as b, i (b.target)}
          {#if i > 0}<span class="text-fjord-fg-faint">/</span>{/if}
          <button
            type="button"
            on:click={() => load(b.target, true)}
            class="px-1 py-0.5 rounded hover:bg-fjord-border hover:text-fjord-fg transition-colors {i === breadcrumbs.length - 1 ? 'text-fjord-fg font-semibold' : ''}"
          >{b.label === '/' ? 'root (/)' : b.label}</button>
        {/each}
      </div>
      {#if missingRequested && trimmedNew}
        <p class="text-xs text-fjord-fg-dim">
          <span class="font-mono text-fjord-fg-secondary">{missingRequested}</span> does not exist yet. Click <b>Create &amp; select</b> below or pick another folder.
        </p>
      {/if}
    </div>

    <div class="flex-1 overflow-y-auto min-h-40">
      {#if parent}
        <button
          type="button"
          on:click={() => load(parent, true)}
          class="w-full flex items-center gap-2 px-4 py-2 text-sm text-fjord-fg-secondary hover:bg-fjord-border transition-colors"
        >
          <Icon name="chevron-up" size={14} class="text-fjord-fg-dim" /> <span class="font-mono">..</span>
        </button>
      {/if}
      {#if loading}
        <div class="flex items-center gap-2 px-4 py-3 text-fjord-fg-dim text-sm"><Spinner size={16} /> Loading…</div>
      {:else if error}
        <div class="px-4 py-3 text-xs text-fjord-fg-dim">{error}. You can still create it below and select it.</div>
      {:else if entries.length === 0}
        <div class="px-4 py-3 text-xs text-fjord-fg-faint italic">No sub-directories yet. Create one below or select this folder.</div>
      {:else}
        {#each entries as e}
          <button
            type="button"
            on:click={() => load(`${path.replace(/\/$/, '')}/${e.name}`, true)}
            class="w-full flex items-center gap-2 px-4 py-2 text-sm text-fjord-fg-body hover:bg-fjord-border transition-colors"
          >
            <Icon name="drive" size={14} class="text-fjord-fg-dim shrink-0" /> <span class="truncate">{e.name}</span>
          </button>
        {/each}
      {/if}
    </div>

    <div class="p-3 border-t border-fjord-border flex items-center gap-2">
      <input
        bind:value={newFolder}
        on:input={() => {
          if (missingRequested && targetNewPath !== missingRequested) missingRequested = '';
        }}
        on:keydown={(e) => {
          if (e.key === 'Enter') {
            e.preventDefault();
            makeAndOpenFolder();
          }
        }}
        placeholder="New folder name (e.g. containers or media/movies)"
        class="flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-1.5 text-sm font-mono text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
      />
      <button
        type="button"
        on:click={makeAndOpenFolder}
        disabled={creating || !trimmedNew}
        title={existingMatch ? `Open ${targetNewPath}` : `Create ${targetNewPath} and open it`}
        class="shrink-0 flex items-center gap-1.5 px-3 py-1.5 rounded-md text-sm bg-fjord-border hover:bg-fjord-border/70 text-fjord-fg-body disabled:opacity-50"
      >
        {#if existingMatch}
          Open
        {:else}
          <Icon name="plus" size={13} /> New
        {/if}
      </button>
    </div>

    <div class="p-3 border-t border-fjord-border flex items-center justify-between gap-2 flex-wrap">
      {#if rootBlocked}
        <span class="text-xs text-fjord-fg-dim">Open a folder or type a new folder name above.</span>
      {:else}
        <span></span>
      {/if}
      <div class="flex items-center gap-2 ml-auto">
        <button
          type="button"
          on:click={() => dispatch('close')}
          class="px-4 py-2 rounded-md text-sm font-medium text-fjord-fg-secondary hover:text-fjord-fg hover:bg-fjord-border transition-colors"
        >Cancel</button>
        <button
          type="button"
          disabled={creating || rootBlocked}
          on:click={confirmSelection}
          class="bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-2 px-4 rounded-lg disabled:opacity-45 truncate max-w-xs"
          title={trimmedNew ? (existingMatch ? `Select ${targetNewPath}` : `Create and select ${targetNewPath}`) : `Select ${path}`}
        >
          {#if creating}
            Creating…
          {:else if trimmedNew && !existingMatch}
            Create &amp; select {targetNewPath}
          {:else if trimmedNew && existingMatch}
            Select {targetNewPath}
          {:else}
            Select {path}
          {/if}
        </button>
      </div>
    </div>
  </div>
</div>
