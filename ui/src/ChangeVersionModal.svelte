<script lang="ts">
  import { onMount, createEventDispatcher } from 'svelte';
  import Icon from './Icon.svelte';
  import { variantChoices, flatChoices, type Variant } from './variants';

  export let name: string;
  export let image: string; // current image, e.g. ghcr.io/x/tautulli:pkg
  export let suggestTag = ''; // pre-select this tag (e.g. a newer version to upgrade to)
  /** The catalog app the stack came from: its variants name the menu. */
  export let appId = '';
  export let engine = '';

  const dispatch = createEventDispatcher();

  // Strip any @sha256:... digest first, then split repo:tag -- otherwise the
  // colon inside "sha256:" is mistaken for the tag separator.
  const bare = image.includes('@') ? image.slice(0, image.indexOf('@')) : image;
  const slash = bare.lastIndexOf('/');
  const colon = bare.lastIndexOf(':');
  const repo = colon > slash ? bare.slice(0, colon) : bare;
  const currentTag = colon > slash ? bare.slice(colon + 1) : 'latest';
  const currentlyPinned = image.includes('@sha256:');

  let trains: Record<string, { version: string; tag: string }[]> = {};
  let loading = true;
  // Why the list could not be had, kept apart from a registry that simply
  // has no tags: the two read the same otherwise, and a failed request
  // looked like an image with nothing published.
  let loadError = '';
  let train = '';
  let versionTag = '';
  let customTag = '';
  let customOpen = false;
  let variants: Variant[] = [];
  let pin = currentlyPinned;
  let applying = false;

  // The same menu as the install wizard (variants.ts). The tag running now
  // stays offered, marked, even when it is no longer a variant.
  $: groups = (() => {
    const g = variantChoices(variants, trains);
    if (train && !flatChoices(g).some((c) => c.id === train))
      g.unshift({ line: '', choices: [{ id: train, text: `${train}  (current)`, desc: '', rec: false, newest: '' }] });
    return g;
  })();
  $: trainList = flatChoices(groups).map((c) => c.id);
  $: trainDesc = flatChoices(groups).find((c) => c.id === train)?.desc ?? '';
  $: newest = trains[train]?.[0]?.version ?? '';
  $: tag = customTag.trim() || versionTag || train;
  // Enable Apply when the version changed, or the pin state was toggled.
  $: dirty = tag !== currentTag || pin !== currentlyPinned;

  // Whether the tag picked is built for this host, asked per tag rather than
  // for the whole list (each answer is a registry round trip). podman pulls a
  // wrong-arch image with a warning and leaves a container that cannot run;
  // this says so before, and the button stays disabled.
  let noBuild = '';
  let checkedTag = '';
  $: if (!loading && tag && tag !== checkedTag) checkBuild(tag);
  async function checkBuild(t: string) {
    checkedTag = t;
    noBuild = '';
    try {
      const q = new URLSearchParams({ image: repo, tag: t });
      if (engine) q.set('engine', engine);
      const r = await fetch(`/api/registry/platforms?${q.toString()}`);
      if (!r.ok) return; // the registry could not say; fjordd checks the pulled image too
      const d = await r.json();
      if (t === checkedTag && d.runsHere === false)
        noBuild = `:${t} has no build for this host (${d.host}) — it is built for ${(d.platforms || []).join(', ')}.`;
    } catch {}
  }

  // The catalog's variants for this app, when they describe this image.
  async function loadVariants() {
    if (!appId) return;
    try {
      const r = await fetch('/catalog/catalog.json', { cache: 'no-store' });
      if (!r.ok) return;
      const app = ((await r.json()).apps ?? []).find((a: any) => a.id === appId);
      variants = (app?.variants ?? []).filter((v: any) => !v.image || String(v.image).startsWith(repo + ':'));
    } catch {}
  }

  async function load() {
    loading = true;
    loadError = '';
    await loadVariants();
    try {
      const res = await fetch(`/api/registry/versions?image=${encodeURIComponent(repo)}`);
      if (res.ok) trains = (await res.json()) ?? {};
      else {
        let msg = (await res.text()).trim();
        try {
          msg = JSON.parse(msg).error || msg; // the sign-in gate answers in JSON
        } catch {}
        loadError = msg || `${res.status} ${res.statusText}`;
      }
    } catch (e) {
      loadError = e instanceof Error ? e.message : String(e);
    }
    pickDefault();
    loading = false;
  }

  function selectTag(target: string) {
    customTag = '';
    versionTag = '';
    if (trains[target]) {
      train = target;
      return;
    }
    for (const [t, vs] of Object.entries(trains)) {
      if (vs.some((v) => v.tag === target)) {
        train = t;
        versionTag = target;
        return;
      }
    }
    if (Object.keys(trains).length > 0 && target !== currentTag) {
      customOpen = true;
      customTag = target;
    }
  }

  function pickDefault() {
    // Keep the currently-deployed tag selected on open so ticking Pin freezes
    // what runs today rather than silently switching to suggestTag.
    selectTag(currentTag);
    if (!train) train = Object.keys(trains)[0] || currentTag;
  }

  onMount(load);

  function apply() {
    if (!tag) return;
    applying = true;
    dispatch('apply', { tag, pin });
  }
</script>

