<script lang="ts">
  import { createEventDispatcher, onMount } from 'svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import { fitMenu } from './fitMenu';
  import type { BannerTone, QueueEntry } from './bannerQueue';

  export let tone: BannerTone = 'info';
  export let icon = 'alert';
  export let busy = false;
  export let title = '';
  export let detail = '';
  export let meta = '';
  export let progress: number | null | undefined = undefined;
  export let detailsLabel = '';
  export let detailsOpen = false;
  export let queue: QueueEntry[] = [];
  export let activeId = '';
  export let hasOverflow = false;
  export let overflowOpen = false;
  export let role: 'status' | 'alert' = 'status';
  export let compact = false;

  const dispatch = createEventDispatcher<{
    toggleDetails: void;
    selectQueue: string;
    toggleOverflow: void;
  }>();

  let queueOpen = false;
  let rootEl: HTMLElement;

  $: extraCount = queue.length > 1 ? queue.length - 1 : 0;
  $: if (extraCount === 0) queueOpen = false;

  function toneShell(t: BannerTone): string {
    switch (t) {
      case 'danger':
        return 'bg-fjord-danger/10 border-fjord-danger/40 text-fjord-fg';
      case 'warning':
        return 'bg-fjord-warning/10 border-fjord-warning/40 text-fjord-fg';
      case 'success':
        return 'bg-fjord-success/10 border-fjord-success/40 text-fjord-fg';
      case 'neutral':
        return 'bg-fjord-card border-fjord-border text-fjord-fg';
      default:
        return 'bg-fjord-accent/10 border-fjord-accent/35 text-fjord-fg';
    }
  }

  function toneIcon(t: BannerTone): string {
    switch (t) {
      case 'danger':
        return 'text-fjord-danger';
      case 'warning':
        return 'text-fjord-warning';
      case 'success':
        return 'text-fjord-success';
      case 'neutral':
        return 'text-fjord-fg-muted';
      default:
        return 'text-fjord-accent';
    }
  }

  function toneDot(t: BannerTone): string {
    switch (t) {
      case 'danger':
        return 'bg-fjord-danger';
      case 'warning':
        return 'bg-fjord-warning';
      case 'success':
        return 'bg-fjord-success';
      case 'neutral':
        return 'bg-fjord-fg-dim';
      default:
        return 'bg-fjord-accent';
    }
  }

  function toneBar(t: BannerTone): string {
    switch (t) {
      case 'danger':
        return 'bg-fjord-danger';
      case 'warning':
        return 'bg-fjord-warning';
      case 'success':
        return 'bg-fjord-success';
      default:
        return 'bg-fjord-accent';
    }
  }

  function onDocClick(e: MouseEvent) {
    if (!rootEl || rootEl.contains(e.target as Node)) return;
    queueOpen = false;
    if (overflowOpen) dispatch('toggleOverflow');
  }

  function onDocKey(e: KeyboardEvent) {
    if (e.key !== 'Escape') return;
    queueOpen = false;
    if (overflowOpen) dispatch('toggleOverflow');
  }

  onMount(() => {
    document.addEventListener('click', onDocClick);
    document.addEventListener('keydown', onDocKey);
    return () => {
      document.removeEventListener('click', onDocClick);
      document.removeEventListener('keydown', onDocKey);
    };
  });
</script>

<div
  bind:this={rootEl}
  {role}
  class="rounded-lg border {compact ? 'px-3.5 py-2.5 text-xs' : 'px-4 py-2.5 text-sm'} {toneShell(tone)}"
  {...$$restProps}
