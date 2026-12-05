<script lang="ts">
  import { createEventDispatcher, tick } from 'svelte';
  import { matchTimezoneOptions, supportedTimezones } from './timezone';

  export let value = '';
  export let id = '';
  export let placeholder = '';
  export let allowAuto = false;
  export let hostZone = '';
  export let compact = false;
  export let invalid = false;
  export let inputEl: HTMLInputElement | undefined = undefined;

  const dispatch = createEventDispatcher<{ change: string; input: string }>();

  let open = false;
  let inputText = '';
  let filtering = false;
  let committedValue = value;
  let highlighted = 0;
  let selectOnMouseUp = false;
  let listEl: HTMLDivElement | undefined = undefined;
  const fallbackId = `tz-list-${Math.random().toString(36).slice(2, 8)}`;
  $: listId = id ? `${id}-list` : fallbackId;

  $: autoLabel = hostZone ? `Automatic (${hostZone})` : 'Automatic (UTC)';
  $: allZones = supportedTimezones([hostZone, filtering ? committedValue : value]);
  $: matches = matchTimezoneOptions(allZones, inputText, filtering, allowAuto, autoLabel);

  $: if (highlighted >= matches.length) highlighted = Math.max(0, matches.length - 1);
  $: displayValue = open ? inputText : allowAuto && !value ? autoLabel : value;

  function scrollHighlightedIntoView() {
    const el = listEl?.querySelector<HTMLElement>(`[data-tz-idx="${highlighted}"]`);
    el?.scrollIntoView({ block: 'nearest' });
  }

  function openMenu() {
    committedValue = value;
    inputText = value;
    filtering = false;
    open = true;
    const nextMatches = matchTimezoneOptions(allZones, value, false, allowAuto, autoLabel);
    const idx = nextMatches.findIndex((m) => m.value === value);
    highlighted = idx >= 0 ? idx : 0;
    tick().then(scrollHighlightedIntoView);
  }

  function closeMenu() {
    open = false;
    filtering = false;
    inputText = '';
  }

  function pick(v: string) {
    value = v;
    committedValue = v;
    closeMenu();
    dispatch('input', v);
    dispatch('change', v);
  }

  function onInput(e: Event) {
    if (!open) committedValue = value;
    const v = (e.currentTarget as HTMLInputElement).value;
    inputText = v;
    filtering = true;
    open = true;
    highlighted = 0;
    if (!allowAuto) {
      value = v;
      dispatch('input', v);
    }
  }

  function onKeydown(e: KeyboardEvent) {
    if (!open && (e.key === 'ArrowDown' || e.key === 'ArrowUp')) {
      openMenu();
      e.preventDefault();
      return;
    }
    if (!open) return;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      highlighted = matches.length ? (highlighted + 1) % matches.length : 0;
      tick().then(scrollHighlightedIntoView);
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      highlighted = matches.length ? (highlighted - 1 + matches.length) % matches.length : 0;
      tick().then(scrollHighlightedIntoView);
    } else if (e.key === 'Enter') {
      if (matches[highlighted]) {
        e.preventDefault();
        pick(matches[highlighted].value);
      } else if (!allowAuto) {
        committedValue = value;
        closeMenu();
        dispatch('change', value);
      }
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      if (!allowAuto && value !== committedValue) {
        value = committedValue;
        dispatch('input', committedValue);
      }
      closeMenu();
    }
  }

  function onBlur() {
    // Allow mousedown on option buttons to fire first.
    if (open) {
      if (!allowAuto && filtering && inputText.trim() !== committedValue) {
        value = inputText.trim();
        committedValue = value;
        dispatch('change', value);
      }
      closeMenu();
    }
  }
</script>

<div class="relative w-full">
  <input
    bind:this={inputEl}
    {id}
    type="text"
    role="combobox"
    aria-expanded={open}
    aria-controls={listId}
    aria-activedescendant={open && matches[highlighted] ? `${listId}-opt-${highlighted}` : undefined}
    aria-autocomplete="list"
    autocomplete="off"
    spellcheck="false"
    value={displayValue}
    placeholder={placeholder || (allowAuto ? autoLabel : 'UTC')}
    on:mousedown={() => {
      if (document.activeElement !== inputEl || !open) selectOnMouseUp = true;
    }}
    on:focus={() => {
      openMenu();
      tick().then(() => inputEl?.select());
    }}
    on:mouseup={(e) => {
      if (selectOnMouseUp) {
        selectOnMouseUp = false;
        e.preventDefault();
        inputEl?.select();
      }
    }}
    on:click={() => {
      if (!open) {
        openMenu();
        tick().then(() => inputEl?.select());
      }
    }}
    on:input={onInput}
    on:keydown={onKeydown}
    on:blur={onBlur}
    class={compact
      ? `mt-0.5 w-full bg-fjord-inset border rounded-md px-2 py-1 pr-6 font-mono text-xs text-fjord-fg-body focus:outline-none focus:border-fjord-accent ${invalid ? 'border-fjord-warning/60' : 'border-fjord-border'}`
      : `w-full bg-fjord-inset border rounded-lg px-3 py-1.5 pr-8 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent transition-colors ${invalid ? 'border-fjord-danger/60' : 'border-fjord-border'}`}
  />
  <span
    class="pointer-events-none absolute right-2 top-1/2 -translate-y-1/2 text-fjord-fg-dim text-[10px]"
    aria-hidden="true"
  >▾</span>

  {#if open}
    <div
      bind:this={listEl}
      id={listId}
      role="listbox"
      tabindex="-1"
      on:mousedown|preventDefault
      class="absolute left-0 right-0 z-40 mt-1 max-h-60 overflow-y-auto rounded-lg border border-fjord-border bg-fjord-card shadow-lg py-1"
    >
      {#if matches.length === 0}
        <div class="px-3 py-1.5 text-xs text-fjord-fg-dim">No matching timezone</div>
      {:else}
        {#each matches as item, i (item.value || '__auto__')}
          <button
            id="{listId}-opt-{i}"
            data-tz-idx={i}
            type="button"
            role="option"
            aria-selected={value === item.value}
            on:mousedown|preventDefault={() => pick(item.value)}
            on:mouseenter={() => (highlighted = i)}
            class="w-full text-left px-3 py-1.5 flex items-center justify-between gap-2 transition-colors {compact ? 'text-xs' : 'text-sm'} {i === highlighted
              ? 'bg-fjord-accent/15 text-fjord-fg'
              : 'text-fjord-fg-body hover:bg-fjord-inset/60'} {item.value ? 'font-mono' : ''}"
          >
            <span class="truncate">{item.label}</span>
            {#if value === item.value}
              <span class="text-fjord-accent text-xs shrink-0">✓</span>
            {/if}
          </button>
        {/each}
      {/if}
    </div>
  {/if}
</div>
