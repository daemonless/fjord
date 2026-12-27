<script lang="ts">
  import { onDestroy, onMount, createEventDispatcher } from 'svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import { DISTRO_PATHS } from './distroPaths';
  import { catalogIconItems, initial, loadAppIcons, tile } from './appIcons';
  import {
    MAX_ICON_BYTES,
    OS_ICONS,
    arrayBufferToBase64,
    browseDashboardIcons,
    buildOsIconSvg,
    dashboardIconPreviewUrl,
    featuredDashboardIcons,
    filterCatalogIcons,
    filterDashboardIcons,
    filterOsIcons,
    iconExtensionForFile,
    suggestDashboardIcons,
    svgToBase64,
    type CatalogIconItem,
    type DashboardIconItem,
    type OsIconItem,
    type PendingIconSelection,
  } from './iconPicker';

  export let stackName = '';
  export let stackDisplayName: string;
  export let hasCustomIcon = false;
  export let catalogAppId = '';
  export let catalogOrigin = '';
  export let deferSave = false;

  const dispatch = createEventDispatcher<{
    saved: { icon: string; iconRev: string };
    picked: PendingIconSelection | null;
    close: void;
  }>();

  let query = '';
  let activeTab: 'all' | 'catalog' | 'os' | 'dashboard' = 'all';
  let catalogLimit = 48;
  let dashboardLimit = 48;
  let listEl: HTMLDivElement | null = null;
  let loadingDashboard = true;
  let dashboardLoadError = '';
  let dashboardItems: DashboardIconItem[] = [];
  let saving = false;
  let errorMsg = '';
  let brokenCatalogThumbs: Record<string, boolean> = {};
  let brokenThumbs: Record<string, boolean> = {};
  let fileInput: HTMLInputElement | null = null;
  let prevFocus: HTMLElement | null = null;

  function selectTab(next: 'all' | 'catalog' | 'os' | 'dashboard') {
    activeTab = next;
    if (next === 'catalog') catalogLimit = 48;
    if (next === 'dashboard') dashboardLimit = 48;
    if (listEl) listEl.scrollTop = 0;
  }

  onMount(async () => {
    if (typeof document !== 'undefined') {
      prevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
    await loadAppIcons();
    try {
      const r = await fetch('/api/dashboard-icons');
      if (!r.ok) throw new Error(`HTTP ${r.status}`);
      dashboardItems = (await r.json()) ?? [];
    } catch {
      dashboardLoadError = 'Could not load the icon index.';
    } finally {
      loadingDashboard = false;
    }
  });

  onDestroy(() => {
    if (prevFocus?.isConnected) prevFocus.focus();
  });

  $: trimmedQuery = query.trim();
  $: allCatalogMatches = filterCatalogIcons($catalogIconItems, query, catalogAppId, Number.MAX_SAFE_INTEGER, catalogOrigin);
  $: filteredCatalog = allCatalogMatches.slice(0, activeTab === 'all' && !trimmedQuery ? 18 : catalogLimit);
  $: filteredOs = filterOsIcons(query);
  $: suggestedDashboard = !trimmedQuery ? suggestDashboardIcons(dashboardItems, stackDisplayName || stackName, 6) : [];
  $: featuredDashboard = !trimmedQuery ? featuredDashboardIcons(dashboardItems, 12) : [];
  $: allDashboardMatches = trimmedQuery ? filterDashboardIcons(dashboardItems, query, Number.MAX_SAFE_INTEGER) : [];
  $: filteredDashboard = trimmedQuery
    ? allDashboardMatches.slice(0, dashboardLimit)
    : browseDashboardIcons(dashboardItems, dashboardLimit);
  $: hasAnySearchResult =
    (activeTab === 'all' && (filteredCatalog.length > 0 || filteredOs.length > 0 || filteredDashboard.length > 0)) ||
    (activeTab === 'catalog' && filteredCatalog.length > 0) ||
    (activeTab === 'os' && filteredOs.length > 0) ||
    (activeTab === 'dashboard' && filteredDashboard.length > 0);

  function handleWindowKeydown(e: KeyboardEvent) {
    if (e.key !== 'Escape') return;
    e.preventDefault();
    e.stopPropagation();
    if (!saving) dispatch('close');
  }

  async function saveIcon(body: Record<string, unknown>) {
    if (saving) return;
    saving = true;
    errorMsg = '';
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(stackName)}/icon`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!r.ok) {
        const msg = (await r.text()).trim();
        throw new Error(msg || `HTTP ${r.status}`);
      }
      const d = await r.json();
      dispatch('saved', { icon: d.icon || '', iconRev: d.iconRev || '' });
    } catch (e: any) {
      errorMsg = e?.message || 'Could not update icon';
    } finally {
      saving = false;
    }
  }

  function pickCatalog(item: CatalogIconItem) {
    const request = {
      source: 'catalog',
      appId: item.id,
      catalog: item.catalog || '',
      icon: item.icon,
    };
    if (deferSave) {
      dispatch('picked', { request, previewUrl: item.icon, label: item.name });
      return;
    }
    saveIcon(request);
  }

  function pickOs(item: OsIconItem) {
    const svg = buildOsIconSvg(item);
    const data = svgToBase64(svg);
    const request = { source: 'upload', ext: 'svg', data };
    if (deferSave) {
      dispatch('picked', { request, previewUrl: `data:image/svg+xml;base64,${data}`, label: item.name });
      return;
    }
    saveIcon(request);
  }

  function pickDashboard(item: DashboardIconItem) {
    const request = { source: 'dashboard-icons', slug: item.slug };
    if (deferSave) {
      dispatch('picked', { request, previewUrl: dashboardIconPreviewUrl(item), label: item.slug });
      return;
    }
    saveIcon(request);
  }

  async function handleFileSelect(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    input.value = '';
    if (!file) return;

    const ext = iconExtensionForFile(file.name, file.type);
    if (!ext) {
      errorMsg = 'Choose an SVG or PNG file.';
      return;
    }
    if (file.size > MAX_ICON_BYTES) {
      errorMsg = 'Icon must be 512 KB or smaller.';
      return;
    }
    try {
      const buf = await file.arrayBuffer();
      const data = arrayBufferToBase64(buf);
      const request = { source: 'upload', ext, data };
      if (deferSave) {
        const mime = ext === 'svg' ? 'image/svg+xml' : 'image/png';
        dispatch('picked', { request, previewUrl: `data:${mime};base64,${data}`, label: file.name });
        return;
      }
      await saveIcon(request);
    } catch {
      errorMsg = 'Could not read that file.';
    }
  }

  async function resetToDefault() {
    if (deferSave) {
      dispatch('picked', null);
      return;
    }
    if (saving) return;
    saving = true;
    errorMsg = '';
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(stackName)}/icon`, {
        method: 'DELETE',
      });
      if (!r.ok) {
        const msg = (await r.text()).trim();
        throw new Error(msg || `HTTP ${r.status}`);
      }
      const d = await r.json();
      dispatch('saved', { icon: d.icon || '', iconRev: d.iconRev || '' });
    } catch (e: any) {
      errorMsg = e?.message || 'Could not reset icon';
    } finally {
      saving = false;
    }
  }
