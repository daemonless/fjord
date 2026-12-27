<script lang="ts">
  import { variantChoices, flatChoices } from './variants';
  import { forwardDeploy } from './installForward';
  import { installAgain } from './keptData';
  import { safeHttpUrl } from './appUrl';
  import { matchesSearch, partLabels, type AppPart } from './storeParts';
  import { isAppInstalled, readStoreView, writeStoreView, type StoreView } from './storeView';
  import { onMount, createEventDispatcher } from 'svelte';
  import InstallWizard from './InstallWizard.svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import EmptyState from './EmptyState.svelte';
  import LinuxulatorBadge from './LinuxulatorBadge.svelte';
  import { initial, loadAppIcons, tile } from './appIcons';
  import { toast } from './toast';

  const dispatch = createEventDispatcher();

  type AppVariant = {
    id: string;
    label: string;
    default?: boolean;
    image: string;
    version?: string;
  };

  type CatalogApp = {
    id: string;
    name: string;
    category: string;
    class: string;
    icon: string;
    description?: string;
    upstream_url?: string;
    web_url?: string;
    image?: string;
    manifest_url: string;
    catalog?: string;
    catalog_name?: string;
    version: string;
    variants: AppVariant[];
    parts?: AppPart[];
    catalog_icon?: string;
    os?: string[];
    architectures?: string[]; // OCI names the image is built for; absent = no restriction
    sources?: AppSource[];
  };

  type AppSource = {
    app_id?: string;
    catalog: string;
    catalog_name: string;
    catalog_icon?: string;
    manifest_url: string;
    icon?: string;
    image?: string;
    version: string;
    os?: string[];
    variants: AppVariant[];
    parts?: AppPart[];
  };

  type Catalog = {
    catalog_name: string;
    apps: CatalogApp[];
  };

  let catalog: Catalog | null = null;
  let loading = true;
  let error: string | null = null;
  export let stackIds: string[] = [];
  let installingApp: CatalogApp | null = null;
  // "Install again" from the System page: the wizard opens for that app,
  // under the name its kept data is filed under.
  let installName = '';
  $: if (!installingApp) installName = '';
  $: if ($installAgain && catalog) {
    const want = $installAgain;
    installAgain.set(null);
    const app = catalog.apps.find(
      (a) => a.id === want.appId || (a.sources ?? []).some((s) => s.app_id === want.appId),
    );
    if (app) {
      installName = want.name;
      installingApp = app;
    } else {
      toast(`${want.appId} is not in the catalog any more`, { kind: 'error' });
    }
  }
  // The wizard stays mounted while the daemon decides. A refusal it can do
  // something about -- a bad address, a name in use -- has to land back in the
  // form that produced it, not after it has been thrown away.
  let installBusy = false;
  let installError = '';
  let detailApp: CatalogApp | null = null; // app-detail view (click a card)
  let search = '';
  let selectedCategory = 'All';
  let view: StoreView = readStoreView();
  function setView(v: StoreView) {
    view = v;
    writeStoreView(v);
  }

  // Origin badges only matter once more than one catalog contributes apps.
  $: multiCatalog = new Set((catalog?.apps ?? []).map((a: any) => a.catalog_name)).size > 1;

  const MAX_DESKTOP_CATEGORIES = 10;
  let moreCatsOpen = false;
  $: categoryCounts = (catalog?.apps ?? []).reduce((acc: Record<string, number>, a: any) => {
    if (a.category) acc[a.category] = (acc[a.category] || 0) + 1;
    return acc;
  }, {});
  $: rankedCategories = Object.keys(categoryCounts).sort((a, b) => {
    const diff = (categoryCounts[b] || 0) - (categoryCounts[a] || 0);
    return diff !== 0 ? diff : a.localeCompare(b);
  });
  $: categories = ['All', ...rankedCategories];
  $: visibleCategories = ['All', ...rankedCategories.slice(0, MAX_DESKTOP_CATEGORIES)];
  $: overflowCategories = rankedCategories.slice(MAX_DESKTOP_CATEGORIES);
  $: overflowSelected = overflowCategories.includes(selectedCategory);
  $: filtered = catalog
    ? catalog.apps.filter((a) => {
        const inCat = selectedCategory === 'All' || a.category === selectedCategory;
        const inSearch = matchesSearch(a, search);
        return inCat && inSearch && (showUnsupported || supported(a));
      })
    : [];
  // Apps that match the search/category but aren't built for this host.
  $: hiddenUnsupported = catalog && !showUnsupported
    ? catalog.apps.filter((a) => {
        const inCat = selectedCategory === 'All' || a.category === selectedCategory;
        const inSearch = matchesSearch(a, search);
        return inCat && inSearch && !supported(a);
      }).length
    : 0;

  // Some upstream versions already carry a leading "v"; don't double it.
  // No version (or a placeholder like "unknown") -> render nothing, not "v".
  const ver = (v?: string) => (!v || v === 'unknown' ? '' : 'v' + v.replace(/^v/, ''));

  // 404 is not an error: it means the cache dir has no catalog yet (fresh
  // install) -- rendered as guidance, not "Catalog Unavailable".
  let missing = false;
  async function loadCatalog() {
    error = '';
    missing = false;
    try {
      // cache:no-store defeats any stale copy the browser cached back when the
      // daemon served catalog.json as cacheable -- otherwise a reload keeps
      // showing an old app list after catalogs change.
      const res = await fetch('/catalog/catalog.json', { cache: 'no-store' });
      if (res.status === 404) {
        missing = true;
        return;
      }
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const doc = await res.json();
      doc.apps ??= [];
      catalog = doc;
      missing = doc.apps.length === 0; // merged doc is 200 even with no sources
    } catch (e: any) {
      error = e.message;
    } finally {
      loading = false;
    }
  }

  // With no catalogs configured, refresh has nothing to pull from -- show
  // that on the button instead of a failing call. Fetched BEFORE the catalog
  // so the empty state can tell "none configured" apart from "not fetched
  // yet". sourceCount counts refreshable sources (the local seed needs none).
  let sourceCount = 0;
  // Catalogs that are turned on. Every one off is its own case: Refresh
  // fetches nothing, so the way out is Settings, not a Fetch button.
  let enabledCount = -1;
  // Host CPU architecture (OCI spelling). Apps whose images aren't built for
  // it are hidden by default: an arm64 host showing 75 amd64-only apps is a
  // store full of things that can't run.
  let hostOS = '';
  let hostArch = '';
  let showUnsupported = false;
  const supported = (a: any) => !hostArch || !Array.isArray(a.architectures) || a.architectures.length === 0 || a.architectures.includes(hostArch);
  const isLinuxCompat = (a: CatalogApp) =>
    !!hostOS && hostOS !== 'linux' && Array.isArray(a.os) && a.os.includes('linux') && !a.os.includes(hostOS);
  onMount(async () => {
    try {
      const res = await fetch('/api/about');
      if (res.ok) {
        const about = await res.json();
        sourceCount = about.catalogs || 0;
        hostOS = about.os || '';
        hostArch = about.arch || '';
      }
      const cr = await fetch('/api/catalogs');
      if (cr.ok) enabledCount = ((await cr.json()) as { enabled?: boolean; builtin?: boolean }[]).filter((c) => c.enabled !== false && !c.builtin).length;
    } catch {
      // about unavailable -> leave the button enabled; refresh reports errors
    }
    await loadCatalog();
  });

  let refreshing = false;
  async function refreshCatalog() {
    refreshing = true;
    try {
      const res = await fetch('/api/catalog/refresh', { method: 'POST' });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      await loadCatalog();
      loadAppIcons(true);
      toast('Catalog refreshed', { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Catalog refresh failed', { kind: 'error' });
    } finally {
      refreshing = false;
    }
  }

  let brokenIcons: Record<string, boolean> = {};
  function markIconBroken(url?: string) {
    if (!url || brokenIcons[url]) return;
    brokenIcons = { ...brokenIcons, [url]: true };
  }

  function handleDeploy(e: CustomEvent<Record<string, any> & { name?: string }>) {
    if (!installingApp) return;
    installBusy = true;
    installError = '';
    dispatch('install', {
      ...forwardDeploy(e.detail, e.detail.appId || installingApp.id),
      // Taken: there is a stack now, and the install streams on its page.
      accepted: () => {
        installBusy = false;
        installingApp = null;
      },
      // Refused before anything was saved: keep the wizard and say why.
      refused: (msg: string) => {
        installBusy = false;
        installError = msg;
      },
    });
  }

  function onWindowKeydown(e: KeyboardEvent) {
    if (e.key === 'Escape' && moreCatsOpen) {
      moreCatsOpen = false;
      return;
    }
    if (e.key === 'Escape' && detailApp) {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      detailApp = null;
    }
  }
</script>

<svelte:window
  on:keydown={onWindowKeydown}
  on:click={(e) => {
    const t = e.target as HTMLElement;
    if (moreCatsOpen && !t?.closest?.('.cat-more-menu')) moreCatsOpen = false;
  }}
/>

<div class="h-full flex flex-col relative">
  <header class="shrink-0 mb-5">
    <div class="flex justify-between items-end gap-4 mb-4 flex-wrap">
      <div>
        <h2 class="text-2xl md:text-3xl font-semibold text-fjord-fg tracking-tight whitespace-nowrap">App Store</h2>
        <p class="text-fjord-fg-muted mt-1">
          {#if catalog}
            {filtered.length} of {catalog.apps.length} apps
          {:else}
            Loading catalog…
          {/if}
        </p>
      </div>
      {#if catalog}
        <div class="flex flex-wrap items-center gap-2 max-w-full">
          <input
            id="app-search"
            bind:value={search}
            placeholder="Search apps…"
            class="w-full sm:w-56 lg:w-64 min-w-0 bg-fjord-card border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
          />
          <div class="inline-flex shrink-0 rounded-md border border-fjord-border bg-fjord-card p-0.5" role="group" aria-label="Store view">
            <button
              type="button"
              aria-pressed={view === 'cards'}
              title="Cards view"
              on:click={() => setView('cards')}
              class="flex items-center gap-1.5 px-2.5 py-1.5 rounded text-xs font-medium transition-colors {view === 'cards' ? 'bg-fjord-accent text-white' : 'text-fjord-fg-muted hover:text-fjord-fg'}"
              ><Icon name="grid" size={13} /> Cards</button
            >
            <button
              type="button"
              aria-pressed={view === 'list'}
              title="List view"
              on:click={() => setView('list')}
              class="flex items-center gap-1.5 px-2.5 py-1.5 rounded text-xs font-medium transition-colors {view === 'list' ? 'bg-fjord-accent text-white' : 'text-fjord-fg-muted hover:text-fjord-fg'}"
              ><Icon name="list" size={13} /> List</button
            >
          </div>
          <button
            on:click={refreshCatalog}
            disabled={refreshing || sourceCount === 0}
            aria-describedby={sourceCount === 0 ? 'refresh-catalog-why' : undefined}
            title={sourceCount > 0
              ? `Re-fetch ${sourceCount === 1 ? 'the configured catalog' : `all ${sourceCount} catalogs`}`
              : 'No catalogs configured, add one in Settings'}
            class="shrink-0 flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium bg-fjord-card border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent/40 transition-colors disabled:opacity-50"
            ><Icon name="refresh" size={13} class={refreshing ? 'animate-spin' : ''} />
            {refreshing ? 'Refreshing…' : 'Refresh'}</button
          >
        </div>
      {/if}
    </div>
    {#if catalog && sourceCount === 0}
      <p id="refresh-catalog-why" class="text-xs text-fjord-fg-dim mb-3">
        Showing built-in catalog only; add a remote catalog in <a href="#/settings/catalogs" class="text-fjord-accent hover:underline">Settings</a> to refresh.
      </p>
    {/if}
    {#if catalog}
      <!-- Mobile: horizontal scroll strip ranked by app count -->
      <div class="flex sm:hidden flex-nowrap overflow-x-auto pb-1 gap-2">
        {#each categories as c}
          <button
            type="button"
            on:click={() => (selectedCategory = c)}
            class="shrink-0 whitespace-nowrap px-3 py-1 rounded-full text-xs font-medium border transition-colors {selectedCategory === c
              ? 'bg-fjord-accent border-fjord-accent text-white'
              : 'bg-fjord-card border-fjord-border text-fjord-fg-muted hover:text-fjord-fg hover:border-fjord-accent/40'}"
            >{c}</button
          >
        {/each}
      </div>
      <!-- Desktop: All + top categories by count, plus a More menu when catalogs add many -->
      <div class="hidden sm:flex flex-wrap items-center gap-2">
        {#each visibleCategories as c}
          <button
            type="button"
            on:click={() => { selectedCategory = c; moreCatsOpen = false; }}
            class="shrink-0 whitespace-nowrap px-3 py-1 rounded-full text-xs font-medium border transition-colors {selectedCategory === c
              ? 'bg-fjord-accent border-fjord-accent text-white'
              : 'bg-fjord-card border-fjord-border text-fjord-fg-muted hover:text-fjord-fg hover:border-fjord-accent/40'}"
            >{c}</button
          >
        {/each}
        {#if overflowCategories.length > 0}
          <div class="relative cat-more-menu">
            <button
              type="button"
              on:click={() => (moreCatsOpen = !moreCatsOpen)}
              aria-haspopup="menu"
              aria-expanded={moreCatsOpen}
              class="shrink-0 whitespace-nowrap inline-flex items-center gap-1 px-3 py-1 rounded-full text-xs font-medium border transition-colors {overflowSelected
                ? 'bg-fjord-accent border-fjord-accent text-white'
                : 'bg-fjord-card border-fjord-border text-fjord-fg-muted hover:text-fjord-fg hover:border-fjord-accent/40'}"
              >{overflowSelected ? selectedCategory : `More (${overflowCategories.length})`} <span aria-hidden="true">▾</span></button
            >
            {#if moreCatsOpen}
              <div
                role="menu"
                class="absolute left-0 top-full mt-1.5 z-30 w-56 max-h-72 overflow-y-auto bg-fjord-card border border-fjord-border rounded-xl shadow-2xl py-1"
              >
                {#each overflowCategories as c}
                  <button
                    type="button"
                    role="menuitemradio"
                    aria-checked={selectedCategory === c}
                    on:click={() => { selectedCategory = c; moreCatsOpen = false; }}
                    class="w-full flex items-center justify-between gap-2 px-3 py-1.5 text-left text-xs transition-colors {selectedCategory === c
                      ? 'bg-fjord-accent/15 text-fjord-fg font-semibold'
                      : 'text-fjord-fg-body hover:bg-fjord-border/50'}"
                  >
                    <span class="truncate">{c}</span>
                    <span class="shrink-0 text-[11px] tabular-nums text-fjord-fg-dim">{categoryCounts[c]}</span>
                  </button>
                {/each}
              </div>
            {/if}
          </div>
        {/if}
      </div>
    {/if}
  </header>

  {#if loading}
    <div class="flex-1 flex items-center justify-center gap-3 text-fjord-fg-muted">
      <Spinner size={22} /> Loading catalog…
    </div>
  {:else if error}
    <div class="flex-1">
      <EmptyState
        icon="alert"
        title="Catalog Unavailable"
        description={error}
        actionLabel="Retry"
        secondaryLabel="Catalog settings"
        on:action={loadCatalog}
        on:secondary={() => (location.hash = '#/settings/catalogs')}
      />
    </div>
  {:else if missing && sourceCount === 0}
    <div class="flex-1">
      <EmptyState
        icon="store"
        title="No Catalogs"
        description="No app catalogs are configured. Add one under Settings: any base URL publishing catalog.json (another fjord instance's /catalog works)."
        actionLabel="Catalog settings"
        secondaryLabel="Retry"
        on:action={() => (location.hash = '#/settings/catalogs')}
        on:secondary={loadCatalog}
      />
    </div>
  {:else if missing && enabledCount === 0}
    <div class="flex-1">
      <EmptyState
        icon="store"
        title="No catalogs are turned on"
        description="Every catalog is switched off, so the store has nothing to show. Turn one on in Settings."
        actionLabel="Catalog settings"
        secondaryLabel="Retry"
        on:action={() => (location.hash = '#/settings/catalogs')}
        on:secondary={loadCatalog}
      />
    </div>
  {:else if missing}
    <div class="flex-1">
      <EmptyState
        icon="store"
        title="Catalogs Not Fetched Yet"
        description="Catalogs are configured but nothing has been fetched yet."
        actionLabel="Fetch Catalogs"
        secondaryLabel="Catalog settings"
        on:action={refreshCatalog}
        on:secondary={() => (location.hash = '#/settings/catalogs')}
      />
    </div>
  {:else if catalog && filtered.length === 0}
    <div class="flex-1">
      <EmptyState
        icon="search"
        title="No Results Found"
        description={hiddenUnsupported ? `${hiddenUnsupported} matching app${hiddenUnsupported === 1 ? '' : 's'} hidden (not built for ${hostArch}).` : 'Try a different search or category.'}
      />
      {#if hiddenUnsupported}
        <div class="text-center -mt-4"><button on:click={() => (showUnsupported = true)} class="text-xs text-fjord-accent hover:underline">Show them anyway</button></div>
      {/if}
    </div>
  {:else if catalog}
    {#if hiddenUnsupported || showUnsupported}
      <p class="text-xs text-fjord-fg-dim mb-3">
        {#if showUnsupported}
          Showing apps not built for <span class="font-mono">{hostArch}</span> too; they can't be installed here.
          <button on:click={() => (showUnsupported = false)} class="ml-1 text-fjord-accent hover:underline">Hide</button>
        {:else}
          {hiddenUnsupported} app{hiddenUnsupported === 1 ? '' : 's'} hidden (not built for <span class="font-mono">{hostArch}</span>).
          <button on:click={() => (showUnsupported = true)} class="ml-1 text-fjord-accent hover:underline">Show</button>
        {/if}
      </p>
    {/if}
    {#if view === 'list'}
      <div class="bg-fjord-card border border-fjord-border rounded-xl divide-y divide-fjord-border overflow-y-auto mb-8">
        {#each filtered as app}
          <div
            role="button"
            tabindex="0"
            class="flex items-center gap-4 px-4 py-3 hover:bg-fjord-inset focus:outline-none focus:bg-fjord-inset transition-colors cursor-pointer group"
            on:click={() => (detailApp = app)}
            on:keydown={(e) => { if (e.target === e.currentTarget && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); detailApp = app; } }}
          >
            <div class="relative shrink-0">
              <div class="w-9 h-9 rounded-lg bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden">
                {#if app.icon && !brokenIcons[app.icon]}
                  <img src={app.icon} alt={app.name} class="w-6 h-6 object-contain" on:error={() => markIconBroken(app.icon)} />
                {:else}
                  <span class="w-full h-full flex items-center justify-center text-sm font-bold tracking-tight text-white" style="background:{tile(app.name)}">{initial(app.name)}</span>
                {/if}
              </div>
              {#if app.catalog_icon}
                <div
                  class="absolute -bottom-1 -right-1 w-4 h-4 rounded bg-fjord-card border border-fjord-border flex items-center justify-center overflow-hidden shadow"
                  title={(app.sources?.length ?? 1) > 1 ? `${app.sources?.map((s) => s.catalog_name).join(', ')} (pick one when installing)` : `From ${app.catalog_name}`}
                >
                  <img src={app.catalog_icon} alt={app.catalog_name} class="w-3 h-3 object-contain" />
                </div>
              {/if}
            </div>
            <div class="w-48 shrink-0 min-w-0">
              <div class="flex items-center gap-1.5">
                <span class="font-semibold text-sm text-fjord-fg group-hover:text-fjord-accent transition-colors truncate">{app.name}</span>
                {#if app.class === 'stack'}
                  <span class="shrink-0 text-[10px] font-medium bg-fjord-accent/20 text-fjord-accent px-1.5 py-0.5 rounded" title="Multi-service stack">Stack</span>
                {/if}
                {#if isAppInstalled(app.id, stackIds)}
                  <span class="shrink-0 text-[10px] font-medium bg-fjord-success/15 text-fjord-success px-1.5 py-0.5 rounded">Installed</span>
                {/if}
              </div>
              <div class="flex items-center gap-1.5 mt-0.5">
                <span class="text-[11px] text-fjord-accent font-medium truncate">{app.category}</span>
                {#if (app.sources?.length ?? 1) > 1}
                  <span class="text-[10px] font-medium px-1 py-0.2 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-muted">{app.sources?.length} catalogs</span>
                {:else if multiCatalog && app.catalog_name}
                  <span class="text-[10px] font-medium px-1 py-0.2 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-muted">{app.catalog_name}</span>
                {/if}
                {#if isLinuxCompat(app)}
                  <LinuxulatorBadge compact />
                {/if}
              </div>
            </div>
            <p class="flex-1 min-w-0 text-xs text-fjord-fg-muted truncate hidden md:block">{app.description || (app.parts?.length ? partLabels(app.name, app.parts).join(', ') : '')}</p>
            {#if ver(app.version)}
              <span class="text-xs font-mono text-fjord-fg-muted shrink-0 hidden sm:inline" title={ver(app.version)}>{ver(app.version)}</span>
            {/if}
            {#if !supported(app)}
              <span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-warning/10 border border-fjord-warning/30 text-fjord-warning shrink-0" title="Image is built for {(app.architectures || []).join(', ')}; this host is {hostArch}">{(app.architectures || []).join('/')} only</span>
            {/if}
            <div class="ml-auto flex items-center gap-2 shrink-0">
              {#if isAppInstalled(app.id, stackIds)}
                <button
                  type="button"
                  on:click|stopPropagation={() => dispatch('open', app.id)}
                  class="px-3 py-1 rounded-md text-xs font-medium bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent/50 transition-colors"
                >Open</button>
              {/if}
              <button
                on:click|stopPropagation={() => (installingApp = app)}
                disabled={!supported(app)}
                title={supported(app) ? '' : `Not built for ${hostArch}`}
                class="bg-fjord-border hover:bg-fjord-accent hover:text-white transition-all px-3 py-1 rounded-md text-xs font-medium shadow-sm disabled:opacity-40 disabled:hover:bg-fjord-border disabled:hover:text-inherit">
                Install…
              </button>
            </div>
          </div>
        {/each}
      </div>
    {:else}
    <!-- columns from the available width, not the viewport: the sidebar eats a third of it -->
    <div class="grid grid-cols-[repeat(auto-fill,minmax(min(100%,320px),1fr))] gap-4 md:gap-6 overflow-y-auto pb-8 md:pr-2">
      {#each filtered as app}
        <!-- A card is a button to its details, with real buttons inside it
             (Install), so it cannot be a <button>: a role and a key handler
             make it one for the keyboard. -->
        <div
          role="button"
          tabindex="0"
          class="bg-fjord-card border border-fjord-border rounded-xl p-6 hover:border-fjord-accent/50 focus:outline-none focus:border-fjord-accent transition-colors flex flex-col group relative cursor-pointer"
          on:click={() => (detailApp = app)}
          on:keydown={(e) => { if (e.target === e.currentTarget && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); detailApp = app; } }}
        >
            <div class="flex items-start gap-4 mb-4">
                <div class="relative shrink-0">
                    <div class="w-12 h-12 rounded-lg bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden">
                        {#if app.icon && !brokenIcons[app.icon]}
                            <img src={app.icon} alt={app.name} class="w-8 h-8 object-contain" on:error={() => markIconBroken(app.icon)} />
                        {:else}
                            <span class="w-full h-full flex items-center justify-center text-base font-bold tracking-tight text-white" style="background:{tile(app.name)}">{initial(app.name)}</span>
                        {/if}
                    </div>
                    {#if app.catalog_icon}
                        <!-- catalog provenance: the source catalog's logo, corner-badged -->
                        <div
                            class="absolute -bottom-1 -right-1 w-5 h-5 rounded-md bg-fjord-card border border-fjord-border flex items-center justify-center overflow-hidden shadow"
                            title={(app.sources?.length ?? 1) > 1 ? `${app.sources?.map((s) => s.catalog_name).join(', ')} (pick one when installing)` : `From ${app.catalog_name}`}
                        >
                            <img src={app.catalog_icon} alt={app.catalog_name} class="w-3.5 h-3.5 object-contain" />
                        </div>
                    {/if}
                </div>
                <div class="min-w-0 flex-1">
                    <div class="flex items-center gap-1.5 flex-wrap">
                      <h3 class="text-xl font-bold text-fjord-fg break-words leading-tight group-hover:text-fjord-accent transition-colors">{app.name}</h3>
                      {#if app.class === 'stack'}
                        <span class="shrink-0 text-[10px] font-medium bg-fjord-accent/20 text-fjord-accent px-1.5 py-0.5 rounded" title="Multi-service stack">Stack</span>
                      {/if}
                      {#if isAppInstalled(app.id, stackIds)}
                        <span class="shrink-0 text-[10px] font-medium bg-fjord-success/15 text-fjord-success px-1.5 py-0.5 rounded">Installed</span>
                      {/if}
                    </div>
                    <p class="text-xs text-fjord-accent font-medium mt-0.5">{app.category}</p>
                    <div class="flex flex-wrap items-center gap-1 mt-1">
                      {#if (app.sources?.length ?? 1) > 1}
                        <span class="inline-block text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-muted" title="Available from {app.sources?.map((s) => s.catalog_name).join(', ')} (pick one when installing)">{app.sources?.length} catalogs</span>
                      {:else if multiCatalog && app.catalog_name}
                        <span class="inline-block text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-muted" title="From the {app.catalog_name} catalog">{app.catalog_name}</span>
                      {/if}
                      {#if isLinuxCompat(app)}
                        <LinuxulatorBadge compact />
                      {/if}
                    </div>
                </div>
            </div>
            {#if app.description}
                <p class="text-xs text-fjord-fg-muted leading-relaxed line-clamp-2 mb-2">{app.description}</p>
            {/if}
            {#if app.parts?.length}
                <p class="text-[11px] font-mono text-fjord-fg-dim truncate mb-2">{partLabels(app.name, app.parts).join(', ')}</p>
            {/if}

            <div class="mt-auto pt-4 border-t border-fjord-border/50 flex justify-between items-center gap-2">
                {#if ver(app.version)}<span class="text-xs font-mono text-fjord-fg-muted truncate min-w-0" title={ver(app.version)}>{ver(app.version)}</span>{/if}
                {#if !supported(app)}
                    <span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-warning/10 border border-fjord-warning/30 text-fjord-warning" title="Image is built for {(app.architectures || []).join(', ')}; this host is {hostArch}">{(app.architectures || []).join('/')} only</span>
                {/if}
                <div class="ml-auto flex items-center gap-2 shrink-0">
                  {#if isAppInstalled(app.id, stackIds)}
                    <button
                      type="button"
                      on:click|stopPropagation={() => dispatch('open', app.id)}
                      class="px-3 py-1.5 rounded-md text-sm font-medium bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent/50 transition-colors"
                    >Open</button>
                  {/if}
                  <button
                      on:click|stopPropagation={() => (installingApp = app)}
                      disabled={!supported(app)}
                      title={supported(app) ? '' : `Not built for ${hostArch}`}
                      class="bg-fjord-border hover:bg-fjord-accent hover:text-white transition-all px-4 py-1.5 rounded-md text-sm font-medium shadow-sm disabled:opacity-40 disabled:hover:bg-fjord-border disabled:hover:text-inherit">
                      Install…
                  </button>
                </div>
            </div>
        </div>
      {/each}
    </div>
    {/if}
  {/if}

  {#if detailApp}
    <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
    <div
      class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-40 p-4"
      on:click|self={() => (detailApp = null)}
      role="dialog"
      aria-modal="true"
      aria-label={detailApp.name}
      tabindex="-1"
    >
      <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-xl p-7">
        <div class="flex items-start gap-5">
          <div class="w-16 h-16 rounded-xl bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden shrink-0">
            {#if detailApp.icon && !brokenIcons[detailApp.icon]}
              <img src={detailApp.icon} alt={detailApp.name} class="w-11 h-11 object-contain" on:error={() => markIconBroken(detailApp?.icon)} />
            {:else}
              <span class="w-full h-full flex items-center justify-center text-xl font-bold tracking-tight text-white" style="background:{tile(detailApp.name)}">{initial(detailApp.name)}</span>
            {/if}
          </div>
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <h3 class="text-2xl font-bold text-fjord-fg truncate">{detailApp.name}</h3>
              {#if detailApp.class === 'stack'}
                <span class="shrink-0 text-[11px] font-medium bg-fjord-accent/20 text-fjord-accent px-1.5 py-0.5 rounded" title="Multi-service stack">Stack</span>
              {/if}
              {#if isAppInstalled(detailApp.id, stackIds)}
                <span class="shrink-0 text-[11px] font-medium bg-fjord-success/15 text-fjord-success px-1.5 py-0.5 rounded">Installed</span>
              {/if}
              {#if isLinuxCompat(detailApp)}
                <LinuxulatorBadge />
              {/if}
            </div>
            <p class="text-sm text-fjord-accent font-medium">{detailApp.category}{ver(detailApp.version) ? ` · ${ver(detailApp.version)}` : ''}</p>
            {#if detailApp.image}
              <p class="text-xs font-mono text-fjord-fg-dim mt-1 truncate">{detailApp.image}</p>
            {/if}
          </div>
          <button
            on:click={() => (detailApp = null)}
            aria-label="Close"
            title="Close"
            class="p-1.5 rounded-full text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border shrink-0"
            ><Icon name="close" size={16} /></button
          >
        </div>

        {#if detailApp.description}
          <p class="text-sm text-fjord-fg-secondary leading-relaxed mt-5">{detailApp.description}</p>
        {/if}

        {#if detailApp.parts?.length}
          <div class="mt-4 flex flex-wrap gap-1.5">
            {#each detailApp.parts as p}
              <span class="text-xs font-mono px-2 py-1 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-secondary" title={p.image}>{p.name}</span>
            {/each}
          </div>
        {/if}

        {#if detailApp.variants?.length > 1}
          <div class="mt-5">
            <div class="text-xs font-semibold text-fjord-fg-dim mb-1.5">Builds</div>
            <div class="flex flex-wrap gap-1.5">
              {#each flatChoices(variantChoices(detailApp.variants, {})) as c}
                <span title={c.desc || undefined} class="text-xs px-2 py-1 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-secondary">{c.text}</span>
              {/each}
            </div>
          </div>
        {/if}

        <div class="flex items-center flex-wrap gap-3 mt-6 pt-5 border-t border-fjord-border">
          {#if safeHttpUrl(detailApp.web_url)}
            <a
              href={safeHttpUrl(detailApp.web_url)}
              target="_blank"
              rel="noreferrer"
              class="flex items-center gap-1 text-sm text-fjord-accent hover:underline"
              >Website <Icon name="external" size={12} /></a
            >
          {/if}
          {#if safeHttpUrl(detailApp.upstream_url)}
            <a
              href={safeHttpUrl(detailApp.upstream_url)}
              target="_blank"
              rel="noreferrer"
              class="flex items-center gap-1 text-sm text-fjord-accent hover:underline"
              >Source <Icon name="external" size={12} /></a
            >
          {/if}
          <div class="flex-1"></div>
          {#if !supported(detailApp)}
            <span class="text-xs font-medium px-2 py-1 rounded bg-fjord-warning/10 border border-fjord-warning/30 text-fjord-warning" title="Image is built for {(detailApp.architectures || []).join(', ')}; this host is {hostArch}">Not built for {hostArch} ({(detailApp.architectures || []).join('/')} only)</span>
          {/if}
          {#if isAppInstalled(detailApp.id, stackIds)}
            <button
              type="button"
              on:click={() => { const id = detailApp?.id; detailApp = null; if (id) dispatch('open', id); }}
              class="px-4 py-2 rounded-md text-sm font-medium bg-fjord-bg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent/50 transition-colors"
            >Open</button>
          {/if}
          <button
            on:click={() => { installingApp = detailApp; detailApp = null; }}
            disabled={!supported(detailApp)}
            title={supported(detailApp) ? '' : `Not built for ${hostArch}`}
            class="bg-fjord-accent hover:bg-fjord-accent-hover text-white px-6 py-2 rounded-md font-medium shadow-lg disabled:opacity-40 disabled:hover:bg-fjord-accent disabled:cursor-not-allowed">Install…</button>
        </div>
      </div>
    </div>
  {/if}

  {#if installingApp}
    <InstallWizard
      sources={installingApp.sources ?? [{ catalog: installingApp.catalog ?? '', catalog_name: installingApp.catalog_name ?? '', manifest_url: installingApp.manifest_url, version: installingApp.version, os: installingApp.os, variants: installingApp.variants }]}
      appName={installingApp.name}
      appId={installingApp.id}
      appIcon={installingApp.icon || ''}
      appClass={installingApp.class}
      initialName={installName}
      busy={installBusy}
      submitError={installError}
      {stackIds}
      on:close={() => { installingApp = null; installBusy = false; installError = ''; }}
      on:deploy={handleDeploy}
    />
  {/if}
</div>
