<script lang="ts">
  import { createEventDispatcher } from 'svelte';
  import Icon from './Icon.svelte';

  export let mode: 'jail' | 'compose' = 'jail';
  export let isFreeBSD = false;

  const dispatch = createEventDispatcher<{ change: 'jail' | 'compose' }>();
</script>

<div role="tablist" aria-label="Creation mode" class="grid grid-cols-1 sm:grid-cols-2 gap-3">
  <button
    type="button"
    role="tab"
    aria-selected={mode === 'jail'}
    on:click={() => mode !== 'jail' && dispatch('change', 'jail')}
    class="group flex items-start gap-3 p-3.5 rounded-xl border text-left transition-all cursor-pointer {mode === 'jail'
      ? 'border-fjord-accent bg-fjord-accent/10 ring-1 ring-fjord-accent/30'
      : 'border-fjord-border bg-fjord-card hover:border-fjord-accent/50 hover:bg-fjord-inset/60'}"
  >
    <span
      class="w-9 h-9 rounded-lg flex items-center justify-center shrink-0 transition-colors {mode === 'jail'
        ? 'bg-fjord-accent text-white'
        : 'bg-fjord-inset text-fjord-fg-muted group-hover:text-fjord-fg'}"
    >
      <Icon name="terminal" size={18} />
    </span>
    <span class="min-w-0 flex-1">
      <span class="block text-sm font-semibold {mode === 'jail' ? 'text-fjord-fg' : 'text-fjord-fg-body'}">
        {isFreeBSD ? 'Jail' : 'Container'}
      </span>
      <span class="block text-xs text-fjord-fg-muted mt-0.5">
        Full environment with shell, packages, and services
      </span>
    </span>
  </button>

  <button
    type="button"
    role="tab"
    aria-selected={mode === 'compose'}
    on:click={() => mode !== 'compose' && dispatch('change', 'compose')}
    class="group flex items-start gap-3 p-3.5 rounded-xl border text-left transition-all cursor-pointer {mode === 'compose'
      ? 'border-fjord-accent bg-fjord-accent/10 ring-1 ring-fjord-accent/30'
      : 'border-fjord-border bg-fjord-card hover:border-fjord-accent/50 hover:bg-fjord-inset/60'}"
  >
    <span
      class="w-9 h-9 rounded-lg flex items-center justify-center shrink-0 transition-colors {mode === 'compose'
        ? 'bg-fjord-accent text-white'
        : 'bg-fjord-inset text-fjord-fg-muted group-hover:text-fjord-fg'}"
    >
      <Icon name="stack" size={18} />
    </span>
    <span class="min-w-0 flex-1">
      <span class="block text-sm font-semibold {mode === 'compose' ? 'text-fjord-fg' : 'text-fjord-fg-body'}">
        Compose stack
      </span>
      <span class="block text-xs text-fjord-fg-muted mt-0.5">
        Write compose.yaml and .env yourself
      </span>
    </span>
  </button>
</div>
