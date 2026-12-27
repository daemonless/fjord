<script lang="ts">
  // First-run setup: four short screens, all skippable, every write goes
  // through the same APIs Settings uses. Finishing (or skipping) marks setup
  // done; Settings → Advanced can run it again.
  import { onMount, createEventDispatcher } from 'svelte';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';
  import Icon from './Icon.svelte';
  import EngineMark from './EngineMark.svelte';
  import { listCandidates, type Candidate } from './adopt';
  import Adopt from './Adopt.svelte';
  import Spinner from './Spinner.svelte';
  import DirPicker from './DirPicker.svelte';
  import FixSnippet from './FixSnippet.svelte';
  import FolderRows from './FolderRows.svelte';
  import LinuxulatorBadge from './LinuxulatorBadge.svelte';
  import SetupReady from './SetupReady.svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import Switch from './Switch.svelte';
  import {
    buildSavedFolderSets,
    initialSetupStorage,
    mergeAppDataLocations,
    splitFolderSetsForSetup,
    type SetupFolderSet as FolderSet,
  } from './setupPlan';
  import { toast } from './toast';
  const dispatch = createEventDispatcher<{ done: void }>();
  const STEPS = ['Storage', 'Host setup', 'Catalog', 'Already running', 'How it works'];
  // "Already running" only exists when something already is. Listing a step and
  // then jumping over it reads as a bug, so the indicator omits it entirely
  // when there is nothing to adopt. Entries carry their real index: `step`
  // still counts through STEPS, and hiding a label must not shift it.
  const ADOPT_STEP = 3;
  $: visibleSteps = STEPS.map((label, i) => ({ label, i })).filter(
    (s) => s.i !== ADOPT_STEP || candidates.length > 0 || step === ADOPT_STEP,
  );
  let step = 0;

  // ---- 1. host and engines ----
  // SetupReady picks the engines and sets the host up; the first one picked
  // becomes the default for new installs.
  let engineName = ''; // the default in effect
  let hostMode = false;
  async function loadEngine() {
    try {
      const r = await fetch('/api/engine');
      if (r.ok) {
        const d = await r.json();
        engineName = d.default || '';
        hostMode = !d.jailed;
      }
    } catch {}
  }

  // Which runtime new installs use unless the install wizard picks another.
  type Engine = { name: string; description?: string; available: boolean; enabled: boolean; default: boolean; reason?: string; warning?: string };
  let engines: Engine[] = [];
  let engineChoice = '';
  let savingEngine = false;
  async function saveEngine(): Promise<boolean> {
    if (!engineChoice || engineChoice === engineName) return true;
    savingEngine = true;
    try {
      const r = await fetch('/api/engine', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ default: engineChoice }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      engineName = engineChoice;
      return true;
    } catch (e: any) {
      toast(`Could not set the default engine: ${e.message}`, { kind: 'error' });
      return false;
    } finally {
      savingEngine = false;
    }
  }

  // ---- 2. storage + homelab ----
  type StoragePoolInfo = {
    name: string;
    mountpoint?: string;
    availableBytes?: number;
  };
  type StoragePreviewInfo = {
    path: string;
    dataset?: string;
    pool?: string;
    poolLocked?: boolean;
    keepExistingDir?: boolean;
    isDataset: boolean;
    creatable?: boolean;
    targetDataset?: string;
    reason?: string;
    zfsCreateHint?: string;
  };
  const fmtPoolBytes = (n: number) =>
    n < 1024
      ? `${n} B`
      : n < 1024 ** 2
        ? `${(n / 1024).toFixed(0)} KB`
        : n < 1024 ** 3
          ? `${(n / 1024 ** 2).toFixed(1)} MB`
          : n < 1024 ** 4
            ? `${(n / 1024 ** 3).toFixed(1)} GB`
            : `${(n / 1024 ** 4).toFixed(2)} TB`;
  let appData = '';
  let existingLocations: string[] = [];
  let appDataDefault = '';
  let storageLoaded = false;
  let storageHasZfs = false;
  let recheckingStorage = false;
  let ackUfs = false;
  $: needsUfsAck = storageLoaded && !storageHasZfs && hostOS === 'freebsd';
  let canCreateDataset = false;
  let createZfsDataset = false;
  let storagePools: StoragePoolInfo[] = [];
  let selectedPool = '';
  let suggestedLocation = '';
  let suggestedExists = false;
  let previewLocation: StoragePreviewInfo | null = null;
  let previewTimer: ReturnType<typeof setTimeout> | null = null;
  let previewSeq = 0;
  let pickDir = false;
  let homelab = true;
  let savingStorage = false;
  let folderSetsLoaded = false;
  // Homelab folder presets (Movies, TV, ...) and their host paths. With homelab on
  // the wizard asks where each preset folder lives so apps pick them up at
  // install; off, it asks nothing. Presets and their match come from the API
  // (never hardcoded here). customSets are user-defined sets we must preserve
  // across the whole-list PUT.
  let presets: { name: string; match: string }[] = [];
  // Folders per preset (host paths and remote nfs://smb:// rows), edited with
  // the same FolderRows editor Settings uses. Seeded from any existing set so
  // multi-folder / remote presets round-trip whole. Ids preserved for update.
  let presetFolders: Record<string, string[]> = {};
  let presetIds: Record<string, string> = {};
  let customSets: FolderSet[] = [];
  // Icon per preset name, matching Settings' folder-set list.
  const PRESET_ICON: Record<string, string> = {
    movies: 'film', tv: 'tv', music: 'music', downloads: 'download', books: 'book', audiobooks: 'headphones', ebooks: 'book', photos: 'image',
  };
  const presetIcon = (name: string) => PRESET_ICON[name.trim().toLowerCase()] || 'folder';

  async function loadStoragePreview(target: string, pool = '') {
    const clean = (target || '').trim() || appDataDefault;
    if (!storageHasZfs || !clean) {
      previewLocation = null;
      return;
    }
    const seq = ++previewSeq;
    try {
      const q = new URLSearchParams({ preview: clean });
      if (pool) q.set('pool', pool);
      const r = await fetch(`/api/settings/storage/datasets?${q.toString()}`);
      if (!r.ok || seq !== previewSeq) return;
      const d = await r.json();
      if (Array.isArray(d.pools) && d.pools.length > 0 && storagePools.length === 0) {
        storagePools = d.pools;
      }
      previewLocation = d.preview || null;
      if (!selectedPool && previewLocation?.pool) {
        selectedPool = previewLocation.pool;
      }
    } catch {}
  }

  $: if (storageHasZfs) {
    const target = (appData || '').trim() || appDataDefault;
    const pool = selectedPool;
    if (previewTimer) clearTimeout(previewTimer);
    previewTimer = setTimeout(() => loadStoragePreview(target, pool), 120);
  }

  async function loadStorage() {
    try {
      const r = await fetch('/api/settings/storage');
      if (r.ok) {
        const d = await r.json();
        const init = initialSetupStorage(d);
        existingLocations = init.existingLocations;
        appData = init.appData;
        appDataDefault = init.appDataDefault;
        storageHasZfs = !!d.hasZfs;
        canCreateDataset = !!d.canCreateDataset;
        storagePools = Array.isArray(d.pools) ? d.pools : [];
        suggestedLocation = d.suggestedLocation || '';
        suggestedExists = !!d.suggestedExists;
        if (!selectedPool && d.suggestedDataset) {
          selectedPool = String(d.suggestedDataset).split('/')[0] || '';
        } else if (!selectedPool && storagePools.length > 0) {
          selectedPool = storagePools[0].name;
        }
        createZfsDataset = init.createDataset;
        storageLoaded = true;
        if (storageHasZfs) {
          ackUfs = false;
          await loadStoragePreview(appData || appDataDefault, selectedPool);
        }
      }
      const p = await fetch('/api/plugins');
      if (p.ok) {
        const row = ((await p.json()).plugins || []).find((x: any) => x.name === 'homelab');
        if (row) homelab = !!row.enabled;
      }
      await loadFolderSets();
    } catch {}
  }
  // Split saved sets into presets (matching a known preset name) and custom
  // sets. Preset paths seed the reveal; custom sets ride through save
  // untouched so re-running setup never drops them.
  async function recheckStorage() {
    recheckingStorage = true;
    try {
      await loadStorage();
    } finally {
      recheckingStorage = false;
    }
  }
  async function loadFolderSets() {
    folderSetsLoaded = false;
    try {
      const r = await fetch('/api/folder-sets');
      if (!r.ok) return;
      const d = await r.json();
      presets = d.presets || [];
      const split = splitFolderSetsForSetup((d.sets || []) as FolderSet[], presets);
      presetFolders = split.presetFolders;
      presetIds = split.presetIds;
      customSets = split.customSets;
      folderSetsLoaded = true;
    } catch {}
  }
  // The presets list is gated on the plugin server-side, so persist the toggle
  // immediately and re-fetch: flipping on from off then reveals real presets
  // (with their match), flipping off hides them.
  async function toggleHomelab() {
    homelab = !homelab;
    try {
      await fetch('/api/plugins', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: 'homelab', enabled: homelab }),
      });
      await loadFolderSets();
    } catch {}
  }
  async function saveStorage(): Promise<boolean> {
    savingStorage = true;
    try {
      const effectivePrimary = (appData || '').trim() || appDataDefault;
      const locations = mergeAppDataLocations(effectivePrimary, existingLocations);
      const shouldCreateDataset = Boolean(
        canCreateDataset && createZfsDataset && (!previewLocation || previewLocation.creatable),
      );
      const r = await fetchWithStepUp(
        '/api/settings/storage',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            locations,
            createDataset: shouldCreateDataset,
            pool: shouldCreateDataset && !previewLocation?.poolLocked ? selectedPool : undefined,
          }),
        },
        'Confirm your password to save host storage settings.',
      );
      if (!r.ok) {
        const msg = (await r.text()).trim();
        if (isStepUpCancelled(r.status, msg)) return false;
        throw new Error(msg || `HTTP ${r.status}`);
      }
      existingLocations = locations;
      const p = await fetch('/api/plugins', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: 'homelab', enabled: homelab }),
      });
      if (!p.ok) throw new Error((await p.text()).trim() || `HTTP ${p.status}`);
      // Only touch folder sets when homelab is on and sets were loaded;
      // otherwise leave them as-is.
      if (homelab && folderSetsLoaded) {
        const sets = buildSavedFolderSets(presets, presetFolders, presetIds, customSets);
        const fs = await fetchWithStepUp(
          '/api/folder-sets',
          {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ sets }),
          },
          'Confirm your password to save host folder sets.',
        );
        if (!fs.ok) {
          const msg = (await fs.text()).trim();
          if (isStepUpCancelled(fs.status, msg)) return false;
          throw new Error(msg || `HTTP ${fs.status}`);
        }
      }
      return true;
    } catch (e: any) {
      toast(e.message || 'Could not save storage settings', { kind: 'error' });
      return false;
    } finally {
      savingStorage = false;
    }
  }

  // ---- 3. catalog ----
  type CatalogRow = { id: string; name: string; url: string; kind?: string; os?: string[]; apps: number; bases?: number; enabled?: boolean; icon?: string; builtin?: boolean };
  type DirectoryCatalog = {
    id: string;
    name: string;
    description?: string;
    maintainer?: string;
    url: string;
    icon?: string;
    os?: string[];
    engines?: string[];
  };
  let catalogs: CatalogRow[] = [];
  let hostOS = '';
  let linuxContainersEnabled = false;
  let catalogURL = ''; // "add another" input; the default catalog is already configured
  let defaultCatalogURL = '';
  let defaultCatalogName = 'daemonless';
  let catalogDirectory: DirectoryCatalog[] = [];
  let brokenDirIcons: Record<string, boolean> = {};
  let showCustomCatalog = false;
  let addingCatalog = false;
  let addingCatalogURL = '';
  function normCatalogURL(u: string): string {
    return (u || '').trim().replace(/\/+$/, '').replace(/\/catalog\.json$/i, '').replace(/\/+$/, '');
  }
  async function loadCatalog() {
    try {
      const [st, r, dirRes, aboutRes, linuxRes] = await Promise.all([
        fetch('/api/setup/state'),
        fetch('/api/catalogs'),
        fetch('/api/catalogs/directory'),
        fetch('/api/about').catch(() => null),
        fetch('/api/settings/linux-containers').catch(() => null),
      ]);
      if (aboutRes?.ok) {
        const ab = await aboutRes.json();
        hostOS = ab?.os || '';
      }
      if (linuxRes?.ok) {
        const lc = await linuxRes.json();
        linuxContainersEnabled = Boolean(lc?.enabled);
      }
      if (st.ok) {
        const j = await st.json();
        defaultCatalogURL = j.defaultCatalog || '';
        defaultCatalogName = j.defaultCatalogName || defaultCatalogName;
      }
      if (r.ok) catalogs = ((await r.json()) || []).filter((c: CatalogRow) => !c.builtin);
      if (dirRes.ok) {
        const dir = await dirRes.json();
        catalogDirectory = Array.isArray(dir) ? dir : [];
      } else if (defaultCatalogURL) {
        catalogDirectory = [{ id: defaultCatalogName, name: defaultCatalogName, url: defaultCatalogURL }];
      }
    } catch {}
  }

  function isForeignLinuxCatalog(c: CatalogRow): boolean {
    if (!hostOS || hostOS === 'linux') return false;
    return c.id === 'bases-linux' || Boolean(c.os?.includes('linux') && !c.os?.includes(hostOS));
  }
  // Removing is a DELETE on the spot, so it takes the same two clicks as
  // removing one under Settings → Catalogs.
  let confirmRemove = '';
  async function removeCatalog(c: CatalogRow) {
    try {
      const r = await fetch(`/api/catalogs/${encodeURIComponent(c.id)}`, { method: 'DELETE' });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      toast(`Removed ${c.name}`, { kind: 'info' });
      await loadCatalog();
    } catch (e: any) {
      toast(e.message || 'Could not remove the catalog', { kind: 'error' });
    }
  }
  $: if (step === 2) loadCatalog();
  $: configuredCatalogURLs = new Set(catalogs.map((c) => normCatalogURL(c.url)).filter(Boolean));
  $: availableCatalogs = catalogDirectory.filter(
    (d) => d.url && !configuredCatalogURLs.has(normCatalogURL(d.url)),
  );
  async function addCatalog(raw = catalogURL, explicitName = '') {
    const url = normCatalogURL(raw);
    if (!url) return;
    addingCatalog = true;
    addingCatalogURL = url;
    try {
      let name = explicitName.trim() || 'daemonless';
      if (!explicitName.trim()) {
        try {
          const u = new URL(url);
          name = u.pathname.split('/').filter(Boolean).pop() || u.hostname.split('.')[0] || name;
        } catch {}
      }
      const r = await fetch('/api/catalogs', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name, url }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      const added = await r.json();
      toast(`Catalog added (${added.apps} apps)`, { kind: 'success' });
      if (!explicitName) {
        catalogURL = '';
        showCustomCatalog = false;
      }
      await loadCatalog();
    } catch (e: any) {
      toast(e.message || 'Could not add the catalog', { kind: 'error' });
    } finally {
      addingCatalog = false;
      addingCatalogURL = '';
    }
  }
  $: totalApps = catalogs
    .filter((c) => c.enabled !== false && !(isForeignLinuxCatalog(c) && !linuxContainersEnabled))
    .reduce((n, c) => n + (c.apps || 0), 0);

  // ---- 4. containers already on the host ----
  // Anything running that no stack owns can become a stack right here: same
  // image, mounts, network address and name. The step is skipped when there
  // is nothing to adopt.
  let candidates: Candidate[] = [];
  // Listing asks the engines, and podman answers slowly while it is writing
  // an image (a pull, an update) -- so the wizard never waits on it to move:
  // the step shows it is looking, and steps past itself if there is nothing.
  let candidatesLoading = false;
  let candidatesSeq = 0;
  // The look in flight (or done), started ahead of the step that shows it:
  // leaving the first screen (the engines are set up by then) and Storage.
  let candidatesLook: Promise<void> | null = null;
  function lookForCandidates() {
    candidatesLook = loadCandidates();
    return candidatesLook;
  }
  async function loadCandidates() {
    const seq = ++candidatesSeq;
    candidatesLoading = true;
    const found = await listCandidates();
    if (seq !== candidatesSeq) return; // a newer look replaced this one
    candidates = found;
    candidatesLoading = false;
  }

  // ---- navigation ----
  let finishing = false;
  // Every step that saves or looks something up awaits, and a button that
  // looks idle while it does invites a second click -- which used to run next()
  // twice and step straight past "Already running", the slowest one to load.
  // One flag guards re-entry and drives the spinner, so the button is never
  // both busy and idle-looking.
  let navigating = false;
  // Leaving mid-run would unmount it halfway.
  let setupRunning = false;
  let setupPending = 0;
  let warnIncompleteSetup = false;
  let adoptWorking = false;
  $: busy = setupRunning || adoptWorking;
  async function next(confirmedIncomplete = false) {
    if (navigating) return;
    if (step === 1 && setupPending > 0 && !confirmedIncomplete) {
      warnIncompleteSetup = true;
      return;
    }
    navigating = true;
    try {
      if (step === 0 && !(await saveStorage())) return;
      // An engine that is not set up yet cannot be the default; carry on.
      if (step === 1 && engines.find((e) => e.name === engineChoice)?.enabled && !(await saveEngine())) return;
      if (step === 0 || step === 1) lookForCandidates();
      if (step === 2) {
        // Usually answered by now; if not, this screen says it is looking.
        step = ADOPT_STEP;
        (candidatesLook ?? lookForCandidates()).then(() => {
          if (step === ADOPT_STEP && !candidates.length) step = ADOPT_STEP + 1; // nothing to adopt
        });
        return;
      }
      step = Math.min(step + 1, STEPS.length - 1);
      if (step === ADOPT_STEP && !candidates.length) step = ADOPT_STEP + 1; // nothing to adopt
    } finally {
      navigating = false;
    }
  }
  function back() {
    let prev = Math.max(step - 1, 0);
    // Stepping back into the adopt screen when it was skipped forwards would
    // land on a step the indicator does not show, with nothing on it.
    if (prev === ADOPT_STEP && !candidates.length) prev = Math.max(prev - 1, 0);
    step = prev;
  }
  async function finish() {
    finishing = true;
    try {
      await fetch('/api/setup/state', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ done: true }),
      });
    } catch {}
    finishing = false;
    dispatch('done');
  }

  // ---- 5. automatic updates default ----
  let autoUpdateDefault = false;
  let savingAutoUpdate = false;
  async function loadAutoUpdate() {
    try {
      const r = await fetch('/api/autoupdate');
      if (r.ok) autoUpdateDefault = !!(await r.json()).defaultForNew;
    } catch {}
  }
  async function setAutoUpdateDefault(next: boolean) {
    savingAutoUpdate = true;
    try {
      const r = await fetch('/api/autoupdate', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ defaultForNew: next }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      autoUpdateDefault = next;
    } catch (e: any) {
      autoUpdateDefault = !next;
      toast(`Keep new apps up to date: ${e.message || 'not saved'}`, { kind: 'error' });
    } finally {
      savingAutoUpdate = false;
    }
  }

  let hasZfs = false;
  async function loadZfsState() {
    try {
      const r = await fetch('/api/settings/restore-points');
      if (r.ok) hasZfs = !!(await r.json()).hasZfs;
    } catch {}
  }

  onMount(() => {
    loadEngine();
    loadStorage();
    loadCatalog();
    loadAutoUpdate();
    loadZfsState();
    // Up front, not on the way into the step: the indicator has to know from
    // the first screen whether there is an "Already running" step at all.
    lookForCandidates();
  });
