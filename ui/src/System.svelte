<script lang="ts">
  import { isoDate, isoDateTime } from './when';
  import { installAgain, type Leftover } from './keptData';
  import { createEventDispatcher, onDestroy, onMount } from 'svelte';
  import NetworkBackend from './NetworkBackend.svelte';
  import Icon from './Icon.svelte';
  import Banner from './Banner.svelte';
  import { pickActiveBanner, type QueueEntry } from './bannerQueue';
  import Spinner from './Spinner.svelte';
  import HistoryList from './HistoryList.svelte';
  import EmptyState from './EmptyState.svelte';
  import InstallCheckButton from './InstallCheckButton.svelte';
  import FixSnippet from './FixSnippet.svelte';
  import { toast } from './toast';
  import { browserZone } from './setupPlan';

  type CheckResult = {
    id: string;
    name: string;
    status: 'ok' | 'warn' | 'fail' | 'unknown';
    detail?: string;
    why?: string;
    fix?: string;
    installable?: boolean;
    action?: string;
  };
  type Report = {
    os: string;
    mode: string;
    canInstall: boolean;
    checks: CheckResult[];
    muted?: string[];
  };

  export let tab: 'checks' | 'cleanup' | 'history' = 'checks';
  const dispatch = createEventDispatcher<{ tab: 'checks' | 'cleanup' | 'history' }>();
  let activeTab: 'checks' | 'cleanup' | 'history' = tab;
  $: activeTab = tab;
  function selectTab(t: 'checks' | 'cleanup' | 'history') {
    activeTab = t;
    dispatch('tab', t);
  }

  let report: Report | null = null;
  let engineName = '';
  let netBackend: { backend?: string; note?: string } | null = null;
  let loading = true;
  let error = '';

  async function unmute(id: string) {
    const res = await fetch('/api/conditions/mute', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ id, muted: false }),
    }).catch(() => null);
    if (!res?.ok) {
      toast('Could not turn the banner back on', { kind: 'error' });
      return;
    }
    if (report) report = { ...report, muted: (report.muted ?? []).filter((m) => m !== id) };
  }

  async function load() {
    loading = true;
    error = '';
    try {
      const [setupRes, netRes] = await Promise.all([
        fetch(`/api/setup?tz=${encodeURIComponent(browserZone())}`),
        fetch('/api/system/netavark').catch(() => null),
      ]);
      if (!setupRes.ok) throw new Error(await setupRes.text());
      report = await setupRes.json();
      netBackend = netRes?.ok ? await netRes.json() : null;
    } catch (e: any) {
      error = e.message || 'Failed to load system report';
    } finally {
      loading = false;
    }
  }

  // ---- storage cleanup (prune) ----
  // Per engine: the default engine is preselected; the picker appears when more
  // than one is enabled. Each engine reports which categories it can prune.
  type DiskVolumeItem = {
    name: string;
    anonymous?: boolean;
    project?: string;
    mountpoint?: string;
    createdAt?: string;
    sizeBytes?: number;
    sizeMore?: boolean;
    empty?: boolean;
    entries?: string[];
    entryCount?: number;
  };
  type DiskRow = {
    type: string;
    total: number;
    active: number;
    size: string;
    reclaimable: string;
    rawReclaimable: number;
    note?: string;
    items?: string[];
    volumes?: DiskVolumeItem[];
  };
  type Caps = { containers: boolean; images: boolean; allImages: boolean; volumes: boolean; networks: boolean; build: boolean };
  const emptyCaps: Caps = { containers: false, images: false, allImages: false, volumes: false, networks: false, build: false };
  let df: DiskRow[] = [];
  let caps: Caps = { ...emptyCaps };
  let pruneEngines: string[] = [];
  let pruneEngine = '';
  let pruneOpts = { containers: true, images: true, allImages: false, volumes: false, networks: false, build: false };
  let expandedPrune: Record<string, boolean> = {};
  let pruning = false;
  let pruneError = '';
  let pruneRunningEngine = '';
  let maintPoll: ReturnType<typeof setInterval> | null = null;
  let confirmPrune = false;
  let dfLoading = false;
  let dfError = '';
  let dfSeq = 0;

  function engineDisplayName(name: string): string {
    if (name === 'podman') return 'Podman';
    if (name === 'appjail') return 'AppJail';
    return name;
  }

  function isDigitsOnly(s: string): boolean {
    return /^[0-9]+$/.test(s.trim());
  }

  function toggleImagesPrune(checked: boolean) {
    pruneOpts.images = checked;
    if (!checked) pruneOpts.allImages = false;
  }

  function toggleAllImagesPrune(checked: boolean) {
    pruneOpts.allImages = checked;
    if (checked && caps.images) pruneOpts.images = true;
  }

  function togglePruneList(key: string) {
    expandedPrune = { ...expandedPrune, [key]: !expandedPrune[key] };
  }
  async function loadDf(refresh = false) {
    const seq = ++dfSeq;
    const reqEngine = pruneEngine;
    dfLoading = true;
    dfError = '';
    const params = new URLSearchParams();
    if (reqEngine) params.set('engine', reqEngine);
    if (refresh) params.set('refresh', '1');
    const qs = params.toString();
    try {
      const r = await fetch('/api/maintenance/df' + (qs ? `?${qs}` : ''), {
        cache: 'no-store',
      });
      if (seq !== dfSeq) return;
      if (!r.ok) {
        df = [];
        caps = { ...emptyCaps };
        dfError = (await r.text()).trim() || `HTTP ${r.status}`;
      } else {
        const d = await r.json();
        if (seq !== dfSeq) return;
        df = d.rows || [];
        caps = d.capabilities || { ...emptyCaps };
        if (!pruneEngine) pruneEngine = d.engine || '';
      }
    } catch (e: any) {
      if (seq !== dfSeq) return;
      df = [];
      caps = { ...emptyCaps };
      dfError = e?.message || 'Could not measure disk usage';
    }
    if (seq === dfSeq) dfLoading = false;
  }
  async function loadPruneEngines() {
    try {
      const r = await fetch('/api/engine');
      if (r.ok) {
        const d = await r.json();
        engineName = d.default || '';
        pruneEngines = (d.engines || []).filter((e: any) => e.enabled).map((e: any) => e.name);
      }
    } catch {}
  }
  async function pickPruneEngine(name: string) {
    if (pruneEngine !== name) {
      df = [];
      caps = { ...emptyCaps };
      dfError = '';
      pruneError = '';
    }
    pruneEngine = name;
    confirmPrune = false;
    expandedPrune = {};
    await loadDf();
  }
  function stopMaintPoll() {
    if (maintPoll) {
      clearInterval(maintPoll);
      maintPoll = null;
    }
  }
  function startMaintPoll() {
    if (maintPoll) return;
    maintPoll = setInterval(() => {
      loadMaintenanceStatus();
    }, 2000);
  }
  async function loadMaintenanceStatus() {
    const wasPruning = pruning;
    try {
      const r = await fetch('/api/maintenance/status', { cache: 'no-store' });
      if (!r.ok) return;
      const d: { pruning?: boolean; pruneEngine?: string; deleting?: string[] } = await r.json();
      const serverPruning = !!d.pruning;
      const serverDeleting = d.deleting || [];
      pruning = serverPruning;
      pruneRunningEngine = d.pruneEngine || '';
      if (serverDeleting.length > 0 || removingLeftovers.size > 0) {
        const next = new Set([...localRemovingLeftovers, ...serverDeleting]);
        const serverDone = [...removingLeftovers].some((p) => !localRemovingLeftovers.has(p) && !serverDeleting.includes(p));
        removingLeftovers = next;
        if (serverDone && !serverPruning) {
          loadLeftovers();
        }
      }
      if (serverPruning || serverDeleting.length > 0) {
        startMaintPoll();
      } else {
        stopMaintPoll();
        if (wasPruning) {
          loadDf(true);
          loadLeftovers();
        }
      }
    } catch {}
  }

  async function runPrune() {
    confirmPrune = false;
    pruneError = '';
    pruning = true;
    pruneRunningEngine = pruneEngine;
    startMaintPoll();
    try {
      const payload = {
        engine: pruneEngine,
        containers: caps.containers && pruneOpts.containers,
        images: caps.images && pruneOpts.images,
        allImages: caps.allImages && pruneOpts.allImages,
        volumes: caps.volumes && pruneOpts.volumes,
        networks: caps.networks && pruneOpts.networks,
        build: caps.build && pruneOpts.build,
      };
      const r = await fetch('/api/maintenance/prune', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      const rep = await r.json();
      toast(rep.reclaimed ? `Reclaimed ${rep.reclaimed}` : 'Cleanup complete', { kind: 'success' });
      await Promise.all([loadDf(true), loadLeftovers()]);
    } catch (e: any) {
      pruneError = e.message || 'Cleanup failed';
      toast(pruneError, { kind: 'error' });
    } finally {
      pruning = false;
      pruneRunningEngine = '';
      loadMaintenanceStatus();
    }
  }
  $: imgRow = df.find((r) => r.type.toLowerCase() === 'images') || null;
  $: ctrRow = df.find((r) => r.type.toLowerCase() === 'containers') || null;
  $: netRow = df.find((r) => r.type.toLowerCase() === 'networks') || null;
  $: volRow = df.find((r) => r.type.toLowerCase() === 'local volumes') || null;
  $: volDetails = volRow?.volumes ?? [];
  $: allUnusedVolumesEmptyAnon = volDetails.length > 0 && volDetails.every((v) => v.anonymous && v.empty);
  $: volumesHaveDataRisk = (volRow?.rawReclaimable ?? 0) > 0 && !allUnusedVolumesEmptyAnon;
  $: buildRow = df.find((r) => r.type.toLowerCase() === 'build containers') || null;
  $: hasAnyPruneCap = caps.containers || caps.images || caps.allImages || caps.volumes || caps.networks || caps.build;
  $: imagesSelected = (caps.images && pruneOpts.images) || (caps.allImages && pruneOpts.allImages);
  $: volumesSelected = caps.volumes && pruneOpts.volumes;
  $: riskyVolumesSelected = volumesSelected && volumesHaveDataRisk;
  $: selectedPruneCount =
    (imagesSelected ? 1 : 0) +
    (caps.containers && pruneOpts.containers ? 1 : 0) +
    (caps.networks && pruneOpts.networks ? 1 : 0) +
    (caps.build && pruneOpts.build ? 1 : 0) +
    (volumesSelected ? 1 : 0);
  $: anyPrune = selectedPruneCount > 0;

  // ---- left-over app data ----
  // Folders in the app-data locations that no stack and no container uses:
  // what deleting a stack left behind. Removed one at a time, two clicks each.
  type Leftovers = { folders: Leftover[]; unchecked?: string[] };
  let leftovers: Leftovers | null = null;
  let leftoversError = '';
  let confirmLeftover = '';
  let removingLeftovers = new Set<string>();
  let localRemovingLeftovers = new Set<string>();
  async function loadLeftovers() {
    leftoversError = '';
    try {
      const r = await fetch('/api/maintenance/leftovers');
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      const data: Leftovers = await r.json();
      leftovers = data;
    } catch (e: any) {
      leftoversError = e.message;
    }
  }
  async function removeLeftover(path: string) {
    if (removingLeftovers.has(path)) return;
    confirmLeftover = '';
    localRemovingLeftovers = new Set([...localRemovingLeftovers, path]);
    removingLeftovers = new Set([...removingLeftovers, path]);
    try {
      const r = await fetch('/api/maintenance/leftovers', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ path }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      if (leftovers) {
        leftovers = { ...leftovers, folders: leftovers.folders.filter((f) => f.path !== path) };
      }
      toast(`Removed ${path}`, { kind: 'success' });
    } catch (e: any) {
      toast(`Could not remove ${path}: ${e.message}`, { kind: 'error' });
    } finally {
      const localDone = new Set(localRemovingLeftovers);
      localDone.delete(path);
      localRemovingLeftovers = localDone;
      const done = new Set(removingLeftovers);
      done.delete(path);
      removingLeftovers = done;
    }
  }
  // The App Store opens its install wizard for the app, under the name the
  // data is filed under, and the wizard finds the data there.
  function installOnKept(f: Leftover) {
    if (!f.appId) return;
    installAgain.set({ appId: f.appId, name: f.name || f.appId, catalog: f.catalog });
    location.hash = '#/store';
  }
  const fmtBytes = (n: number) =>
    n < 1024 ? `${n} B` : n < 1024 ** 2 ? `${(n / 1024).toFixed(0)} KB` : n < 1024 ** 3 ? `${(n / 1024 ** 2).toFixed(1)} MB` : `${(n / 1024 ** 3).toFixed(1)} GB`;
  $: leftoverTotal = (leftovers?.folders ?? []).reduce((a, f) => a + f.bytes, 0);

  // What fjord changed on the host with nobody asking (for example when
  // podman moved to another network backend), shown until dismissed.
  type HostNotice = { id: string; at: string; title: string; lines: string[] };
  let notices: HostNotice[] = [];
  let selectedNoticeId: string | null = null;
  $: hostNoticeQueue = notices.map((n): QueueEntry => ({
    id: n.id,
    title: n.title,
    tone: 'info',
    subtitle: isoDateTime(n.at),
  }));
  $: activeHostNotice = pickActiveBanner(notices, selectedNoticeId);
  $: if (selectedNoticeId && !notices.some((n) => n.id === selectedNoticeId)) {
    selectedNoticeId = null;
  }
  async function loadNotices() {
    try {
      const r = await fetch('/api/host-notices');
      notices = r.ok ? ((await r.json()) ?? []) : [];
    } catch {
      notices = [];
    }
  }
  async function dismissNotice(id: string) {
    await fetch(`/api/host-notices/${encodeURIComponent(id)}`, { method: 'DELETE' });
    notices = notices.filter((n) => n.id !== id);
  }

  let mounted = false;
  let checksLoaded = false;
  let cleanupLoaded = false;
  $: if (mounted && activeTab === 'checks' && !checksLoaded) {
    checksLoaded = true;
    load();
  }
  $: if (mounted && activeTab === 'cleanup' && !cleanupLoaded) {
    cleanupLoaded = true;
    loadMaintenanceStatus();
    loadDf();
    loadPruneEngines();
    loadLeftovers();
  }

  onMount(() => {
    mounted = true;
    loadNotices();
  });
  onDestroy(() => {
    stopMaintPoll();
  });

  const STATUS = {
    ok: { icon: 'check', cls: 'text-fjord-success', label: 'OK' },
    warn: { icon: 'alert', cls: 'text-fjord-warning', label: 'Warning' },
    fail: { icon: 'alert', cls: 'text-fjord-danger', label: 'Failed' },
    unknown: { icon: 'alert', cls: 'text-fjord-fg-dim', label: 'Unverified' },
  } as const;

  // Passing checks fold into one row; only the ones that need the person
  // are listed in full.
  $: attention = report?.checks.filter((c) => c.status !== 'ok') ?? [];
  $: passing = report?.checks.filter((c) => c.status === 'ok') ?? [];
  let showPassing = false;
  // The passing check whose explanation is open; one at a time.
  let openWhy = '';
</script>

<div class="flex flex-col h-full">
  <div class="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3 mb-4 shrink-0">
    <div class="min-w-0">
      <h2 class="text-2xl font-bold text-fjord-fg">System</h2>
      <p class="text-sm text-fjord-fg-dim">Host readiness, disk cleanup, and activity across all apps.</p>
    </div>
    {#if activeTab === 'checks'}
      <button
        on:click={load}
        class="self-start sm:self-center shrink-0 whitespace-nowrap flex items-center gap-2 bg-fjord-card hover:bg-fjord-border border border-fjord-border text-fjord-fg-secondary font-medium py-2 px-4 rounded-lg text-sm"
        ><Icon name="refresh" size={14} /> Re-check</button
      >
    {:else if activeTab === 'cleanup'}
      <button
        on:click={() => {
          loadDf(true);
          loadLeftovers();
        }}
        class="self-start sm:self-center shrink-0 whitespace-nowrap flex items-center gap-2 bg-fjord-card hover:bg-fjord-border border border-fjord-border text-fjord-fg-secondary font-medium py-2 px-4 rounded-lg text-sm"
        ><Icon name="refresh" size={14} /> Refresh</button
      >
    {/if}
  </div>

  <div class="flex-1 overflow-y-auto">
    {#if activeHostNotice}
      <div class="mb-4 max-w-3xl">
        <Banner
          tone="info"
          icon="alert"
          title={activeHostNotice.title}
          meta={isoDateTime(activeHostNotice.at)}
          queue={hostNoticeQueue}
          activeId={activeHostNotice.id}
          data-testid="host-notice"
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <div slot="body">
            <div class="flex items-center gap-2 flex-wrap">
              <span class="font-semibold text-fjord-fg">{activeHostNotice.title}</span>
              <span class="text-xs text-fjord-fg-dim">{isoDateTime(activeHostNotice.at)}</span>
            </div>
            {#if activeHostNotice.lines?.length}
              <ul class="mt-1.5 list-disc pl-5 text-xs text-fjord-fg-secondary space-y-1 max-w-prose">
                {#each activeHostNotice.lines as line}
                  <li>{line}</li>
                {/each}
              </ul>
            {/if}
          </div>
          <div slot="actions" class="flex items-center gap-1.5">
            <button
              type="button"
              on:click={() => dismissNotice(activeHostNotice.id)}
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-secondary border border-fjord-border hover:bg-fjord-border/40 transition-colors"
              >Dismiss</button
            >
          </div>
        </Banner>
      </div>
    {/if}
    <div role="tablist" aria-label="System sections" class="flex gap-1 mb-5 border-b border-fjord-border max-w-3xl">
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'checks'}
        on:click={() => selectTab('checks')}
        class="px-4 py-2 text-sm font-medium -mb-px border-b-2 transition-colors flex items-center gap-1.5 {activeTab === 'checks'
          ? 'border-fjord-accent text-fjord-fg'
          : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}"
      >
        Checks
        {#if attention.length > 0}
          <span class="rounded-full bg-fjord-warning/20 text-fjord-warning px-1.5 py-0.25 text-[11px] font-semibold">{attention.length}</span>
        {/if}
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'cleanup'}
        on:click={() => selectTab('cleanup')}
        class="px-4 py-2 text-sm font-medium -mb-px border-b-2 transition-colors flex items-center gap-1.5 {activeTab === 'cleanup'
          ? 'border-fjord-accent text-fjord-fg'
          : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}"
      >
        Cleanup
        {#if (leftovers?.folders?.length ?? 0) > 0}
          <span class="rounded-full border border-fjord-border bg-fjord-inset text-fjord-fg-muted px-1.5 py-0.25 text-[11px] font-medium">{leftovers?.folders?.length}</span>
        {/if}
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'history'}
        on:click={() => selectTab('history')}
        class="px-4 py-2 text-sm font-medium -mb-px border-b-2 transition-colors {activeTab === 'history'
          ? 'border-fjord-accent text-fjord-fg'
          : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">History</button
      >
    </div>

    {#if activeTab === 'checks'}
    {#if loading}
      <div class="flex items-center gap-3 text-fjord-fg-dim text-sm"><Spinner size={18} /> Running checks…</div>
    {:else if error}
      <EmptyState icon="alert" title="System Report Unavailable" description={error} />
    {:else if report}
      {#if report.mode === 'container'}
        <p class="text-xs text-fjord-fg-muted mb-3 max-w-3xl">
          Running in a container. Fixes below are commands to run on the host.
        </p>
      {/if}
      <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border max-w-3xl">
        {#each attention as c (c.id)}
          <div class="px-4 py-3" data-check={c.id}>
            <div class="flex items-center gap-3">
              <div class="shrink-0 {STATUS[c.status].cls}" title={STATUS[c.status].label}>
                <Icon name={STATUS[c.status].icon} size={18} />
              </div>
              <div class="min-w-0 flex-1">
                <span class="text-sm font-medium text-fjord-fg">{c.name}</span>
                {#if c.detail}
                  <div class="text-xs text-fjord-fg-dim font-mono break-words mt-0.5">{c.detail}</div>
                {/if}
                {#if c.why}
                  <div class="text-xs text-fjord-fg-dim mt-0.5 max-w-prose">{c.why}</div>
                {/if}
              </div>
              {#if report?.muted?.includes(c.id)}
                <button
                  type="button"
                  data-unmute={c.id}
                  on:click={() => unmute(c.id)}
                  class="shrink-0 px-2 py-1 rounded-md text-xs text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border hover:border-fjord-neutral"
                  title="Its banner is turned off">Show its banner again</button
                >
              {/if}
              {#if c.installable}<InstallCheckButton id={c.id} name={c.name} label={c.action && !c.action.startsWith('Install') ? c.action : 'Install'} busyLabel={c.action && !c.action.startsWith('Install') ? 'Working…' : 'Installing…'} on:installed={load} />{/if}
              <span class="shrink-0 text-[11px] font-semibold uppercase tracking-wide {STATUS[c.status].cls}">{STATUS[c.status].label}</span>
            </div>
            {#if c.fix}
              <div class="mt-2 ml-[30px]"><FixSnippet fix={c.fix} /></div>
            {/if}
          </div>
        {/each}
        {#if passing.length}
          <button
            type="button"
            data-checks-passing
            aria-expanded={showPassing}
            on:click={() => (showPassing = !showPassing)}
            class="w-full flex items-center gap-3 px-4 py-3 text-left hover:bg-fjord-card"
          >
            <span class="shrink-0 text-fjord-success"><Icon name="check" size={18} /></span>
            <span class="flex-1 text-sm font-medium text-fjord-fg"
              >{#if attention.length}{passing.length} other check{passing.length === 1 ? '' : 's'} passing{:else}All {passing.length} checks passing{/if}</span
            >
            <span class="shrink-0 text-fjord-fg-dim"><Icon name={showPassing ? 'chevron-up' : 'chevron-down'} size={16} /></span>
          </button>
          {#if showPassing}
            {#each passing as c (c.id)}
              <div data-check={c.id}>
                <button
                  type="button"
                  disabled={!c.why}
                  aria-expanded={c.why ? openWhy === c.id : undefined}
                  on:click={() => (openWhy = openWhy === c.id ? '' : c.id)}
                  class="w-full flex flex-col sm:flex-row sm:items-baseline gap-x-3 px-4 py-2 pl-[46px] text-left enabled:hover:bg-fjord-card"
                >
                  <span class="sm:shrink-0 text-sm text-fjord-fg-secondary">{c.name}</span>
                  {#if c.detail}
                    <span class="min-w-0 sm:flex-1 sm:text-right text-xs text-fjord-fg-dim font-mono break-words">{c.detail}</span>
                  {/if}
                </button>
                {#if c.why && openWhy === c.id}
                  <p class="px-4 pb-3 pl-[46px] text-xs text-fjord-fg-dim max-w-prose" data-check-why>{c.why}</p>
                {/if}
              </div>
            {/each}
            {#if netBackend?.backend}
              <div data-check="network-backend">
                <button
                  type="button"
                  disabled={!netBackend.note}
                  aria-expanded={netBackend.note ? openWhy === 'network-backend' : undefined}
                  on:click={() => (openWhy = openWhy === 'network-backend' ? '' : 'network-backend')}
                  class="w-full flex flex-col sm:flex-row sm:items-baseline gap-x-3 px-4 py-2 pl-[46px] text-left enabled:hover:bg-fjord-card"
                >
                  <span class="sm:shrink-0 text-sm text-fjord-fg-secondary">Network backend</span>
                  <span class="min-w-0 sm:flex-1 sm:text-right text-xs text-fjord-fg-dim font-mono truncate">detected {netBackend.backend === 'cni' ? 'CNI' : netBackend.backend}</span>
                </button>
                {#if netBackend.note && openWhy === 'network-backend'}
                  <p class="px-4 pb-3 pl-[46px] text-xs text-fjord-fg-dim max-w-prose" data-check-why>{netBackend.note}</p>
                {/if}
              </div>
            {/if}
          {/if}
        {/if}
      </div>

      <NetworkBackend />
    {/if}
    {/if}

    {#if activeTab === 'cleanup'}
      <!-- Storage cleanup (prune) -->
      <div class="max-w-2xl">
        <div class="flex flex-wrap items-start justify-between gap-3 mb-3">
          <div>
            <h3 class="text-sm font-semibold text-fjord-fg-secondary uppercase tracking-wide mb-1">Storage cleanup</h3>
            <p class="text-xs text-fjord-fg-dim max-w-prose">
              Reclaim disk space from unused resources on this host.
            </p>
          </div>
          <div class="flex items-center gap-2">
            {#if pruneEngines.length > 1}
              <div class="inline-flex items-center rounded-lg border border-fjord-border bg-fjord-bg p-0.5" role="group" aria-label="Container engine">
                {#each pruneEngines as e}
                  <button
                    on:click={() => pickPruneEngine(e)}
                    aria-pressed={pruneEngine === e}
                    class="px-3 py-1 rounded-md text-xs font-medium transition-colors flex items-center gap-1.5 {pruneEngine === e
                      ? 'bg-fjord-card text-fjord-fg shadow-sm'
                      : 'text-fjord-fg-muted hover:text-fjord-fg'}"
                  >
                    {engineDisplayName(e)}
                    {#if e === engineName}
                      <span class="text-[10px] font-normal text-fjord-fg-dim">default</span>
                    {/if}
                  </button>
                {/each}
              </div>
            {:else if pruneEngine}
              <span class="text-xs text-fjord-fg-dim">{engineDisplayName(pruneEngine)}</span>
            {/if}
            <button
              on:click={() => loadDf(true)}
              disabled={dfLoading}
              aria-label="Refresh storage usage"
              title="Refresh storage usage"
              class="inline-flex items-center gap-1.5 px-2.5 py-1.5 rounded-lg text-xs font-medium border border-fjord-border bg-fjord-card text-fjord-fg-secondary hover:text-fjord-fg transition-colors disabled:opacity-50"
            >
              <Icon name="refresh" size={13} class={dfLoading ? 'animate-spin' : ''} />
              Refresh
            </button>
          </div>
        </div>

        {#if dfError}
          <p class="text-sm text-fjord-danger mb-3">Could not check storage: {dfError}</p>
        {/if}

        <div class="border border-fjord-border rounded-xl bg-fjord-card overflow-hidden divide-y divide-fjord-border transition-opacity {dfLoading && hasAnyPruneCap ? 'opacity-60' : ''}">
          {#if dfLoading && !hasAnyPruneCap}
            <div class="flex items-center gap-2 px-4 py-5 text-fjord-fg-dim text-sm">
              <Spinner size={14} /> Measuring storage…
            </div>
          {:else if !hasAnyPruneCap}
            <div class="px-4 py-4 text-sm text-fjord-fg-dim">No cleanup options available for this engine.</div>
          {:else}
            {#if caps.images || caps.allImages}
              <div class="px-4 py-3 hover:bg-fjord-bg/40 transition-colors">
                <label class="flex items-start gap-3 cursor-pointer select-none">
                  <input
                    type="checkbox"
                    checked={imagesSelected}
                    on:change={(e) => toggleImagesPrune(e.currentTarget.checked)}
                    disabled={pruning}
                    class="mt-0.5 accent-fjord-accent"
                  />
                  <div class="flex-1 min-w-0">
                    <div class="text-sm font-medium text-fjord-fg">Unused images</div>
                    <div class="text-xs text-fjord-fg-dim mt-0.5">
                      Dangling layers left after updates.{#if imgRow?.note}{' '}{imgRow.note}{/if}
                    </div>
                  </div>
                  {#if imgRow}
                    <div class="shrink-0 text-right">
                      <div class="text-xs font-semibold {imgRow.rawReclaimable > 0 ? 'text-fjord-warning' : 'text-fjord-fg-faint'}">
                        {#if imgRow.rawReclaimable === 0}
                          None
                        {:else}
                          {imgRow.reclaimable}
                        {/if}
                      </div>
                      <div class="text-[11px] text-fjord-fg-dim mt-0.5">
                        <span>{imgRow.active}/{imgRow.total} in use</span>{#if imgRow.size && imgRow.size !== '-'}<span aria-hidden="true"> · </span><span>{imgRow.size}</span>{/if}
                      </div>
                    </div>
                  {/if}
                </label>
                {#if caps.allImages}
                  <label class="mt-2 ml-6 flex items-center gap-2 text-xs text-fjord-fg-secondary cursor-pointer select-none">
                    <input
                      type="checkbox"
                      checked={pruneOpts.allImages}
                      on:change={(e) => toggleAllImagesPrune(e.currentTarget.checked)}
                      disabled={pruning}
                      class="accent-fjord-accent"
                    />
                    Also remove unused tagged images (re-pulled when needed)
                  </label>
                {/if}
                {#if imgRow?.items?.length}
                  <div class="mt-2 ml-6">
                    <button
                      type="button"
                      on:click={() => togglePruneList('images')}
                      class="text-xs text-fjord-accent hover:underline"
                    >
                      {#if expandedPrune.images}
                        Hide list
                      {:else if imgRow.items.length === 1}
                        Show 1 image
                      {:else}
                        Show {imgRow.items.length} images
                      {/if}
                    </button>
                    {#if expandedPrune.images}
                      <ul class="mt-1.5 rounded-lg bg-fjord-bg/60 border border-fjord-border/60 px-2.5 py-1.5 space-y-0.5 font-mono text-[11px] text-fjord-fg-secondary">
                        {#each imgRow.items.slice(0, 10) as item}
                          <li class="truncate" title={item}>{item}</li>
                        {/each}
                        {#if imgRow.items.length > 10}
                          <li class="text-fjord-fg-dim font-sans">+{imgRow.items.length - 10} more</li>
                        {/if}
                      </ul>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}

            {#if caps.containers}
              <div class="px-4 py-3 hover:bg-fjord-bg/40 transition-colors">
                <label class="flex items-start gap-3 cursor-pointer select-none">
                  <input
                    type="checkbox"
                    bind:checked={pruneOpts.containers}
                    disabled={pruning}
                    class="mt-0.5 accent-fjord-accent"
                  />
                  <div class="flex-1 min-w-0">
                    <div class="text-sm font-medium text-fjord-fg">Stopped containers</div>
                    <div class="text-xs text-fjord-fg-dim mt-0.5">
                      Exited containers (persistent jails stay).
                    </div>
                  </div>
                  {#if ctrRow}
                    <div class="shrink-0 text-right">
                      <div class="text-xs font-semibold {ctrRow.rawReclaimable > 0 ? 'text-fjord-warning' : 'text-fjord-fg-faint'}">
                        {#if ctrRow.rawReclaimable === 0}
                          None
                        {:else}
                          {ctrRow.reclaimable}
                        {/if}
                      </div>
                      <div class="text-[11px] text-fjord-fg-dim mt-0.5">
                        <span>{ctrRow.active}/{ctrRow.total} in use</span>{#if ctrRow.size && ctrRow.size !== '-'}<span aria-hidden="true"> · </span><span>{ctrRow.size}</span>{/if}
                      </div>
                    </div>
                  {/if}
                </label>
                {#if ctrRow?.items?.length}
                  <div class="mt-2 ml-6">
                    {#if pruneOpts.containers || expandedPrune.containers}
                      <ul class="rounded-lg bg-fjord-bg/60 border border-fjord-border/60 px-2.5 py-1.5 space-y-0.5 font-mono text-[11px] text-fjord-fg-secondary">
                        {#each ctrRow.items.slice(0, 10) as item}
                          <li class="truncate" title={item}>{item}</li>
                        {/each}
                        {#if ctrRow.items.length > 10}
                          <li class="text-fjord-fg-dim font-sans">+{ctrRow.items.length - 10} more</li>
                        {/if}
                      </ul>
                    {:else}
                      <button type="button" on:click={() => togglePruneList('containers')} class="text-xs text-fjord-accent hover:underline">
                        {#if ctrRow.items.length === 1}Show 1 container{:else}Show {ctrRow.items.length} containers{/if}
                      </button>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}

            {#if caps.networks}
              <div class="px-4 py-3 hover:bg-fjord-bg/40 transition-colors">
                <label class="flex items-start gap-3 cursor-pointer select-none">
                  <input
                    type="checkbox"
                    bind:checked={pruneOpts.networks}
                    disabled={pruning}
                    class="mt-0.5 accent-fjord-accent"
                  />
                  <div class="flex-1 min-w-0">
                    <div class="text-sm font-medium text-fjord-fg">Unused networks</div>
                    <div class="text-xs text-fjord-fg-dim mt-0.5">
                      Orphaned private stack networks (LAN and active stack networks stay).
                    </div>
                  </div>
                  {#if netRow}
                    <div class="shrink-0 text-right">
                      <div class="text-xs font-semibold {netRow.rawReclaimable > 0 ? 'text-fjord-warning' : 'text-fjord-fg-faint'}">
                        {#if netRow.rawReclaimable === 0}
                          None
                        {:else}
                          {netRow.reclaimable}
                        {/if}
                      </div>
                      <div class="text-[11px] text-fjord-fg-dim mt-0.5">
                        {netRow.active}/{netRow.total} in use
                      </div>
                    </div>
                  {/if}
                </label>
                {#if netRow?.items?.length}
                  <div class="mt-2 ml-6">
                    {#if pruneOpts.networks || expandedPrune.networks}
                      <ul class="rounded-lg bg-fjord-bg/60 border border-fjord-border/60 px-2.5 py-1.5 space-y-0.5 font-mono text-[11px] text-fjord-fg-secondary">
                        {#each netRow.items.slice(0, 10) as item}
                          <li class="truncate" title={item}>{item}</li>
                        {/each}
                        {#if netRow.items.length > 10}
                          <li class="text-fjord-fg-dim font-sans">+{netRow.items.length - 10} more</li>
                        {/if}
                      </ul>
                    {:else}
                      <button type="button" on:click={() => togglePruneList('networks')} class="text-xs text-fjord-accent hover:underline">
                        {#if netRow.items.length === 1}Show 1 network{:else}Show {netRow.items.length} networks{/if}
                      </button>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}

            {#if caps.build}
              <div class="px-4 py-3 hover:bg-fjord-bg/40 transition-colors">
                <label class="flex items-start gap-3 cursor-pointer select-none">
                  <input
                    type="checkbox"
                    bind:checked={pruneOpts.build}
                    disabled={pruning}
                    class="mt-0.5 accent-fjord-accent"
                  />
                  <div class="flex-1 min-w-0">
                    <div class="text-sm font-medium text-fjord-fg">Build leftovers</div>
                    <div class="text-xs text-fjord-fg-dim mt-0.5">
                      Idle buildah containers (AppJail jails stay).
                    </div>
                  </div>
                  {#if buildRow}
                    <div class="shrink-0 text-right">
                      <div class="text-xs font-semibold {buildRow.rawReclaimable > 0 ? 'text-fjord-warning' : 'text-fjord-fg-faint'}">
                        {#if buildRow.rawReclaimable === 0}
                          None
                        {:else if isDigitsOnly(buildRow.reclaimable)}
                          {buildRow.reclaimable} idle
                        {:else}
                          {buildRow.reclaimable}
                        {/if}
                      </div>
                      <div class="text-[11px] text-fjord-fg-dim mt-0.5">
                        {buildRow.active}/{buildRow.total} in use
                      </div>
                    </div>
                  {/if}
                </label>
                {#if buildRow?.items?.length}
                  <div class="mt-2 ml-6">
                    {#if pruneOpts.build || expandedPrune.build}
                      <ul class="rounded-lg bg-fjord-bg/60 border border-fjord-border/60 px-2.5 py-1.5 space-y-0.5 font-mono text-[11px] text-fjord-fg-secondary">
                        {#each buildRow.items.slice(0, 10) as item}
                          <li class="truncate" title={item}>{item}</li>
                        {/each}
                        {#if buildRow.items.length > 10}
                          <li class="text-fjord-fg-dim font-sans">+{buildRow.items.length - 10} more</li>
                        {/if}
                      </ul>
                    {:else}
                      <button type="button" on:click={() => togglePruneList('build')} class="text-xs text-fjord-accent hover:underline">
                        {#if buildRow.items.length === 1}Show 1 container{:else}Show {buildRow.items.length} containers{/if}
                      </button>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}

            {#if caps.volumes}
              <div class="px-4 py-3 transition-colors {riskyVolumesSelected ? 'bg-fjord-warning/5' : 'hover:bg-fjord-bg/40'}">
                <label class="flex items-start gap-3 cursor-pointer select-none">
                  <input
                    type="checkbox"
                    bind:checked={pruneOpts.volumes}
                    disabled={pruning}
                    class="mt-0.5 accent-fjord-accent"
                  />
                  <div class="flex-1 min-w-0">
                    <div class="flex items-center flex-wrap gap-x-2 gap-y-1">
                      <span class="text-sm font-medium {riskyVolumesSelected ? 'text-fjord-warning' : 'text-fjord-fg'}">Unused volumes</span>
                      {#if allUnusedVolumesEmptyAnon}
                        <span class="shrink-0 whitespace-nowrap px-1.5 py-0.5 rounded text-[10px] font-medium bg-fjord-border/60 text-fjord-fg-muted">All empty</span>
                      {:else if volumesHaveDataRisk || !volRow}
                        <span class="shrink-0 whitespace-nowrap px-1.5 py-0.5 rounded text-[10px] font-medium bg-fjord-warning/15 text-fjord-warning">Data loss risk</span>
                      {/if}
                    </div>
                    <div class="text-xs mt-0.5 {riskyVolumesSelected ? 'text-fjord-warning' : 'text-fjord-fg-dim'}">
                      {#if allUnusedVolumesEmptyAnon}
                        Empty auto-created volumes left behind by removed containers.
                      {:else}
                        Unmounted local volumes; non-empty or named volumes may hold app data.
                      {/if}
                    </div>
                  </div>
                  {#if volRow}
                    <div class="shrink-0 text-right">
                      <div class="text-xs font-semibold {volRow.rawReclaimable > 0 ? (volumesHaveDataRisk ? 'text-fjord-warning' : 'text-fjord-fg') : 'text-fjord-fg-faint'}">
                        {#if volRow.rawReclaimable === 0}
                          None
                        {:else}
                          {volRow.reclaimable}
                        {/if}
                      </div>
                      <div class="text-[11px] text-fjord-fg-dim mt-0.5">
                        <span>{volRow.active}/{volRow.total} in use</span>{#if volRow.size && volRow.size !== '-'}<span aria-hidden="true"> · </span><span>{volRow.size}</span>{/if}
                      </div>
                    </div>
                  {/if}
                </label>
                {#if volDetails.length}
                  <div class="mt-2 ml-6">
                    {#if pruneOpts.volumes || expandedPrune.volumes}
                      <ul class="rounded-lg bg-fjord-bg/60 border border-fjord-border/60 divide-y divide-fjord-border/40 text-xs">
                        {#each volDetails.slice(0, 10) as v (v.name)}
                          <li
                            class="px-2.5 py-1.5"
                            title={v.mountpoint ? `${v.name}\n${v.mountpoint}` : v.name}
                          >
                            <div class="flex items-center justify-between gap-2">
                              <div class="flex items-center gap-1.5 min-w-0">
                                <span class="font-mono text-[11px] truncate {v.anonymous && v.empty ? 'text-fjord-fg-secondary' : 'text-fjord-fg font-medium'}">
                                  {v.anonymous && v.name.length > 12 ? v.name.slice(0, 12) : v.name}
                                </span>
                                {#if v.project}
                                  <span class="shrink-0 px-1.5 py-0.5 rounded text-[10px] bg-fjord-border/50 text-fjord-fg-muted">from {v.project}</span>
                                {:else if v.anonymous}
                                  <span class="shrink-0 px-1.5 py-0.5 rounded text-[10px] bg-fjord-border/40 text-fjord-fg-dim">anonymous</span>
                                {:else}
                                  <span class="shrink-0 px-1.5 py-0.5 rounded text-[10px] bg-fjord-warning/15 text-fjord-warning">named</span>
                                {/if}
                              </div>
                              <div class="shrink-0 text-[11px] tabular-nums flex items-center gap-1.5">
                                {#if v.empty}
                                  <span class="text-fjord-fg-dim">empty</span>
                                {:else if typeof v.sizeBytes === 'number' && v.sizeBytes > 0}
                                  <span class="text-fjord-warning font-medium">{v.sizeMore ? '> ' : ''}{fmtBytes(v.sizeBytes)}</span>
                                {:else if (v.entryCount ?? 0) > 0}
                                  <span class="text-fjord-warning font-medium">{v.entryCount} {v.entryCount === 1 ? 'item' : 'items'}</span>
                                {:else}
                                  <span class="text-fjord-fg-dim">size unknown</span>
                                {/if}
                                {#if v.createdAt}
                                  <span class="text-fjord-fg-faint">·</span>
                                  <span class="text-fjord-fg-dim">{isoDate(v.createdAt)}</span>
                                {/if}
                              </div>
                            </div>
                            {#if !v.empty && v.entries?.length}
                              <div class="mt-0.5 text-[11px] text-fjord-fg-dim truncate font-mono">
                                {v.entries.join(', ')}{#if (v.entryCount ?? 0) > v.entries.length}, +{(v.entryCount ?? 0) - v.entries.length} more{/if}
                              </div>
                            {/if}
                          </li>
                        {/each}
                        {#if volDetails.length > 10}
                          <li class="px-2.5 py-1.5 text-[11px] text-fjord-fg-dim">+{volDetails.length - 10} more</li>
                        {/if}
                      </ul>
                    {:else}
                      <button type="button" on:click={() => togglePruneList('volumes')} class="text-xs text-fjord-accent hover:underline">
                        {#if volDetails.length === 1}Show 1 volume{:else}Show {volDetails.length} volumes{/if}
                      </button>
                    {/if}
                  </div>
                {:else if volRow?.items?.length}
                  <div class="mt-2 ml-6">
                    {#if pruneOpts.volumes || expandedPrune.volumes}
                      <ul class="rounded-lg bg-fjord-bg/60 border border-fjord-border/60 px-2.5 py-1.5 space-y-0.5 font-mono text-[11px] text-fjord-fg-secondary">
                        {#each volRow.items.slice(0, 10) as item}
                          <li class="truncate" title={item}>{item}</li>
                        {/each}
                        {#if volRow.items.length > 10}
                          <li class="text-fjord-fg-dim font-sans">+{volRow.items.length - 10} more</li>
                        {/if}
                      </ul>
                    {:else}
                      <button type="button" on:click={() => togglePruneList('volumes')} class="text-xs text-fjord-accent hover:underline">
                        {#if volRow.items.length === 1}Show 1 volume{:else}Show {volRow.items.length} volumes{/if}
                      </button>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}

            <!-- Card footer -->
            <div class="px-4 py-3 bg-fjord-bg/40 flex flex-wrap items-center justify-between gap-3">
              {#if confirmPrune}
                <span class="text-sm {riskyVolumesSelected ? 'text-fjord-warning font-medium' : 'text-fjord-fg-secondary'}">
                  {#if riskyVolumesSelected}
                    Remove selected resources, including unused volumes? This cannot be undone.
                  {:else}
                    Remove the selected unused resources now?
                  {/if}
                </span>
                <div class="flex items-center gap-2">
                  <button
                    on:click={() => (confirmPrune = false)}
                    class="px-3 py-1.5 rounded-lg text-sm font-medium text-fjord-fg-muted hover:text-fjord-fg"
                  >Cancel</button>
                  <button
                    on:click={runPrune}
                    class="px-4 py-1.5 rounded-lg text-sm font-medium bg-fjord-danger hover:bg-fjord-danger-hover text-white"
                  >Confirm cleanup</button>
                </div>
              {:else}
                <div class="text-xs {riskyVolumesSelected ? 'text-fjord-warning' : 'text-fjord-fg-dim'}">
                  {#if pruning}
                    {#if pruneRunningEngine}
                      Cleanup is running on {engineDisplayName(pruneRunningEngine)}. This page refreshes when it finishes.
                    {:else}
                      Cleanup is running. This page refreshes when it finishes.
                    {/if}
                  {:else if !anyPrune}
                    Select at least one category above to clean.
                  {:else if riskyVolumesSelected}
                    {#if selectedPruneCount === 1}
                      1 category selected, including unused volumes.
                    {:else}
                      {selectedPruneCount} categories selected, including unused volumes.
                    {/if}
                  {:else if selectedPruneCount === 1}
                    1 category selected.
                  {:else}
                    {selectedPruneCount} categories selected.
                  {/if}
                </div>
                <button
                  on:click={() => (confirmPrune = true)}
                  disabled={pruning || !anyPrune}
                  class="flex items-center gap-2 px-4 py-1.5 rounded-lg text-sm font-medium transition-colors disabled:opacity-40 {riskyVolumesSelected
                    ? 'bg-fjord-danger hover:bg-fjord-danger-hover text-white'
                    : 'bg-fjord-accent hover:bg-fjord-accent-hover text-white'}"
                >
                  {#if pruning}<Spinner size={14} /> Cleaning…{:else}<Icon name="trash" size={14} /> Clean up{/if}
                </button>
              {/if}
            </div>
          {/if}
        </div>

        {#if pruneError}
          <p class="text-sm text-fjord-danger mt-2">Cleanup failed: {pruneError}</p>
        {/if}
      </div>

      <!-- Leftover app data -->
      <h3 class="text-sm font-semibold text-fjord-fg-secondary uppercase tracking-wide mt-8 mb-1">Leftover app data</h3>
      <p class="text-xs text-fjord-fg-dim mb-3 max-w-2xl">
        {#if report?.checks?.some((c) => c.id === 'zfs' && c.status === 'ok') || leftovers?.folders?.some((f) => f.dataset)}
          Folders and ZFS datasets in your app-data locations that no stack and no container uses.
        {:else}
          Folders in your app-data locations that no stack and no container uses.
        {/if}
      </p>
      {#if leftoversError && pruning}
        <div class="flex items-center gap-2 text-fjord-fg-dim text-sm max-w-2xl">
          <Spinner size={14} /> Cleanup is running. Leftover app data will refresh when it finishes.
        </div>
      {:else if leftoversError}
        <p class="text-sm text-fjord-danger max-w-2xl">Could not check: {leftoversError}</p>
      {:else if !leftovers}
        <div class="flex items-center gap-2 text-fjord-fg-dim text-sm"><Spinner size={14} /> Looking…</div>
      {:else if !leftovers.folders.length}
        <div class="border border-fjord-border rounded-xl bg-fjord-card px-4 py-3 text-sm text-fjord-fg-dim max-w-2xl">
          Every folder in your app-data locations is in use.
        </div>
      {:else}
        <div class="text-xs text-fjord-fg-dim mb-2">
          {leftovers.folders.length} folder{leftovers.folders.length === 1 ? '' : 's'}, {fmtBytes(leftoverTotal)}
        </div>
        <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border mb-2 max-w-2xl">
          {#each leftovers.folders as f (f.path)}
            {@const isRemoving = removingLeftovers.has(f.path)}
            <div class="flex items-center gap-3 px-4 py-2.5 text-sm transition-opacity {isRemoving ? 'opacity-60' : ''}" data-leftover={f.path} aria-busy={isRemoving}>
              <div class="flex-1 min-w-0">
                <div class="font-mono text-fjord-fg-body truncate" title={f.path}>{f.path}</div>
                {#if f.setAside}
                  <div class="text-xs text-fjord-fg-dim mt-0.5">
                    Set aside when {f.name} was installed fresh{f.until ? `; fjord removes it on ${isoDate(f.until)}` : ''}.
                  </div>
                {:else if f.deletedAt}
                  <div class="text-xs text-fjord-fg-dim mt-0.5">
                    Deleted {isoDate(f.deletedAt)}{f.version ? `, last used by ${f.version}` : ''}
                  </div>
                {/if}
                {#if confirmLeftover === f.path && f.dataset && (f.restorePoints || f.keptCopies)}
                  <div class="text-xs text-fjord-danger mt-0.5">
                    {#if f.restorePoints && f.keptCopies}
                      Its {f.restorePoints} restore {f.restorePoints === 1 ? 'point' : 'points'} and {f.keptCopies} kept {f.keptCopies === 1 ? 'copy' : 'copies'} are removed with it.
                    {:else if f.restorePoints}
                      Its {f.restorePoints} restore {f.restorePoints === 1 ? 'point' : 'points'} {f.restorePoints === 1 ? 'is' : 'are'} removed with it.
                    {:else}
                      Its {f.keptCopies} kept {f.keptCopies === 1 ? 'copy' : 'copies'} {f.keptCopies === 1 ? 'is' : 'are'} removed with it.
                    {/if}
                  </div>
                {/if}
              </div>
              <span class="shrink-0 text-xs text-fjord-fg-dim">{f.more ? 'more than ' : ''}{fmtBytes(f.bytes)}</span>
              {#if isRemoving}
                <span class="shrink-0 flex items-center gap-1.5 text-xs text-fjord-fg-muted">
                  <Spinner size={14} /> Deleting…
                </span>
              {:else if confirmLeftover === f.path}
                <button
                  on:click={() => removeLeftover(f.path)}
                  class="shrink-0 px-3 py-1 rounded-lg text-xs font-medium bg-fjord-danger hover:bg-fjord-danger-hover text-white"
                  >Delete for good</button
                >
                <button on:click={() => (confirmLeftover = '')} class="shrink-0 text-xs text-fjord-fg-muted hover:text-fjord-fg"
                  >Cancel</button
                >
              {:else}
                {#if f.installable && !f.setAside}
                  <button
                    on:click={() => installOnKept(f)}
                    title="Install {f.appId} again on this data"
                    class="shrink-0 px-3 py-1 rounded-lg text-xs font-medium border border-fjord-border text-fjord-fg-secondary hover:bg-fjord-border/40 hover:text-fjord-fg transition-colors"
                    >Install again</button
                  >
                {/if}
                <button
                  on:click={() => (confirmLeftover = f.path)}
                  aria-label="Remove {f.path}"
                  title="Remove this folder"
                  class="shrink-0 p-1.5 rounded-lg text-fjord-fg-muted hover:bg-fjord-danger hover:text-white transition-colors disabled:opacity-40"
                  ><Icon name="trash" size={14} /></button
                >
              {/if}
            </div>
          {/each}
        </div>
        {#if leftovers.unchecked?.length}
          <p class="text-xs text-fjord-warning max-w-2xl">
            Not checked against {leftovers.unchecked.join(', ')}: it cannot list what its containers mount, so make sure
            none of them uses a folder before removing it.
          </p>
        {/if}
      {/if}
      {/if}

      {#if activeTab === 'history'}
      <!-- History: every stack, deleted ones too -->
      <p class="text-xs text-fjord-fg-dim mb-3 max-w-2xl">
        What happened across all apps, newest first. Each app's own History tab has the rest.
      </p>
      <div class="max-w-3xl" data-host-history><HistoryList limit={50} /></div>
      {/if}
  </div>
</div>