<svelte:window on:keydown={(e) => e.key === 'Escape' && dispatch('close')} />

<!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
<div
  class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-50 p-4"
  on:click|self={() => dispatch('close')}
  role="dialog"
  aria-modal="true"
  aria-label="Change Version — {name}"
  tabindex="-1"
>
  <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-md p-6">
    <h3 class="text-lg font-bold text-fjord-fg mb-1">Change Version — {name}</h3>
    <p class="text-fjord-fg-muted text-sm mb-5">
      Currently running <span class="font-mono text-fjord-fg-body">:{currentTag}</span>{#if currentlyPinned}
        <span class="text-fjord-accent font-medium inline-flex items-center gap-1"> · <Icon name="pin" size={11} /> pinned</span>{/if}
    </p>
    {#if !loading && suggestTag && suggestTag !== currentTag && tag !== suggestTag}
      <p class="text-xs text-fjord-warning -mt-3 mb-4">
        Newer version available:
        <button type="button" on:click={() => selectTag(suggestTag)} class="font-mono underline decoration-dotted hover:text-fjord-warning/80">:{suggestTag}</button>
      </p>
    {/if}

    {#if loading}
      <p class="text-fjord-fg-dim text-sm">Loading published versions…</p>
    {:else if loadError}
      <p class="text-fjord-warning text-sm">
        Could not load the published versions: {loadError}
        <button on:click={load} class="ml-1 underline decoration-dotted hover:text-fjord-warning/80">Try again</button>
      </p>
    {:else if Object.keys(trains).length === 0}
      <p class="text-fjord-fg-dim text-sm">No published tags found for this image.</p>
    {:else}
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
        {#if trainList.length > 1}
        <div class="flex flex-col gap-1">
          <label class="text-sm font-semibold text-fjord-fg-secondary" for="cv-train">Version</label>
          <select
            id="cv-train"
            bind:value={train}
            on:change={() => (versionTag = '')}
            class="bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
          >
            {#each groups as g}
              {#if groups.length > 1}
                <optgroup label={g.line ? `Release ${g.line}` : 'Other'}>
                  {#each g.choices as c}<option value={c.id}>{c.text}</option>{/each}
                </optgroup>
              {:else}
                {#each g.choices as c}<option value={c.id}>{c.text}</option>{/each}
              {/if}
            {/each}
          </select>
          {#if trainDesc}<span class="text-xs text-fjord-fg-dim">{trainDesc}</span>{/if}
        </div>
        {/if}
        <div class="flex flex-col gap-1">
          <label class="text-sm font-semibold text-fjord-fg-secondary" for="cv-ver">Updates</label>
          <select
            id="cv-ver"
            bind:value={versionTag}
            class="bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
          >
            <option value="">Keep up to date{newest ? ` (now ${newest})` : ''}</option>
            {#each trains[train] || [] as v}<option value={v.tag}>Stay on {v.version}</option>{/each}
          </select>
        </div>
      </div>
    {/if}

    {#if !loading}
      <!-- Any other published tag (an old one, an alias) is typed here. -->
      {#if customOpen || customTag}
        <div class="flex items-center gap-2 mt-3">
          <input
            bind:value={customTag}
            placeholder="Any published tag"
            aria-label="Custom tag"
            class="flex-1 bg-fjord-inset border border-fjord-border rounded-md px-3 py-1.5 text-fjord-fg-body font-mono text-xs focus:outline-none focus:border-fjord-accent"
          />
          <span class="text-xs text-fjord-fg-dim shrink-0">→ <span class="font-mono text-fjord-fg-secondary">:{tag}</span></span>
        </div>
      {:else}
        <button on:click={() => (customOpen = true)} class="mt-2 text-xs text-fjord-accent hover:underline">Custom tag</button>
      {/if}
      {#if noBuild}
        <p class="text-xs text-fjord-warning mt-2">{noBuild}</p>
      {/if}
      <label class="flex items-start gap-2 mt-4 cursor-pointer select-none">
        <input type="checkbox" bind:checked={pin} class="mt-0.5 accent-fjord-accent" />
        <span class="text-sm text-fjord-fg-secondary">
          Pin to exact image <span class="font-mono text-xs text-fjord-fg-dim">(sha256 digest)</span>
          <span class="block text-xs text-fjord-fg-dim">
            Locks to the exact <span class="font-mono text-fjord-fg-muted">sha256:…</span> that
            <span class="font-mono text-fjord-fg-muted">:{tag}</span> points to right now, so if that tag is later
            re-published to a different image, this stack stays on the bytes you pinned. Update won't move it
            until you unpin.
          </span>
        </span>
      </label>
    {/if}

    <div class="flex justify-end gap-3 mt-6">
      <button
        on:click={() => dispatch('close')}
        class="px-4 py-2 rounded-md font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors">Cancel</button
      >
      <button
        on:click={apply}
        disabled={applying || !tag || !dirty || !!noBuild}
        title={noBuild || undefined}
        class="px-4 py-2 rounded-md font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
        >{applying
          ? 'Applying…'
          : tag === currentTag && pin !== currentlyPinned
            ? pin
              ? 'Pin'
              : 'Unpin'
            : 'Change & Redeploy'}</button
      >
    </div>
  </div>
</div>