</script>

<!-- Centred by m-auto, not items-center: flex centring pushes content taller
     than the screen off the TOP, where overflow-y cannot scroll to it -- the
     doctor list outgrew the viewport and its first checks were unreachable. -->
<div class="h-screen flex bg-fjord-bg text-fjord-fg-body p-4 sm:p-6 overflow-y-auto">
  <div class="w-full max-w-2xl m-auto">
    <!-- step indicator -->
    <div class="flex items-center flex-wrap gap-x-3 gap-y-2 mb-6">
      {#each visibleSteps as s, n}
        <button
          on:click={() => s.i < step && (step = s.i)}
          class="flex items-center gap-2 text-xs font-medium {s.i === step ? 'text-fjord-fg' : s.i < step ? 'text-fjord-fg-muted hover:text-fjord-fg-body' : 'text-fjord-fg-faint'}"
          disabled={s.i > step || busy}
        >
          <span class="w-5 h-5 rounded-full flex items-center justify-center text-[10px] {s.i === step ? 'bg-fjord-accent text-white' : s.i < step ? 'bg-fjord-border text-fjord-fg-secondary' : 'border border-fjord-border'}"
            >{#if s.i < step}<Icon name="check" size={11} />{:else}{n + 1}{/if}</span
          >
          {s.label}
        </button>
        {#if n < visibleSteps.length - 1}<span class="flex-1 h-px bg-fjord-border"></span>{/if}
      {/each}
    </div>

    <div class="bg-fjord-card border border-fjord-border rounded-xl p-7 shadow-2xl">
      {#if step === 1}
        <h2 class="text-2xl font-bold text-fjord-fg mb-2">Host setup</h2>
        <p class="text-sm text-fjord-fg-muted mb-5">
          Pick the engines you want and let fjord get this host ready to run apps.
        </p>
        <SetupReady bind:engineChoice bind:engines bind:running={setupRunning} bind:pendingCount={setupPending} />
      {:else if step === 0}
        <h2 class="text-2xl font-bold text-fjord-fg mb-2">Welcome to fjord</h2>
        <p class="text-sm text-fjord-fg-muted mb-5">
          Where apps keep their data. Each app gets its own folder under this location. Pick a disk with room;
          you can add more locations later under Settings → Storage.
        </p>
        <label class="text-sm font-semibold text-fjord-fg-secondary" for="appdata">App data location</label>
        <div class="flex items-center gap-2 mt-1.5 mb-1">
          <input
            id="appdata"
            bind:value={appData}
            placeholder={appDataDefault}
            class="flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-fjord-fg-body font-mono text-sm focus:outline-none focus:border-fjord-accent"
          />
          {#if storageHasZfs && previewLocation}
            {@const zfsActive = previewLocation.isDataset || (canCreateDataset && previewLocation.creatable && createZfsDataset)}
            <span class="shrink-0 text-[10px] font-medium rounded px-1.5 py-0.5 border {zfsActive ? 'border-fjord-success/40 bg-fjord-success/10 text-fjord-success' : 'border-fjord-border text-fjord-fg-dim'}">
              {zfsActive ? 'ZFS dataset' : 'Plain folder'}
            </span>
          {:else if needsUfsAck}
            <span class="shrink-0 text-[10px] font-medium rounded px-1.5 py-0.5 border border-fjord-warning/35 bg-fjord-warning/10 text-fjord-warning">
              UFS (no ZFS)
            </span>
          {:else if storageLoaded && !storageHasZfs}
            <span class="shrink-0 text-[10px] font-medium rounded px-1.5 py-0.5 border border-fjord-border text-fjord-fg-dim">
              Plain folder
            </span>
          {/if}
          {#if hostMode}
            <button on:click={() => (pickDir = true)} class="px-3 py-2 rounded-md text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors">Browse…</button>
          {/if}
        </div>
        {#if canCreateDataset && previewLocation?.creatable && previewLocation.targetDataset}
          <div class="mt-2 mb-5 rounded-lg border border-fjord-border bg-fjord-inset/60 px-3.5 py-2.5 space-y-2.5">
            <div class="flex items-center justify-between gap-3">
              <div class="min-w-0">
                <div class="text-sm font-medium text-fjord-fg">Create ZFS dataset</div>
                <div class="text-xs text-fjord-fg-dim">
                  {#if previewLocation.keepExistingDir}
                    Creates <span class="font-mono">{previewLocation.targetDataset}</span> so every new app gets its own dataset and restore points (existing folders in <span class="font-mono">{previewLocation.path}</span> stay untouched).
                  {:else}
                    Creates <span class="font-mono">{previewLocation.targetDataset}</span> so each app gets its own restore points.
                  {/if}
                </div>
              </div>
              <Switch bind:checked={createZfsDataset} label="Create ZFS dataset" />
            </div>
            {#if createZfsDataset && storagePools.length > 1 && !previewLocation.poolLocked}
              <div class="flex items-center gap-2 flex-wrap pt-1 border-t border-fjord-border/60" data-zfs-pool-picker>
                <span class="text-xs font-medium text-fjord-fg-muted">Pool</span>
                <div class="flex items-center gap-1.5 flex-wrap">
                  {#each storagePools as p (p.name)}
                    {@const activePool = (previewLocation.pool || selectedPool) === p.name}
                    <button
                      type="button"
                      on:click={() => (selectedPool = p.name)}
                      class="px-2.5 py-1 rounded-md text-xs font-mono border transition-colors {activePool
                        ? 'border-fjord-accent bg-fjord-accent/15 text-fjord-fg font-semibold'
                        : 'border-fjord-border bg-fjord-card text-fjord-fg-muted hover:text-fjord-fg'}"
                    >
                      {p.name}{#if p.availableBytes} <span class="font-sans text-[11px] text-fjord-fg-dim">· {fmtPoolBytes(p.availableBytes)} free</span>{/if}
                    </button>
                  {/each}
                </div>
              </div>
            {/if}
          </div>
        {:else if storageHasZfs && previewLocation?.isDataset && previewLocation.dataset}
          <p class="text-xs text-fjord-fg-dim mb-6">
            Backed by <span class="font-mono">{previewLocation.dataset}</span>. Each app gets its own dataset and restore points.
          </p>
        {:else if storageHasZfs && previewLocation && !previewLocation.isDataset}
          <div class="mt-2 mb-5 rounded-lg border border-fjord-warning/35 bg-fjord-warning/10 px-3.5 py-2.5 space-y-2.5">
            <div class="flex flex-wrap items-center justify-between gap-3">
              <p class="max-w-prose text-xs text-fjord-fg-body">
                <span class="font-mono">{previewLocation.path}</span> sits on the OS root dataset ({previewLocation.reason || 'plain folder'}), so new apps stored here will not get automatic ZFS restore points.
              </p>
              {#if canCreateDataset && suggestedLocation && suggestedLocation !== previewLocation.path}
                <button
                  type="button"
                  on:click={() => {
                    appData = suggestedLocation;
                    createZfsDataset = !suggestedExists;
                  }}
                  class="shrink-0 rounded-lg border border-fjord-accent/40 bg-fjord-accent/15 px-3 py-1.5 text-xs font-medium text-fjord-accent hover:bg-fjord-accent hover:text-white transition-colors"
                >Use {suggestedLocation} (ZFS dataset)</button>
              {/if}
            </div>
            {#if previewLocation.zfsCreateHint}
              <FixSnippet fix={previewLocation.zfsCreateHint} />
            {/if}
          </div>
        {:else if needsUfsAck}
          <div class="mt-2 mb-5 rounded-lg border border-fjord-warning/35 bg-fjord-warning/10 px-3.5 py-3 space-y-2.5" data-ufs-warning>
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="flex items-center gap-2 text-sm font-semibold text-fjord-fg">
                <Icon name="alert" size={15} class="text-fjord-warning shrink-0" />
                <span>Running FreeBSD on UFS without ZFS</span>
              </div>
              <button
                type="button"
                on:click={recheckStorage}
                disabled={recheckingStorage}
                class="shrink-0 rounded-md border border-fjord-border bg-fjord-card px-2.5 py-1 text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent transition-colors disabled:opacity-50"
              >{recheckingStorage ? 'Checking…' : 'Recheck pools'}</button>
            </div>
            <div class="text-xs text-fjord-fg-body space-y-1">
              <p>Without a ZFS pool:</p>
              <ul class="list-disc list-inside space-y-0.5 text-fjord-fg-muted">
                <li>Automatic pre-update data snapshots and 1-click data rollbacks are unavailable.</li>
                <li>Each app update copies every image file instead of sharing unchanged files, so installs are slower and use more disk space.</li>
              </ul>
            </div>
            <label class="flex items-center gap-2 pt-0.5 text-xs text-fjord-fg-body cursor-pointer">
              <input type="checkbox" bind:checked={ackUfs} data-ufs-ack class="rounded border-fjord-border accent-fjord-accent" />
              <span>I understand, use UFS plain folders on this host</span>
            </label>
          </div>
        {:else if storageLoaded && !storageHasZfs}
          <p class="text-xs text-fjord-fg-dim mb-6">
            No ZFS pool detected; app data will use plain folders on the host filesystem.
          </p>
        {:else}
          <p class="text-xs text-fjord-fg-dim mb-6">Leave it empty to use <span class="font-mono">{appDataDefault}</span>.</p>
        {/if}

        <div class="border border-fjord-border px-4 py-3 flex items-center gap-3 {homelab && presets.length ? 'rounded-t-xl' : 'rounded-xl'}">
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2">
              <span class="text-sm font-medium text-fjord-fg">Homelab folder presets</span>
              <span class="text-[10px] font-semibold uppercase tracking-wide text-fjord-success">suggested</span>
            </div>
            <div class="text-xs text-fjord-fg-dim">
              Movies, TV, Music, Downloads, Ebooks, Photos as ready-made folder sets. Apps that want one of those
              folders pick it up at install instead of asking. Turn it off if this host isn't a media box.
            </div>
          </div>
          <Switch
            checked={homelab}
            label={homelab ? 'Disable Homelab folder presets' : 'Enable Homelab folder presets'}
            on:change={() => toggleHomelab()}
          />
        </div>

        {#if homelab && presets.length}
          <div class="border border-fjord-border border-t-0 rounded-b-xl -mt-px px-4 pt-3 pb-4">
            <p class="text-xs text-fjord-fg-dim mb-3">
              Where these folders live on this host. Add the ones you have (local paths or NFS/SMB);
              leave the rest empty. You can edit them later under Settings → Storage.
            </p>
            <div class="divide-y divide-fjord-border/60">
              {#each presets as pr (pr.name)}
                <div class="py-3 first:pt-0 last:pb-0">
                  <div class="flex items-center gap-2 mb-1.5">
                    <Icon name={presetIcon(pr.name)} size={14} class="shrink-0 text-fjord-fg-dim" />
                    <span class="text-sm font-medium text-fjord-fg-secondary">{pr.name}</span>
                  </div>
                  <FolderRows bind:folders={presetFolders[pr.name]} name={pr.name} />
                </div>
              {/each}
            </div>
          </div>
        {/if}
      {:else if step === 2}
        <h2 class="text-2xl font-bold text-fjord-fg mb-2">Catalog</h2>
        <p class="text-sm text-fjord-fg-muted mb-5">
          Where apps come from. A catalog is a URL publishing an app list, icons and install manifests.
          The daemonless catalog is the default; your own, or another fjord's <span class="font-mono">/catalog</span>, works the same way.
        </p>
        {#if catalogs.length}
          <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border mb-3">
            {#each catalogs as c (c.id)}
              {@const foreignLinux = isForeignLinuxCatalog(c)}
              {@const blockedByLinux = foreignLinux && !linuxContainersEnabled}
              {@const isOff = c.enabled === false || blockedByLinux}
              <div class="flex items-center gap-3 px-4 py-2.5" data-catalog-disabled={isOff ? '1' : undefined}>
                {#if c.icon}
                  <img src={c.icon} alt="" class="shrink-0 w-7 h-7 rounded-md object-contain bg-fjord-inset {isOff ? 'opacity-45' : ''}" />
                {:else if isOff}
                  <Icon name={c.kind === 'bases' || ((c.bases ?? 0) > 0 && !c.apps) ? 'terminal' : 'globe'} size={15} class="shrink-0 text-fjord-fg-dim opacity-55" />
                {:else}
                  <Icon name="check" size={15} class="shrink-0 text-fjord-success" />
                {/if}
                <div class="min-w-0 flex-1">
                  <div class="flex items-center gap-2 flex-wrap {isOff ? 'opacity-55' : ''}">
                    <span class="text-sm text-fjord-fg">{c.name}</span>
                    {#if foreignLinux}
                      <LinuxulatorBadge compact />
                    {/if}
                    <span class="text-[11px] text-fjord-fg-dim">{#if c.apps > 0 && (c.bases ?? 0) > 0}{c.apps} apps, {c.bases} bases{:else if (c.bases ?? 0) > 0 && !c.apps}{c.bases} bases{:else}{c.apps} apps{/if}</span>
                    {#if isOff}
                      <span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">disabled</span>
                    {/if}
                  </div>
                  <div class="text-xs text-fjord-fg-dim font-mono truncate {isOff ? 'opacity-45' : ''}">{c.url}</div>
                  {#if blockedByLinux}
                    <div class="text-xs text-fjord-fg-muted mt-0.5">
                      Disabled while Linux containers are off (<button type="button" on:click={() => (step = 1)} class="text-fjord-accent hover:underline font-medium">Host setup</button>).
                    </div>
                  {/if}
                </div>
                {#if confirmRemove === c.id}
                  <button on:click={() => { confirmRemove = ''; removeCatalog(c); }} class="shrink-0 text-xs px-2 py-1 rounded bg-fjord-danger hover:bg-fjord-danger-hover text-white">Remove</button>
                  <button on:click={() => (confirmRemove = '')} class="shrink-0 text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-fg">Cancel</button>
                {:else}
                  <button
                    on:click={() => (confirmRemove = c.id)}
                    aria-label="Remove {c.name}"
                    title="Remove this catalog"
                    class="shrink-0 text-fjord-fg-dim hover:text-fjord-danger transition-colors"><Icon name="trash" size={14} /></button
                  >
                {/if}
              </div>
            {/each}
          </div>
          <p class="text-xs text-fjord-fg-dim mb-4">{totalApps} apps ready. The default is the daemonless catalog; remove it or add your own below. All of this is editable later under Settings → Catalogs.</p>
        {:else}
          <p class="text-xs text-fjord-warning mb-4">No catalog configured; the store will be empty until one is added.</p>
        {/if}
        {#if availableCatalogs.length > 0}
          <div class="mt-4" data-available-catalogs>
            <div class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide mb-2 px-0.5">Available</div>
            <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
              {#each availableCatalogs as d (d.url)}
                <div class="flex items-center gap-3 px-4 py-2.5">
                  <div class="shrink-0 w-7 h-7 rounded-md bg-fjord-inset border border-fjord-border flex items-center justify-center overflow-hidden text-fjord-fg-muted">
                    {#if d.icon && !brokenDirIcons[d.url]}
                      <img
                        src={d.icon}
                        alt=""
                        class="w-5 h-5 object-contain"
                        on:error={() => (brokenDirIcons = { ...brokenDirIcons, [d.url]: true })}
                      />
                    {:else}
                      <Icon name="globe" size={14} />
                    {/if}
                  </div>
                  <div class="min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="text-sm font-medium text-fjord-fg">{d.name}</span>
                      {#each d.engines || [] as eng}
                        <span class="text-[10px] font-medium font-mono px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">{eng}</span>
                      {/each}
                    </div>
                    {#if d.description}
                      <div class="text-xs text-fjord-fg-dim">{d.description}</div>
                    {:else}
                      <div class="text-xs text-fjord-fg-dim font-mono truncate" title={d.url}>{d.url}</div>
                    {/if}
                  </div>
                  <button
                    type="button"
                    on:click={() => addCatalog(d.url, d.name)}
                    disabled={addingCatalog}
                    class="shrink-0 flex items-center gap-1.5 text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                  >{#if addingCatalog && addingCatalogURL === normCatalogURL(d.url)}<Spinner size={12} /> Adding…{:else}Add{/if}</button>
                </div>
              {/each}
            </div>
          </div>
        {/if}

        {#if showCustomCatalog}
          <div class="mt-4" data-custom-catalog-form>
            <label class="text-sm font-semibold text-fjord-fg-secondary" for="caturl">Custom catalog URL</label>
            <div class="flex items-center gap-2 mt-1.5">
              <input
                id="caturl"
                bind:value={catalogURL}
                placeholder={defaultCatalogURL || 'https://.../v1/<source>'}
                class="flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-fjord-fg-body font-mono text-sm focus:outline-none focus:border-fjord-accent"
              />
              <button
                type="button"
                on:click={() => addCatalog()}
                disabled={addingCatalog || !catalogURL.trim()}
                class="flex items-center gap-2 px-4 py-2 rounded-md text-sm font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50"
              >{#if addingCatalog && addingCatalogURL === normCatalogURL(catalogURL)}<Spinner size={13} /> Fetching…{:else}Add{/if}</button>
              <button
                type="button"
                on:click={() => { showCustomCatalog = false; catalogURL = ''; }}
                disabled={addingCatalog}
                class="text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg py-2 px-2.5 rounded-md transition-colors"
              >Cancel</button>
            </div>
          </div>
        {:else}
          <div class="mt-3">
            <button
              type="button"
              data-custom-catalog-toggle
              on:click={() => (showCustomCatalog = true)}
              class="inline-flex items-center gap-1.5 text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors"
            ><Icon name="plus" size={13} /> Add custom URL</button>
          </div>
        {/if}
      {:else if step === 3}
        {#if candidates.length || !candidatesLoading}
          <!-- Same page as Stacks → Adopt. Adopting refreshes the wizard's copy too,
               so Back and forward again does not offer what is already a stack. -->
          <Adopt embedded initial={candidates} on:adopted={lookForCandidates} bind:working={adoptWorking} />
        {:else}
          <h2 class="text-2xl font-bold text-fjord-fg mb-2">Already running on this host</h2>
          <div class="flex items-center gap-2 text-sm text-fjord-fg-dim"><Spinner size={14} /> Looking for containers and jails already running…</div>
        {/if}
      {:else}
        <h2 class="text-2xl font-bold text-fjord-fg mb-2">How it works</h2>
        <div class="space-y-3 mb-2">
          {#each [
            { icon: 'store', title: 'App Store', text: 'Browse, pick an app, press Install. The wizard asks only what it must; the defaults are chosen so the app works untouched.' },
            { icon: 'list', title: 'Stacks', text: 'Everything running, with logs, a shell, updates and delete. Each app is a compose file you can open and edit.' },
            { icon: 'drive', title: 'Volumes', text: 'App data lives in the location you just picked, one folder per app, plus any named volumes an app declares.' },
            ...(hasZfs ? [{ icon: 'history', title: 'Restore points', text: 'Apps on ZFS save a restore point before updates automatically. Turn on daily restore points per app or in Settings → Maintenance.' }] : []),
            { icon: 'settings', title: 'Settings', text: 'Storage, engines, catalogs, and defaults. Setup can be run again from Settings → General.' },
          ] as g}
            <div class="flex items-start gap-3">
              <span class="shrink-0 w-8 h-8 rounded-lg bg-fjord-bg border border-fjord-border flex items-center justify-center text-fjord-accent"><Icon name={g.icon} size={16} /></span>
              <div>
                <div class="text-sm font-semibold text-fjord-fg">{g.title}</div>
                <div class="text-xs text-fjord-fg-muted">{g.text}</div>
              </div>
            </div>
          {/each}
        </div>
        <div class="mt-5 border border-fjord-border rounded-xl px-4 py-3 flex items-center gap-3" data-setup-keep-up-to-date>
          <div class="min-w-0 flex-1">
            <div class="text-sm font-medium text-fjord-fg">Keep new apps up to date</div>
            <div class="text-xs text-fjord-fg-dim mt-0.5">
              Installs rebuilds and minor updates overnight, with automatic rollback if one fails.
            </div>
          </div>
          <Switch checked={autoUpdateDefault} disabled={savingAutoUpdate} label="Keep new apps up to date" on:change={(e) => setAutoUpdateDefault(e.detail)} />
        </div>
      {/if}

      <!-- sticky footer so Back / Skip / Continue stay reachable on tall steps -->
      <div class="sticky bottom-0 z-10 flex items-center gap-3 mt-7 -mx-7 -mb-7 px-7 py-4 bg-fjord-card/95 backdrop-blur-sm border-t border-fjord-border rounded-b-xl shadow-[0_-6px_16px_-6px_rgba(0,0,0,0.2)]">
        {#if step > 0}
          <button on:click={back} disabled={navigating || busy} class="px-3 py-2 rounded-lg text-sm font-medium text-fjord-fg-muted hover:text-fjord-fg disabled:opacity-40">Back</button>
        {/if}
        <div class="flex-1"></div>
        {#if step < STEPS.length - 1}
          <button on:click={finish} disabled={finishing || busy} class="px-3 py-2 rounded-lg text-sm font-medium text-fjord-fg-dim hover:text-fjord-fg-secondary disabled:opacity-40">Skip setup</button>
          <button
            on:click={() => next()}
            disabled={navigating || busy || (step === 0 && needsUfsAck && !ackUfs)}
            class="flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium disabled:opacity-50 {step === 1 && setupPending > 0
              ? 'bg-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:bg-fjord-border/80'
              : 'bg-fjord-accent hover:bg-fjord-accent-hover text-white'}"
            >{#if navigating}<Spinner size={13} />{/if}{step === 0 && needsUfsAck ? 'Continue on UFS' : step === 1 && setupPending > 0 ? 'Continue anyway' : 'Continue'} <Icon name="chevron-right" size={14} /></button
          >
        {:else}
          <button
            on:click={finish}
            disabled={finishing || busy}
            class="flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50"
            >{#if finishing}<Spinner size={13} />{/if}Open the App Store</button
          >
        {/if}
      </div>
    </div>
  </div>
</div>

{#if pickDir}
  <DirPicker disallowRoot start={appData || appDataDefault || '/'} on:select={(e) => { appData = e.detail; pickDir = false; }} on:close={() => (pickDir = false)} />
{/if}

{#if warnIncompleteSetup}
  <ConfirmDialog
    title="Host setup is not finished"
    message="{setupPending} setup step{setupPending === 1 ? '' : 's'} still need to run. Apps may fail to start until you finish them here or later in System → Checks."
    confirmLabel="Continue anyway"
    on:confirm={() => {
      warnIncompleteSetup = false;
      next(true);
    }}
    on:cancel={() => (warnIncompleteSetup = false)}
  />
{/if}