</script>

<svelte:window on:keydown|capture={handleWindowKeydown} />

<!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
<div
  class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-50 p-4"
  on:click|self={() => !saving && dispatch('close')}
  role="dialog"
  aria-modal="true"
  aria-labelledby="icon-picker-title"
  tabindex="-1"
>
  <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-2xl p-6 flex flex-col max-h-[85vh]">
    <div class="flex items-center justify-between gap-3 mb-4 shrink-0">
      <h3 id="icon-picker-title" class="text-lg font-bold text-fjord-fg truncate">Choose icon for {stackDisplayName}</h3>
      <button
        type="button"
        on:click={() => !saving && dispatch('close')}
        aria-label="Close"
        class="p-1.5 rounded-lg text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border transition-colors"
      >
        <Icon name="close" size={16} />
      </button>
    </div>

    <div class="flex flex-wrap items-center gap-2 mb-4 shrink-0">
      <div class="relative flex-1 min-w-48">
        <span class="absolute left-3 top-1/2 -translate-y-1/2 text-fjord-fg-dim pointer-events-none">
          <Icon name="search" size={14} />
        </span>
        <!-- svelte-ignore a11y-autofocus -->
        <input
          autofocus
          type="search"
          bind:value={query}
          placeholder="Search catalog, OS, and dashboard icons…"
          aria-label="Search icons"
          class="w-full bg-fjord-inset border border-fjord-border rounded-lg pl-9 pr-3 py-2 text-sm text-fjord-fg-body placeholder:text-fjord-fg-faint focus:outline-none focus:border-fjord-accent"
        />
      </div>
      <input
        bind:this={fileInput}
        type="file"
        accept=".svg,.png,image/svg+xml,image/png"
        on:change={handleFileSelect}
        class="hidden"
      />
      <button
        type="button"
        disabled={saving}
        on:click={() => fileInput?.click()}
        class="flex items-center gap-1.5 px-3 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors disabled:opacity-40"
      >
        <Icon name="image" size={14} /> Upload SVG or PNG
      </button>
    </div>

    <!-- Category filter tabs so every icon source is browsable without guessing search terms -->
    <div class="flex flex-wrap items-center gap-1.5 mb-3 shrink-0" role="tablist" aria-label="Icon categories">
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'all'}
        on:click={() => selectTab('all')}
        class="px-3 py-1 rounded-full text-xs font-medium transition-colors {activeTab === 'all'
          ? 'bg-fjord-accent text-white'
          : 'bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg'}"
      >
        All
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'catalog'}
        on:click={() => selectTab('catalog')}
        class="px-3 py-1 rounded-full text-xs font-medium transition-colors flex items-center gap-1.5 {activeTab === 'catalog'
          ? 'bg-fjord-accent text-white'
          : 'bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg'}"
      >
        Catalog
        <span class="text-[10px] opacity-75">{allCatalogMatches.length}</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'os'}
        on:click={() => selectTab('os')}
        class="px-3 py-1 rounded-full text-xs font-medium transition-colors flex items-center gap-1.5 {activeTab === 'os'
          ? 'bg-fjord-accent text-white'
          : 'bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg'}"
      >
        OS
        <span class="text-[10px] opacity-75">{trimmedQuery ? filteredOs.length : OS_ICONS.length}</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'dashboard'}
        on:click={() => selectTab('dashboard')}
        class="px-3 py-1 rounded-full text-xs font-medium transition-colors flex items-center gap-1.5 {activeTab === 'dashboard'
          ? 'bg-fjord-accent text-white'
          : 'bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg'}"
      >
        Dashboard Icons
        {#if !loadingDashboard && !dashboardLoadError}
          <span class="text-[10px] opacity-75">{trimmedQuery ? allDashboardMatches.length : dashboardItems.length}</span>
        {/if}
      </button>
    </div>

    {#if errorMsg}
      <div class="mb-3 px-3 py-2 rounded-lg bg-fjord-danger/10 border border-fjord-danger/30 text-xs text-fjord-danger shrink-0">
        {errorMsg}
      </div>
    {/if}

    <div bind:this={listEl} class="flex-1 overflow-y-auto space-y-5 pr-1 pb-4 min-h-48">
      {#if trimmedQuery && !hasAnySearchResult && !loadingDashboard}
        <div class="py-8 text-center">
          <p class="text-sm text-fjord-fg-dim mb-2">No icons match "{trimmedQuery}".</p>
          <button
            type="button"
            on:click={() => (query = '')}
            class="px-3 py-1.5 rounded-lg text-xs font-medium border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:bg-fjord-bg transition-colors"
          >
            Clear search
          </button>
        </div>
      {:else}
        {#if !trimmedQuery && (activeTab === 'all' || activeTab === 'dashboard') && suggestedDashboard.length > 0}
          <section>
            <h4 class="text-xs font-semibold uppercase tracking-wide text-fjord-fg-muted mb-2">Suggested for {stackDisplayName}</h4>
            <div class="grid grid-cols-4 sm:grid-cols-6 gap-2">
              {#each suggestedDashboard as item (item.slug)}
                <button
                  type="button"
                  disabled={saving}
                  on:click={() => pickDashboard(item)}
                  title={item.slug}
                  class="flex flex-col items-center gap-1.5 p-2 rounded-lg bg-fjord-bg border border-fjord-border hover:border-fjord-accent focus-visible:border-fjord-accent transition-colors disabled:opacity-40"
                >
                  {#if !brokenThumbs[item.slug]}
                    <span class="icon-plate w-9 h-9 rounded-md flex items-center justify-center">
                      <img
                        src={dashboardIconPreviewUrl(item)}
                        alt=""
                        loading="lazy"
                        draggable="false"
                        on:error={() => (brokenThumbs = { ...brokenThumbs, [item.slug]: true })}
                        class="w-7 h-7 object-contain"
                      />
                    </span>
                  {:else}
                    <span class="w-9 h-9 rounded-md flex items-center justify-center text-xs font-bold tracking-tight text-white" style="background:{tile(item.slug)}">
                      {initial(item.slug)}
                    </span>
                  {/if}
                  <span class="w-full text-[11px] text-fjord-fg-secondary truncate text-center">{item.slug}</span>
                </button>
              {/each}
            </div>
          </section>
        {/if}

        {#if (activeTab === 'all' || activeTab === 'catalog') && filteredCatalog.length > 0}
          <section>
            <div class="flex items-center justify-between gap-2 mb-2">
              <h4 class="text-xs font-semibold uppercase tracking-wide text-fjord-fg-muted">Catalog</h4>
              {#if activeTab === 'all' && allCatalogMatches.length > filteredCatalog.length}
                <button
                  type="button"
                  on:click={() => selectTab('catalog')}
                  class="text-xs font-medium text-fjord-accent hover:underline"
                >
                  Browse all {allCatalogMatches.length}
                </button>
              {/if}
            </div>
            <div class="grid grid-cols-4 sm:grid-cols-6 gap-2">
              {#each filteredCatalog as item (item.id + ':' + (item.catalog || ''))}
                {@const thumbKey = item.id + ':' + (item.catalog || '')}
                <button
                  type="button"
                  disabled={saving}
                  on:click={() => pickCatalog(item)}
                  title={item.name}
                  class="flex flex-col items-center gap-1.5 p-2 rounded-lg bg-fjord-bg border border-fjord-border hover:border-fjord-accent focus-visible:border-fjord-accent transition-colors disabled:opacity-40"
                >
                  {#if !brokenCatalogThumbs[thumbKey]}
                    <span class="icon-plate w-9 h-9 rounded-md flex items-center justify-center">
                      <img
                        src={item.icon}
                        alt=""
                        loading="lazy"
                        draggable="false"
                        on:error={() => (brokenCatalogThumbs = { ...brokenCatalogThumbs, [thumbKey]: true })}
                        class="w-7 h-7 object-contain"
                      />
                    </span>
                  {:else}
                    <span class="w-9 h-9 rounded-md flex items-center justify-center text-xs font-bold tracking-tight text-white" style="background:{tile(item.name)}">
                      {initial(item.name)}
                    </span>
                  {/if}
                  <span class="w-full text-[11px] leading-tight text-fjord-fg-secondary line-clamp-2 text-center min-h-[28px] flex items-center justify-center">{item.name}</span>
                </button>
              {/each}
            </div>
            {#if activeTab === 'catalog' && allCatalogMatches.length > filteredCatalog.length}
              <div class="mt-3 text-center">
                <button
                  type="button"
                  on:click={() => (catalogLimit += 48)}
                  class="px-3.5 py-1.5 rounded-lg text-xs font-medium border border-fjord-border bg-fjord-bg text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent transition-colors"
                >
                  Load more ({allCatalogMatches.length - filteredCatalog.length} remaining)
                </button>
              </div>
            {/if}
          </section>
        {/if}

        {#if (activeTab === 'all' || activeTab === 'os') && filteredOs.length > 0}
          <section>
            <h4 class="text-xs font-semibold uppercase tracking-wide text-fjord-fg-muted mb-2">OS Icons</h4>
            <div class="grid grid-cols-4 sm:grid-cols-6 gap-2">
              {#each filteredOs as item (item.id)}
                <button
                  type="button"
                  disabled={saving}
                  on:click={() => pickOs(item)}
                  title={item.name}
                  class="flex flex-col items-center gap-1.5 p-2 rounded-lg bg-fjord-bg border border-fjord-border hover:border-fjord-accent focus-visible:border-fjord-accent transition-colors disabled:opacity-40"
                >
                  <span class="icon-plate w-9 h-9 rounded-md flex items-center justify-center">
                    <svg viewBox="0 0 24 24" class="w-6 h-6" fill={item.color} aria-hidden="true">
                      <path d={DISTRO_PATHS[item.id]} />
                    </svg>
                  </span>
                  <span class="w-full text-[11px] leading-tight text-fjord-fg-secondary line-clamp-2 text-center min-h-[28px] flex items-center justify-center">{item.name}</span>
                </button>
              {/each}
            </div>
          </section>
        {/if}

        {#if activeTab === 'all' || activeTab === 'dashboard'}
          <section>
            <div class="flex items-center justify-between gap-2 mb-2">
              <h4 class="text-xs font-semibold uppercase tracking-wide text-fjord-fg-muted">Dashboard Icons</h4>
              {#if activeTab === 'all' && !trimmedQuery && !loadingDashboard && !dashboardLoadError && dashboardItems.length > 0}
                <button
                  type="button"
                  on:click={() => selectTab('dashboard')}
                  class="text-xs font-medium text-fjord-accent hover:underline"
                >
                  Browse all {dashboardItems.length}
                </button>
              {/if}
            </div>
            {#if loadingDashboard}
              <div class="flex items-center gap-2 text-xs text-fjord-fg-dim py-2">
                <Spinner size={14} /> Loading icon index…
              </div>
            {:else if dashboardLoadError}
              <p class="text-xs text-fjord-fg-dim">{dashboardLoadError}</p>
            {:else if activeTab === 'all' && !trimmedQuery}
              <div class="grid grid-cols-4 sm:grid-cols-6 gap-2">
                {#each featuredDashboard as item (item.slug)}
                  <button
                    type="button"
                    disabled={saving}
                    on:click={() => pickDashboard(item)}
                    title={item.slug}
                    class="flex flex-col items-center gap-1.5 p-2 rounded-lg bg-fjord-bg border border-fjord-border hover:border-fjord-accent focus-visible:border-fjord-accent transition-colors disabled:opacity-40"
                  >
                    {#if !brokenThumbs[item.slug]}
                      <span class="icon-plate w-9 h-9 rounded-md flex items-center justify-center">
                        <img
                          src={dashboardIconPreviewUrl(item)}
                          alt=""
                          loading="lazy"
                          draggable="false"
                          on:error={() => (brokenThumbs = { ...brokenThumbs, [item.slug]: true })}
                          class="w-7 h-7 object-contain"
                        />
                      </span>
                    {:else}
                      <span class="w-9 h-9 rounded-md flex items-center justify-center text-xs font-bold tracking-tight text-white" style="background:{tile(item.slug)}">
                        {initial(item.slug)}
                      </span>
                    {/if}
                    <span class="w-full text-[11px] text-fjord-fg-secondary truncate text-center">{item.slug}</span>
                  </button>
                {/each}
              </div>
              {#if dashboardItems.length > featuredDashboard.length}
                <div class="mt-3 text-center">
                  <button
                    type="button"
                    on:click={() => selectTab('dashboard')}
                    class="px-3.5 py-1.5 rounded-lg text-xs font-medium border border-fjord-border bg-fjord-bg text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent transition-colors"
                  >
                    Browse all {dashboardItems.length} dashboard icons
                  </button>
                </div>
              {/if}
            {:else if filteredDashboard.length === 0}
              <p class="text-xs text-fjord-fg-dim py-2">No dashboard icons match that search.</p>
            {:else}
              <div class="grid grid-cols-4 sm:grid-cols-6 gap-2">
                {#each filteredDashboard as item (item.slug)}
                  <button
                    type="button"
                    disabled={saving}
                    on:click={() => pickDashboard(item)}
                    title={item.slug}
                    class="flex flex-col items-center gap-1.5 p-2 rounded-lg bg-fjord-bg border border-fjord-border hover:border-fjord-accent focus-visible:border-fjord-accent transition-colors disabled:opacity-40"
                  >
                    {#if !brokenThumbs[item.slug]}
                      <span class="icon-plate w-9 h-9 rounded-md flex items-center justify-center">
                        <img
                          src={dashboardIconPreviewUrl(item)}
                          alt=""
                          loading="lazy"
                          draggable="false"
                          on:error={() => (brokenThumbs = { ...brokenThumbs, [item.slug]: true })}
                          class="w-7 h-7 object-contain"
                        />
                      </span>
                    {:else}
                      <span class="w-9 h-9 rounded-md flex items-center justify-center text-xs font-bold tracking-tight text-white" style="background:{tile(item.slug)}">
                        {initial(item.slug)}
                      </span>
                    {/if}
                    <span class="w-full text-[11px] text-fjord-fg-secondary truncate text-center">{item.slug}</span>
                  </button>
                {/each}
              </div>
              {#if (trimmedQuery ? allDashboardMatches.length : dashboardItems.length) > filteredDashboard.length}
                <div class="mt-3 text-center">
                  <button
                    type="button"
                    on:click={() => (dashboardLimit += 48)}
                    class="px-3.5 py-1.5 rounded-lg text-xs font-medium border border-fjord-border bg-fjord-bg text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent transition-colors"
                  >
                    Load more ({(trimmedQuery ? allDashboardMatches.length : dashboardItems.length) - filteredDashboard.length} remaining)
                  </button>
                </div>
              {/if}
            {/if}
          </section>
        {/if}
      {/if}
    </div>

    <div class="flex items-center justify-between gap-3 mt-5 pt-4 border-t border-fjord-border shrink-0">
      <div>
        {#if hasCustomIcon}
          <button
            type="button"
            disabled={saving}
            on:click={resetToDefault}
            class="px-3 py-1.5 rounded-lg text-sm font-medium text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border transition-colors disabled:opacity-40"
          >
            Reset to default
          </button>
        {/if}
      </div>
      <div class="flex items-center gap-2">
        {#if saving}
          <span class="flex items-center gap-1.5 text-xs text-fjord-fg-dim"><Spinner size={13} /> Saving…</span>
        {/if}
        <button
          type="button"
          disabled={saving}
          on:click={() => dispatch('close')}
          class="px-4 py-1.5 rounded-lg text-sm font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors disabled:opacity-40"
        >
          Cancel
        </button>
      </div>
    </div>
  </div>
</div>