>
  <div class="flex items-start gap-2.5 flex-wrap">
    <span class="mt-0.5 shrink-0 {toneIcon(tone)}">
      {#if busy}
        <Spinner size={14} />
      {:else}
        <Icon name={icon} size={15} />
      {/if}
    </span>

    <div class="min-w-[min(calc(100%-2rem),13rem)] flex-1">
      {#if $$slots.body}
        <slot name="body" />
      {:else}
        <div class="flex items-center gap-2 flex-wrap">
          <span class="font-semibold text-fjord-fg">{title}</span>
          {#if meta}
            <span class="font-mono text-[11px] text-fjord-fg-muted tabular-nums">{meta}</span>
          {/if}
        </div>
        {#if detail}
          <div class="text-fjord-fg-secondary mt-0.5 max-w-prose break-words {compact ? 'text-xs' : 'text-xs'}">{detail}</div>
        {/if}
      {/if}
    </div>

    <div class="flex items-center gap-1.5 min-w-0 max-w-full flex-wrap">
      <slot name="actions" />

      {#if detailsLabel}
        <button
          type="button"
          aria-expanded={detailsOpen}
          on:click={() => dispatch('toggleDetails')}
          class="inline-flex items-center gap-1 px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border bg-fjord-card/70 hover:bg-fjord-border/40 transition-colors"
        >
          <span>{detailsLabel}</span>
          <Icon name={detailsOpen ? 'chevron-up' : 'chevron-down'} size={12} />
        </button>
      {/if}

      {#if hasOverflow}
        <div class="relative">
          <button
            type="button"
            aria-label="More options"
            aria-expanded={overflowOpen}
            on:click|stopPropagation={() => {
              queueOpen = false;
              dispatch('toggleOverflow');
            }}
            class="p-1.5 rounded-md text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border/40 transition-colors"
          >
            <Icon name="menu" size={14} />
          </button>
          {#if overflowOpen}
            <div
              use:fitMenu
              class="absolute right-0 top-full mt-1.5 w-60 rounded-lg border border-fjord-border bg-fjord-card shadow-xl p-1 z-40"
            >
              <slot name="overflow" />
            </div>
          {/if}
        </div>
      {/if}

      {#if extraCount > 0}
        <div class="relative">
          <button
            type="button"
            aria-expanded={queueOpen}
            data-banner-more
            on:click|stopPropagation={() => {
              if (overflowOpen) dispatch('toggleOverflow');
              queueOpen = !queueOpen;
            }}
            class="inline-flex items-center gap-1 px-2 py-1 rounded-md text-xs font-medium text-fjord-fg bg-fjord-card border border-fjord-border hover:bg-fjord-border/40 transition-colors"
          >
            <span class="tabular-nums">+{extraCount} more</span>
            <Icon name={queueOpen ? 'chevron-up' : 'chevron-down'} size={11} />
          </button>
          {#if queueOpen}
            <div
              use:fitMenu
              class="absolute right-0 top-full mt-1.5 w-72 rounded-lg border border-fjord-border bg-fjord-card shadow-xl p-1 z-40 space-y-0.5"
            >
              {#each queue as q (q.id)}
                <button
                  type="button"
                  on:click={() => {
                    queueOpen = false;
                    dispatch('selectQueue', q.id);
                  }}
                  class="w-full text-left flex items-start gap-2 px-2.5 py-1.5 rounded-md text-xs transition-colors {q.id === activeId
                    ? 'bg-fjord-accent/15 text-fjord-fg'
                    : 'text-fjord-fg-body hover:bg-fjord-border/40'}"
                >
                  <span class="mt-1.5 w-2 h-2 rounded-full shrink-0 {toneDot(q.tone)}"></span>
                  <span class="min-w-0 flex-1">
                    <span class="block font-medium truncate">{q.title}</span>
                    {#if q.subtitle}
                      <span class="block text-[11px] text-fjord-fg-muted truncate">{q.subtitle}</span>
                    {/if}
                  </span>
                </button>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    </div>
  </div>

  {#if progress !== undefined}
    <div
      class="mt-2 h-1.5 w-full rounded-full bg-fjord-border/70 overflow-hidden"
      role="progressbar"
      aria-label={title}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={progress ?? undefined}
    >
      {#if progress === null}
        <div class="h-full w-1/3 rounded-full bg-fjord-accent animate-pulse"></div>
      {:else}
        <div
          class="h-full rounded-full transition-all duration-300 {toneBar(tone)}"
          style="width: {progress}%"
        ></div>
      {/if}
    </div>
  {/if}

  {#if detailsOpen && $$slots.details}
    <div class="mt-2.5 pt-2 border-t border-fjord-border/60">
      <slot name="details" />
    </div>
  {/if}
</div>
