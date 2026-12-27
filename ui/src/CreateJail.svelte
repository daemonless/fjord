<script lang="ts">
  import { createEventDispatcher, onMount, tick } from 'svelte';
  import CreateModeSwitch from './CreateModeSwitch.svelte';
  import DirPicker from './DirPicker.svelte';
  import DistroMark from './DistroMark.svelte';
  import Icon from './Icon.svelte';
  import IconPickerModal from './IconPickerModal.svelte';
  import Spinner from './Spinner.svelte';
  import Switch from './Switch.svelte';
  import { actionOutcome } from './actions';
  import { initial, tile } from './appIcons';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';
  import { detectJailDistro } from './jailDistro';
  import {
    BUILT_IN_JAIL_NETS,
    filterAttachableNetworks,
    planEngineNetworkSync,
    resolveNetworkAfterSwitch,
    type JailNetItem,
  } from './jailNetworks';
  import type { PendingIconSelection } from './iconPicker';
  import { invalidateJailBases, peekJailBases, preloadJailBases } from './jailBases';
  import { offeredMountOptions } from './mountOptions';
  import { randomStackName } from './stacks';
  import { remoteKind } from './remote';
  import { toast } from './toast';

  type JailRelease = { version: string; arch?: string; name?: string; fetched?: boolean };
  type BaseEntry = {
    id: string;
    name: string;
    group?: string;
    repo: string;
    description?: string;
    recommended?: boolean;
    default_tag?: string;
    tags?: string[];
    os?: string[];
    keep_alive?: boolean;
  };
  type NetItem = JailNetItem;
  type EngineChoice = {
    name: string;
    available: boolean;
    enabled: boolean;
    canInstall?: boolean;
    persistentJails?: boolean;
    nativeReleases?: boolean;
    directorBundles?: boolean;
    linuxCompat?: boolean;
  };
  type FolderSetItem = { id: string; name: string; path?: string; folders?: string[] };
  type MountRow = { host: string; dest: string; readOnly: boolean; selinux: '' | 'z' | 'Z' };
  type LinuxSettings = {
    enabled: boolean;
    supported: boolean;
    ready: boolean;
    canInstall?: boolean;
    detail?: string;
  };

  export let hostOS = '';
  export let engines: EngineChoice[] = [];
  export let defaultEngine = 'podman';
  export let hostNetworks: NetItem[] = [];

  const dispatch = createEventDispatcher<{ close: void; created: { name: string; start: boolean }; 'engines-changed': void; 'switch-compose': void }>();
  let startAfterCreate = true;

  $: isFreeBSD = hostOS === 'freebsd';
  let fetchedEngines: EngineChoice[] | null = null;
  let fetchedDefaultEngine = '';
  let checkingEngines = !engines.some((e) => e.enabled && e.persistentJails);
  $: activeEngines = fetchedEngines ?? engines;
  $: activeDefaultEngine = fetchedDefaultEngine || defaultEngine;
  $: jailEngines = activeEngines.filter((e) => e.enabled && e.persistentJails);
  $: nativeReleaseRow = activeEngines.find((e) => e.nativeReleases || e.directorBundles);
  $: nativeReleaseEngine = jailEngines.find((e) => e.nativeReleases || e.directorBundles);

  // Unified selection key across all base types:
  // - OCI catalog base: "oci:<repo>"
  // - Native FreeBSD base.txz release: "rel:<version>"
  // - Custom OCI image reference: "__custom__"
  let selection = '';
  let userPickedCustom = false;
  let searchQuery = '';

  function isLinuxOnlyBase(b: BaseEntry): boolean {
    return !!b.os?.includes('linux') && !b.os?.includes('freebsd');
  }

  $: isNativeRelease = selection.startsWith('rel:');
  $: selectedReleaseVer = isNativeRelease ? selection.slice(4) : '';
  $: selectedReleaseObj = releases.find((r) => r.version === selectedReleaseVer);
  $: selectedBase =
    !isNativeRelease && selection.startsWith('oci:')
      ? bases.find((b) => `oci:${b.repo}` === selection)
      : undefined;

  $: availableOciEngines =
    isFreeBSD && selectedBase && isLinuxOnlyBase(selectedBase)
      ? jailEngines.filter((e) => e.linuxCompat !== false)
      : jailEngines;

  let ociEngine = '';
  $: if (availableOciEngines.length && (!ociEngine || !availableOciEngines.some((e) => e.name === ociEngine))) {
    ociEngine = availableOciEngines.find((e) => e.name === activeDefaultEngine)?.name ?? availableOciEngines[0].name;
  }
  $: effectiveEngine = isNativeRelease
    ? (nativeReleaseEngine?.name ?? '')
    : (ociEngine || activeDefaultEngine || 'podman');
  $: currentEngineObj = jailEngines.find((e) => e.name === effectiveEngine);
  $: isDirectorEngine = isNativeRelease || !!(currentEngineObj?.nativeReleases || currentEngineObj?.directorBundles);

  const initialSnap = peekJailBases();
  let releases: JailRelease[] = initialSnap?.releases ?? [];
  let loadingReleases = false;
  let bases: BaseEntry[] = initialSnap?.bases ?? [];
  let linuxDisabled = initialSnap?.linuxDisabled ?? false;
  let linuxSettings: LinuxSettings | null = null;
  let loadingBases = !initialSnap;
  let loadError = '';

  $: hasExplicitFreeBSDRecommended = bases.some((b) => !isLinuxOnlyBase(b) && b.recommended);
  function isRecommendedBase(b: BaseEntry): boolean {
    if (b.recommended) return true;
    if (isLinuxOnlyBase(b) || hasExplicitFreeBSDRecommended) return false;
    return b.repo.endsWith('/base-core') || b.repo.endsWith('/freebsd-runtime');
  }

  // Initialize default selection once bases arrive.
  $: if (!loadingBases) {
    const validOci = selection.startsWith('oci:') && bases.some((b) => `oci:${b.repo}` === selection);
    const validRel = selection.startsWith('rel:') && releases.some((r) => `rel:${r.version}` === selection);
    const validCustom = userPickedCustom && selection === '__custom__';
    if (!validOci && !validRel && !validCustom) {
      if (bases.length === 0 && releases.length === 0) {
        selection = '__custom__';
      } else if (isFreeBSD) {
        const rec = bases.find((b) => !isLinuxOnlyBase(b) && isRecommendedBase(b)) ?? bases[0];
        selection = rec ? `oci:${rec.repo}` : releases[0] ? `rel:${releases[0].version}` : '__custom__';
      } else {
        const rec = bases.find((b) => b.recommended) ?? bases[0];
        selection = rec ? `oci:${rec.repo}` : '__custom__';
      }
    }
  }

  // Group OCI bases preserving catalog order (FreeBSD groups first, Linux groups next),
  // lifting any recommended pick to the top of its group.
  $: groupedBases = ((): { group: string; osKind: 'freebsd' | 'linux'; items: BaseEntry[] }[] => {
    const order: string[] = [];
    const byGroup: Record<string, { osKind: 'freebsd' | 'linux'; items: BaseEntry[] }> = {};
    for (const b of bases) {
      const linux = isLinuxOnlyBase(b);
      const g = b.group || (linux ? 'Linux' : 'Other');
      if (!byGroup[g]) {
        byGroup[g] = { osKind: linux ? 'linux' : 'freebsd', items: [] };
        order.push(g);
      }
      byGroup[g].items.push(b);
    }
    return order.map((g) => ({
      group: g,
      osKind: byGroup[g].osKind,
      items: [...byGroup[g].items].sort((a, b) => Number(isRecommendedBase(b)) - Number(isRecommendedBase(a))),
    }));
  })();

  $: qLower = searchQuery.trim().toLowerCase();
  $: filteredGroups = groupedBases
    .map((g) => ({
      ...g,
      items: qLower
        ? g.items.filter(
            (b) =>
              b.name.toLowerCase().includes(qLower) ||
              (b.description || '').toLowerCase().includes(qLower) ||
              g.group.toLowerCase().includes(qLower),
          )
        : g.items,
    }))
    .filter((g) => g.items.length > 0);

  $: filteredReleases = qLower
    ? releases.filter(
        (r) =>
          r.version.toLowerCase().includes(qLower) ||
          'freebsd release base.txz appjail'.includes(qLower),
      )
    : releases;

  $: selectedBaseLabel = isNativeRelease
    ? (selectedReleaseVer || 'FreeBSD release')
    : selection === '__custom__'
      ? 'Custom image…'
      : (selectedBase?.name ?? 'Select a base…');

  $: selectedKindBadge = isNativeRelease
    ? 'base.txz'
    : selectedBase && isFreeBSD && isLinuxOnlyBase(selectedBase)
      ? 'Linux'
      : '';

  $: selectedDescription = isNativeRelease
    ? selectedReleaseObj?.fetched
      ? 'Full FreeBSD base system (/etc/rc, pkg, sshd, cron) cached locally via AppJail.'
      : 'Full FreeBSD base system (/etc/rc, pkg, sshd, cron) via AppJail. Downloads base.txz on first create.'
    : selection === '__custom__'
      ? 'Any OCI image from GHCR, Docker Hub, or a local registry.'
      : (selectedBase?.description ?? '');

  let baseMenuOpen = false;
  let baseButtonEl: HTMLButtonElement;
  let baseMenuEl: HTMLElement;
  let searchInputEl: HTMLInputElement;

  function baseMenuItems(): HTMLElement[] {
    return [...(baseMenuEl?.querySelectorAll<HTMLElement>('[role="menuitemradio"]:not(:disabled)') ?? [])];
  }

  async function toggleBaseMenu() {
    baseMenuOpen = !baseMenuOpen;
    if (!baseMenuOpen) {
      searchQuery = '';
      return;
    }
    await tick();
    if (searchInputEl) {
      searchInputEl.focus();
    } else {
      const all = baseMenuItems();
      const active = all.find((i) => i.getAttribute('aria-checked') === 'true') ?? all[0];
      active?.focus();
    }
  }

  function closeBaseMenu() {
    baseMenuOpen = false;
    searchQuery = '';
    baseButtonEl?.focus();
  }

  function chooseItem(val: string) {
    const changed = selection !== val;
    userPickedCustom = val === '__custom__';
    selection = val;
    if (changed && !val.startsWith('rel:')) baseTag = '';
    baseMenuOpen = false;
    searchQuery = '';
    baseButtonEl?.focus();
  }

  function onBaseMenuKey(e: KeyboardEvent) {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    const all = baseMenuItems();
    if (!all.length) return;
    const at = e.target as HTMLElement;
    if (at === searchInputEl) {
      e.preventDefault();
      (e.key === 'ArrowDown' ? all[0] : all[all.length - 1])?.focus();
      return;
    }
    if (at.getAttribute('role') !== 'menuitemradio') return;
    const i = all.indexOf(at);
    if (i < 0) return;
    e.preventDefault();
    const next = all[(i + (e.key === 'ArrowDown' ? 1 : all.length - 1)) % all.length];
    next?.focus();
    next?.scrollIntoView({ block: 'nearest' });
  }

  let tagsByRepo: Record<string, string[]> = {};
  let loadingTags = false;
  let baseTag = '';
  let tagSeq = 0;

  async function loadTags(base: BaseEntry) {
    const repo = base.repo;
    const preferred = base.default_tag;
    if (!repo) return;
    if (base.tags && base.tags.length > 0) {
      ++tagSeq;
      if (!tagsByRepo[repo]) {
        tagsByRepo = { ...tagsByRepo, [repo]: base.tags };
      }
      const list = tagsByRepo[repo];
      if (!list.includes(baseTag)) {
        baseTag = preferred && list.includes(preferred) ? preferred : (list[0] ?? (preferred || 'latest'));
      }
      loadingTags = false;
      return;
    }
    if (tagsByRepo[repo]) {
      ++tagSeq;
      const list = tagsByRepo[repo];
      if (!list.includes(baseTag)) {
        baseTag = preferred && list.includes(preferred) ? preferred : (list[0] ?? (preferred || 'latest'));
      }
      loadingTags = false;
      return;
    }
    const seq = ++tagSeq;
    loadingTags = true;
    try {
      const q = new URLSearchParams({ image: repo });
      if (preferred) q.set('preferred', preferred);
      const r = await fetch(`/api/jails/base-tags?${q.toString()}`);
      if (seq !== tagSeq || selectedBase?.repo !== repo) return;
      if (!r.ok) {
        const fb = preferred || 'latest';
        tagsByRepo = { ...tagsByRepo, [repo]: [fb] };
        baseTag = fb;
        return;
      }
      const d: { tags?: string[] } = await r.json();
      const tags = d.tags && d.tags.length ? d.tags : [preferred || 'latest'];
      tagsByRepo = { ...tagsByRepo, [repo]: tags };
      baseTag = preferred && tags.includes(preferred) ? preferred : tags[0];
    } catch {
      if (seq !== tagSeq || selectedBase?.repo !== repo) return;
      const fb = preferred || 'latest';
      tagsByRepo = { ...tagsByRepo, [repo]: [fb] };
      baseTag = fb;
    } finally {
      if (seq === tagSeq) loadingTags = false;
    }
  }

  $: if (!isNativeRelease && selectedBase?.repo) loadTags(selectedBase);
  $: availableTags = selectedBase?.repo ? (tagsByRepo[selectedBase.repo] ?? []) : [];

  let customImage = '';
  let customKeepAlive = true;

  $: resolvedRef = isNativeRelease
    ? selectedReleaseVer
    : selection === '__custom__'
      ? customImage.trim()
      : selectedBase && baseTag
        ? `${selectedBase.repo}:${baseTag}`
        : '';

  let networks: NetItem[] = [];
  let defaultFor: Record<string, string> = {};
  let userPickedNet = false;

  let name = '';
  let pendingIcon: PendingIconSelection | null = null;
  let pendingIconBroken = false;
  $: if (pendingIcon?.previewUrl) pendingIconBroken = false;
  let showIconPicker = false;
  let jailType: 'thin' | 'thick' = 'thin';
  let network = 'bridge';
  let staticIP = '';
  let packagesText = '';
  let webPort = '';
  let allowMlock = false;
  let allowRawSockets = false;
  let allowSysvipc = false;

  let showOptions = false;
  let showAdvancedFold = false;

  let mountRows: MountRow[] = [];
  let hasSELinux = false;
  let folderSets: FolderSetItem[] = [];
  let appDataLocations: string[] = [];
  let appDataChoice = '';
  $: storageBase = appDataChoice || appDataLocations[0] || '/containers';
  let pickRowIdx: number | null = null;
  let skippedRemoteNote = '';

  function addMountRow() {
    mountRows = [...mountRows, { host: '', dest: '', readOnly: false, selinux: hasSELinux ? 'z' : '' }];
  }

  function removeMountRow(idx: number) {
    mountRows = mountRows.filter((_, i) => i !== idx);
  }

  function expandSetPath(p: string): string {
    const slug = cleanName || 'jail';
    return p
      .replace(/\{\{\s*appdata\s*\}\}/gi, storageBase)
      .replace(/\{\{\s*stack\s*\}\}/gi, slug);
  }

  function applyFolderSet(setId: string) {
    if (!setId) return;
    const fs = folderSets.find((s) => s.id === setId);
    if (!fs) return;
    const rawList = (fs.folders && fs.folders.length ? fs.folders : fs.path ? [fs.path] : [])
      .map((x) => x.trim())
      .filter(Boolean);
    const localPaths: string[] = [];
    let skippedRemote = 0;
    for (const p of rawList) {
      if (remoteKind(p)) {
        skippedRemote++;
      } else {
        localPaths.push(expandSetPath(p));
      }
    }
    if (skippedRemote > 0) {
      skippedRemoteNote = `NFS and SMB shares in "${fs.name}" can be added on the Resources tab after creation.`;
    }
    if (!localPaths.length) return;
    const baseSlug = fs.name.trim().toLowerCase().replace(/[^a-z0-9_-]+/g, '-').replace(/^-+|-+$/g, '') || 'data';
    const next = [...mountRows.filter((r) => r.host.trim() || r.dest.trim())];
    for (const hostPath of localPaths) {
      const leaf = hostPath.split('/').filter(Boolean).pop() || baseSlug;
      const destPath = localPaths.length === 1 ? `/${baseSlug}` : `/${baseSlug}/${leaf}`;
      if (!next.some((r) => r.host === hostPath && r.dest === destPath)) {
        next.push({ host: hostPath, dest: destPath, readOnly: false, selinux: hasSELinux ? 'z' : '' });
      }
    }
    mountRows = next;
  }

  $: mountProblem = ((): string => {
    for (const r of mountRows) {
      const h = r.host.trim();
      const d = r.dest.trim();
      if (!h && !d) continue;
      if (!h || !d) return 'Fill in both the host path and mount path inside the ' + (isFreeBSD ? 'jail' : 'container') + ', or remove the incomplete folder row.';
      if (!h.startsWith('/') || !d.startsWith('/')) return 'Folder paths must start with /.';
      if (h === '/' || d === '/') return 'Mounting / directly is not allowed.';
    }
    return '';
  })();

  $: portProblem = ((): string => {
    const raw = webPort.trim();
    if (!raw || !builtInNets.has(network) || network === 'none') return '';
    if (!/^\d+$/.test(raw)) return 'Web port must be a number between 1 and 65535.';
    const n = Number(raw);
    if (n < 1 || n > 65535) return 'Web port must be between 1 and 65535.';
    return '';
  })();

  $: activeMounts = mountRows.filter((r) => r.host.trim() && r.dest.trim());
  $: parsedPackages = packagesText.trim() ? packagesText.trim().split(/[\s,]+/).filter(Boolean) : [];

  let creating = false;
  let errorMsg = '';
  let output = '';

  const builtInNets = BUILT_IN_JAIL_NETS;

  $: if (isDirectorEngine && (network === 'host' || network === 'none')) {
    network = 'bridge';
  }

  $: cleanName = name.trim().toLowerCase().replace(/[^a-z0-9_-]+/g, '-').replace(/^[-_]+|[-_]+$/g, '');
  $: canSubmit =
    !creating &&
    !loadingBases &&
    (isNativeRelease || !loadingTags) &&
    !!cleanName &&
    cleanName !== 'reorder' &&
    !!resolvedRef &&
    !!effectiveEngine &&
    !mountProblem &&
    !portProblem;
  $: blockReason = creating || loadingBases || (!isNativeRelease && loadingTags)
    ? ''
    : cleanName === 'reorder'
      ? '"reorder" is reserved; pick another name.'
      : !cleanName
        ? 'Enter a name to continue.'
        : !resolvedRef
          ? 'Choose a base image to continue.'
          : !effectiveEngine
            ? 'No compatible engine is enabled.'
            : mountProblem
              ? mountProblem
              : portProblem
                ? portProblem
                : '';
  $: showAdvanced = isFreeBSD || (!isNativeRelease && availableOciEngines.length > 1);

  $: networkSummary =
    network === 'bridge'
      ? webPort.trim() && !portProblem
        ? `bridge (NAT, port ${webPort.trim()})`
        : 'bridge (NAT)'
      : network === 'host'
        ? 'host network'
        : network === 'none'
          ? 'none (isolated)'
          : staticIP.trim()
            ? `${network} (${staticIP.trim()})`
            : `${network} (own LAN address)`;

  let basesSeq = 0;
  let loadedOciBasesFor = '';
  let loadedNetsFor = '';
  let lastSyncedHostNets: NetItem[] | null = null;
  let netSyncSeq = 0;
  let loadedReleasesFor = '';

  // Fast path (~2 ms from cached catalog.json, or 0 ms when already warm in
  // jailBases): never waits on /api/networks, /api/engine, or doctor checks.
  async function loadOciBases(eng: string, force = false) {
    const seq = ++basesSeq;
    loadedOciBasesFor = eng || '__default__';
    if (bases.length === 0) loadingBases = true;
    loadError = '';
    try {
      const snap = await preloadJailBases(eng, force);
      if (seq !== basesSeq) return;
      if (snap) {
        bases = snap.bases;
        if (snap.releases.length) releases = snap.releases;
        linuxDisabled = snap.linuxDisabled;
      } else {
        loadError = 'Could not load bases.';
      }
    } catch (e) {
      if (seq !== basesSeq) return;
      loadError = e instanceof Error ? e.message : 'Could not load bases.';
    } finally {
      if (seq === basesSeq) loadingBases = false;
    }
  }

  async function loadNativeReleases(eng: string) {
    if (!eng || loadedReleasesFor === eng) return;
    loadedReleasesFor = eng;
    loadingReleases = true;
    try {
      const r = await fetch(`/api/jails/bases?engine=${encodeURIComponent(eng)}`);
      if (r.ok) {
        const d = await r.json();
        releases = d.releases || [];
      }
    } catch {
    } finally {
      loadingReleases = false;
    }
  }

  async function syncNetworksFor(eng: string, defEng: string, hostNets: NetItem[]) {
    const plan = planEngineNetworkSync({ loadedNetsFor, lastSyncedHostNets }, eng, defEng, hostNets);
    if (plan.action === 'noop') return;
    const seq = ++netSyncSeq;
    loadedNetsFor = eng;
    if (plan.action === 'use-host') {
      lastSyncedHostNets = hostNets;
      networks = plan.networks;
      applyDefaultNet(eng);
      return;
    }
    try {
      const nr = await fetch(`/api/networks?engine=${encodeURIComponent(eng)}`);
      if (seq !== netSyncSeq || loadedNetsFor !== eng) return;
      if (nr.ok) {
        const list: NetItem[] = await nr.json();
        networks = filterAttachableNetworks(list);
      } else {
        networks = [];
      }
      applyDefaultNet(eng);
    } catch {
      if (seq === netSyncSeq && loadedNetsFor === eng) {
        networks = [];
        applyDefaultNet(eng);
      }
    }
  }

  function applyDefaultNet(eng: string) {
    const prevNet = network;
    const resolved = resolveNetworkAfterSwitch({
      engine: eng,
      currentNetwork: network,
      availableNetworks: networks,
      defaultFor,
      userPickedNet,
      isDirectorEngine,
    });
    network = resolved.network;
    userPickedNet = resolved.userPickedNet;
    if (network !== prevNet) {
      staticIP = '';
    }
  }

  let enablingNativeEngine = false;
  let enablingLinux = false;

  async function refreshEngines() {
    checkingEngines = true;
    try {
      const hadJailEngine = jailEngines.length > 0;
      const er = await fetch('/api/engine');
      if (!er.ok) return;
      const ed = await er.json();
      if (Array.isArray(ed.engines)) fetchedEngines = ed.engines;
      if (ed.default) fetchedDefaultEngine = ed.default;
      const nowHasJailEngine = Array.isArray(ed.engines) && ed.engines.some((e: EngineChoice) => e.enabled && e.persistentJails);
      if (!hadJailEngine && nowHasJailEngine) {
        invalidateJailBases();
        loadedOciBasesFor = '';
        loadOciBases(ed.default || '', true);
        dispatch('engines-changed');
      }
    } finally {
      checkingEngines = false;
    }
  }

  async function refreshLinuxSettings() {
    try {
      const lr = await fetch('/api/settings/linux-containers');
      if (lr.ok) linuxSettings = await lr.json();
    } catch {}
  }

  async function enableNativeEngine() {
    const target = nativeReleaseRow?.name || 'appjail';
    enablingNativeEngine = true;
    errorMsg = '';
    try {
      const res = await fetch('/api/engine/toggle', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: target, enabled: true }),
      });
      if (!res.ok) {
        const raw = (await res.text()).trim();
        throw new Error(raw || `HTTP ${res.status}`);
      }
      await refreshEngines();
      loadedReleasesFor = '';
      if (target) loadNativeReleases(target);
      dispatch('engines-changed');
      toast(`${target} enabled`, { kind: 'success' });
    } catch (e) {
      toast(e instanceof Error ? e.message : `Could not enable ${target}`, { kind: 'error' });
    } finally {
      enablingNativeEngine = false;
    }
  }

  async function enableLinuxContainers() {
    enablingLinux = true;
    errorMsg = '';
    try {
      const res = await fetch('/api/settings/linux-containers', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled: true }),
      });
      if (!res.ok) {
        const raw = (await res.text()).trim();
        throw new Error(raw || `HTTP ${res.status}`);
      }
      linuxSettings = await res.json();
      await fetch('/api/catalog/refresh', { method: 'POST' }).catch(() => {});
      invalidateJailBases();
      loadedOciBasesFor = '';
      await loadOciBases(ociEngine || activeDefaultEngine, true);
      toast('Linux containers enabled', { kind: 'success' });
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Could not enable Linux containers', { kind: 'error' });
    } finally {
      enablingLinux = false;
    }
  }

  onMount(() => {
    // 1. Read from shared jailBases cache (0 ms if warm, ~2 ms first slot if cold).
    loadOciBases('');

    // 2. Refresh /api/engine whenever parent has not loaded an enabled persistent-jail
    //    engine yet (e.g. right after first-run Setup or Settings -> Extensions).
    if (!engines.length || !engines.some((e) => e.enabled && e.persistentJails)) {
      refreshEngines();
    } else {
      checkingEngines = false;
    }
    fetch('/api/settings/network')
      .then((r) => (r.ok ? r.json() : null))
      .then((d) => {
        if (d) {
          defaultFor = d.forEngine || {};
          if (effectiveEngine) applyDefaultNet(effectiveEngine);
        }
      })
      .catch(() => {});
    fetch('/api/settings/storage')
      .then((r) => (r.ok ? r.json() : null))
      .then((sd) => {
        const locs: string[] = (sd?.locations || sd?.appDataLocations || (sd?.base ? [sd.base] : [])).filter(Boolean);
        if (locs.length) {
          appDataLocations = locs;
          appDataChoice = locs[0];
        }
      })
      .catch(() => {});
    fetch('/api/folder-sets')
      .then((r) => (r.ok ? r.json() : null))
      .then((fd) => {
        if (fd?.sets) folderSets = fd.sets;
      })
      .catch(() => {});
    offeredMountOptions()
      .then((opts) => {
        hasSELinux = opts.some((o) => o.name === 'z');
        if (hasSELinux) {
          mountRows = mountRows.map((r) => (!r.host && !r.dest && !r.selinux ? { ...r, selinux: 'z' } : r));
        }
      })
      .catch(() => {});
  });

  $: if (ociEngine && ociEngine !== loadedOciBasesFor && loadedOciBasesFor !== '__default__') {
    loadOciBases(ociEngine);
  }
  $: if (isFreeBSD && nativeReleaseEngine?.name && nativeReleaseEngine.name !== loadedReleasesFor) {
    loadNativeReleases(nativeReleaseEngine.name);
  }
  $: if (effectiveEngine) {
    syncNetworksFor(effectiveEngine, activeDefaultEngine, hostNetworks);
  }
  $: if (isFreeBSD && linuxDisabled && !linuxSettings) {
    refreshLinuxSettings();
  }

  async function submit() {
    if (!canSubmit) return;
    creating = true;
    errorMsg = '';
    output = '';

    const allow: string[] = [];
    if (isFreeBSD) {
      if (allowMlock) allow.push('allow.mlock');
      if (allowRawSockets) allow.push('allow.raw_sockets');
      if (allowSysvipc) allow.push('allow.sysvipc');
    }

    const mounts = activeMounts.map((r) => {
      const opts: string[] = [];
      if (r.readOnly) opts.push('ro');
      if (hasSELinux && (r.selinux === 'z' || r.selinux === 'Z')) opts.push(r.selinux);
      return `${r.host.trim()}:${r.dest.trim()}${opts.length ? ':' + opts.join(',') : ''}`;
    });
    const sendIP = !builtInNets.has(network) ? staticIP.trim() : '';
    const canSendPort = network === 'bridge' || network === 'host';
    const portNum = canSendPort && webPort.trim() ? Number(webPort.trim()) : 0;

    const keepAlive = isNativeRelease
      ? false
      : selection === '__custom__'
        ? customKeepAlive
        : !!selectedBase?.keep_alive;
    const platform = !isNativeRelease && isFreeBSD && selectedBase && isLinuxOnlyBase(selectedBase) ? 'linux' : '';

    try {
      const res = await fetchWithStepUp(
        '/api/jails/create',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            name: cleanName,
            displayName: name.trim(),
            engine: effectiveEngine,
            release: resolvedRef,
            type: isNativeRelease ? jailType : undefined,
            platform,
            keepAlive,
            network,
            ip: sendIP,
            allow,
            mounts,
            packages: parsedPackages,
            webPort: Number.isFinite(portNum) && portNum > 0 ? portNum : 0,
            start: startAfterCreate ? undefined : false,
            ...(pendingIcon ? { icon: pendingIcon.request } : {}),
          }),
        },
        isFreeBSD
          ? 'Confirm your password to create this jail with host-level access.'
          : 'Confirm your password to create this container with host-level access.',
      );
      if (!res.ok) {
        const msg = (await res.text()).trim();
        if (isStepUpCancelled(res.status, msg)) return;
        errorMsg = msg || `Create failed (HTTP ${res.status})`;
        return;
      }
      if (res.body) {
        const reader = res.body.getReader();
        const dec = new TextDecoder();
        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          output += dec.decode(value, { stream: true });
        }
        output += dec.decode();
      }
      const outcome = actionOutcome(
        output,
        isFreeBSD
          ? 'Jail creation failed. Check the output below.'
          : 'Container creation failed. Check the output below.',
      );
      if (outcome.status === 'error') {
        errorMsg = outcome.message;
      } else {
        dispatch('created', { name: cleanName, start: startAfterCreate });
      }
    } catch (e) {
      errorMsg = e instanceof Error ? e.message : String(e);
    } finally {
      creating = false;
    }
  }
</script>

<svelte:window on:keydown={(e) => baseMenuOpen && e.key === 'Escape' && closeBaseMenu()} />

<!-- Full-width scroll container with overflow-x-hidden so wide menus never trigger horizontal scrolling -->
<div class="flex-1 min-h-0 w-full overflow-y-auto overflow-x-hidden">
  <div class="px-4 py-4 sm:p-6 max-w-3xl w-full mx-auto">
    <div class="flex items-center justify-between gap-4 mb-4">
      <h1 class="text-xl font-bold text-fjord-fg">Create your own</h1>
      <button
        type="button"
        on:click={() => dispatch('close')}
        class="px-3 py-1.5 rounded-lg text-sm bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary"
      >Back</button>
    </div>
    <div class="mb-5">
      <CreateModeSwitch mode="jail" {isFreeBSD} on:change={(e) => e.detail === 'compose' && dispatch('switch-compose')} />
    </div>

    {#if !loadingBases && !checkingEngines && activeEngines.length > 0 && jailEngines.length === 0}
      <div class="bg-fjord-card border border-fjord-border rounded-xl p-6 text-sm text-fjord-fg-muted">
        No enabled engine on this host supports persistent {isFreeBSD ? 'jails' : 'containers'}.
      </div>
    {:else}
      <form on:submit|preventDefault={submit} class="bg-fjord-card border border-fjord-border rounded-xl p-5 space-y-4">
        {#if loadError}
          <div class="flex items-center justify-between gap-3 bg-fjord-danger/10 border border-fjord-danger/40 text-fjord-danger rounded-lg px-3 py-2 text-xs">
            <span>{loadError}</span>
            <button
              type="button"
              on:click={() => loadOciBases(ociEngine || activeDefaultEngine)}
              class="px-2.5 py-1 rounded bg-fjord-card border border-fjord-border text-fjord-fg hover:bg-fjord-border"
            >Retry</button>
          </div>
        {/if}

        <div class="grid grid-cols-1 sm:grid-cols-12 gap-4 items-start">
          <div class="sm:col-span-6">
            <label for="cj-name" class="block text-sm font-medium text-fjord-fg-strong mb-1">Name</label>
            <div class="flex items-center gap-2">
              <button
                type="button"
                on:click={() => (showIconPicker = true)}
                title={pendingIcon ? `Icon: ${pendingIcon.label} (click to change)` : 'Choose icon'}
                aria-label="Choose icon"
                class="relative group w-9 h-9 rounded-lg border border-fjord-border bg-fjord-inset hover:border-fjord-accent flex items-center justify-center shrink-0 overflow-hidden transition-colors cursor-pointer"
              >
                {#if pendingIcon && !pendingIconBroken}
                  <img src={pendingIcon.previewUrl} alt="" class="w-6 h-6 object-contain" on:error={() => (pendingIconBroken = true)} />
                {:else if name.trim()}
                  <span
                    class="w-full h-full flex items-center justify-center text-sm font-bold text-white"
                    style="background:{tile(name.trim())}"
                  >{initial(name.trim())}</span>
                {:else}
                  <Icon name="image" size={16} class="text-fjord-fg-muted" />
                {/if}
                <span
                  class="absolute inset-0 bg-black/50 opacity-0 group-hover:opacity-100 group-focus-visible:opacity-100 flex items-center justify-center text-white transition-opacity"
                  aria-hidden="true"
                >
                  <Icon name="pencil" size={12} />
                </span>
              </button>
              <input
                id="cj-name"
                type="text"
                bind:value={name}
                placeholder="e.g. devbox"
                class="flex-1 min-w-0 bg-fjord-inset border rounded-lg px-3 py-2 text-sm text-fjord-fg focus:outline-none focus:border-fjord-accent {name.trim() && (!cleanName || cleanName === 'reorder') ? 'border-fjord-danger/60' : 'border-fjord-border'}"
              />
              <button
                type="button"
                on:click={() => (name = randomStackName([name]))}
                title="Roll another name"
                aria-label="Roll another name"
                class="w-9 h-9 rounded-lg border border-fjord-border bg-fjord-inset hover:border-fjord-accent text-fjord-fg-muted hover:text-fjord-fg flex items-center justify-center shrink-0 transition-colors cursor-pointer"
              >
                <Icon name="refresh" size={14} />
              </button>
            </div>
            {#if name.trim() && cleanName === 'reorder'}
              <p class="mt-1 text-xs text-fjord-danger">"reorder" is reserved; pick another name.</p>
            {:else if name.trim() && !cleanName}
              <p class="mt-1 text-xs text-fjord-danger">Use letters, digits, dashes, or underscores.</p>
            {/if}
          </div>

          <div class="sm:col-span-6">
            <label for="cj-base" class="block text-sm font-medium text-fjord-fg-strong mb-1">Base</label>
            {#if loadingBases}
              <div class="bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm text-fjord-fg-muted flex items-center gap-2">
                <Spinner size={14} /> Loading bases…
              </div>
            {:else}
              <div class="relative flex flex-col sm:flex-row sm:items-stretch gap-2 sm:gap-0">
                <button
                  id="cj-base"
                  bind:this={baseButtonEl}
                  type="button"
                  aria-haspopup="menu"
                  aria-expanded={baseMenuOpen}
                  on:click={toggleBaseMenu}
                  class="flex-1 min-w-0 flex items-center justify-between gap-2 bg-fjord-inset border border-fjord-border {!isNativeRelease && (selection === '__custom__' || !selectedBase) ? 'rounded-lg' : 'rounded-lg sm:rounded-r-none sm:border-r-0'} px-3 py-2 text-sm text-left text-fjord-fg hover:border-fjord-fg-faint focus:outline-none focus:border-fjord-accent"
                >
                  <span class="flex items-center gap-2 min-w-0">
                    {#if isNativeRelease}
                      <DistroMark distro={detectJailDistro(selectedReleaseVer || '15.0-RELEASE')} size={15} tile={false} />
                    {:else if selectedBase}
                      <DistroMark distro={detectJailDistro(selectedBase.repo, { hostOS, linuxCompat: isLinuxOnlyBase(selectedBase) })} size={15} tile={false} />
                    {/if}
                    <span class="truncate">{selectedBaseLabel}</span>
                    {#if selectedKindBadge}
                      <span class="shrink-0 text-[10px] px-1.5 py-0.5 rounded bg-fjord-card border border-fjord-border text-fjord-fg-muted">{selectedKindBadge}</span>
                    {/if}
                  </span>
                  <span aria-hidden="true" class="text-fjord-fg-dim shrink-0">▾</span>
                </button>

                {#if baseMenuOpen}
                  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
                  <div class="fixed inset-0 z-20" on:click={closeBaseMenu}></div>
                  <!-- Right-anchored (right-0) with overflow-x-hidden so it opens inward over the card and never overflows right -->
                  <!-- svelte-ignore a11y-no-noninteractive-element-interactions -->
                  <div
                    bind:this={baseMenuEl}
                    role="menu"
                    tabindex="-1"
                    on:keydown={onBaseMenuKey}
                    class="absolute z-30 right-0 top-full mt-1 w-[min(27rem,calc(100vw-3rem))] max-h-[min(28rem,calc(100vh-10rem))] overflow-y-auto overflow-x-hidden bg-fjord-card border border-fjord-border rounded-xl shadow-2xl py-1.5"
                  >
                    <div class="px-3 py-1.5 border-b border-fjord-border/60 sticky top-0 bg-fjord-card z-10">
                      <input
                        bind:this={searchInputEl}
                        type="text"
                        bind:value={searchQuery}
                        placeholder={isFreeBSD ? 'Filter FreeBSD, base.txz, or Linux bases…' : 'Filter bases…'}
                        aria-label="Filter bases"
                        class="w-full bg-fjord-inset border border-fjord-border rounded-md px-2.5 py-1 text-xs text-fjord-fg focus:outline-none focus:border-fjord-accent"
                      />
                    </div>

                    {#each filteredGroups as g, gi}
                      <div class="px-3 pt-2 pb-1 flex items-center justify-between gap-2 text-[11px] font-semibold uppercase tracking-wider text-fjord-fg-dim {gi > 0 ? 'border-t border-fjord-border/60 mt-1' : ''}">
                        <span class="truncate">{g.group}</span>
                      </div>
                      {#each g.items as b (b.repo)}
                        {@const active = selection === `oci:${b.repo}`}
                        <button
                          type="button"
                          role="menuitemradio"
                          aria-checked={active}
                          on:click={() => chooseItem(`oci:${b.repo}`)}
                          class="w-full flex items-start gap-2.5 px-3 py-2 text-left whitespace-normal hover:bg-fjord-border/50 focus:outline-none focus:bg-fjord-border/50 {active ? 'bg-fjord-border/30' : ''}"
                        >
                          <span
                            class="mt-1 w-3 h-3 shrink-0 rounded-full border {active
                              ? 'border-fjord-accent bg-fjord-accent shadow-[inset_0_0_0_2px_var(--color-fjord-card)]'
                              : 'border-fjord-fg-faint'}"
                          ></span>
                          <span class="flex flex-col flex-1 min-w-0">
                            <span class="flex items-center justify-between gap-2 min-w-0">
                              <span class="flex items-center gap-2 min-w-0">
                                <DistroMark distro={detectJailDistro(b.repo, { hostOS, linuxCompat: isLinuxOnlyBase(b) })} size={15} tile={false} />
                                <span class="text-sm font-medium text-fjord-fg-body truncate">{b.name}</span>
                              </span>
                              {#if isRecommendedBase(b)}
                                <span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-accent/15 text-fjord-accent shrink-0">Recommended</span>
                              {/if}
                            </span>
                            {#if b.description}
                              <span class="text-xs text-fjord-fg-dim leading-snug break-words">{b.description}</span>
                            {/if}
                          </span>
                        </button>
                      {/each}
                    {/each}

                    {#if isFreeBSD && (!qLower || filteredReleases.length > 0 || !nativeReleaseEngine)}
                      <div class="px-3 pt-2 pb-1 flex items-center justify-between gap-2 text-[11px] font-semibold uppercase tracking-wider text-fjord-fg-dim border-t border-fjord-border/60 mt-1">
                        <span class="truncate">FreeBSD Release (base.txz)</span>
                        <span class="shrink-0 text-[10px] font-normal normal-case px-1.5 py-0.25 rounded bg-fjord-inset text-fjord-fg-muted">AppJail</span>
                      </div>
                      {#if !nativeReleaseEngine}
                        <div class="px-3 py-2 flex items-center justify-between gap-2 text-xs text-fjord-fg-dim">
                          <span class="min-w-0">{nativeReleaseRow && !nativeReleaseRow.available ? 'AppJail is not installed.' : 'AppJail is turned off.'}</span>
                          {#if nativeReleaseRow?.available}
                            <button
                              type="button"
                              on:click={enableNativeEngine}
                              disabled={enablingNativeEngine}
                              class="shrink-0 px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-warning/15 text-fjord-warning border border-fjord-warning/40 hover:bg-fjord-warning/25 disabled:opacity-40"
                            >{enablingNativeEngine ? 'Enabling…' : 'Enable AppJail'}</button>
                          {:else}
                            <a href="#/settings/extensions" on:click={() => (baseMenuOpen = false)} class="shrink-0 text-fjord-accent hover:underline">Open Extensions</a>
                          {/if}
                        </div>
                      {:else if loadingReleases && releases.length === 0}
                        <div class="px-3 py-2 flex items-center gap-2 text-xs text-fjord-fg-dim">
                          <Spinner size={12} /> Checking FreeBSD releases…
                        </div>
                      {:else}
                        {#each filteredReleases as r (r.version)}
                          {@const active = selection === `rel:${r.version}`}
                          <button
                            type="button"
                            role="menuitemradio"
                            aria-checked={active}
                            on:click={() => chooseItem(`rel:${r.version}`)}
                            class="w-full flex items-start gap-2.5 px-3 py-2 text-left whitespace-normal hover:bg-fjord-border/50 focus:outline-none focus:bg-fjord-border/50 {active ? 'bg-fjord-border/30' : ''}"
                          >
                            <span
                              class="mt-1 w-3 h-3 shrink-0 rounded-full border {active
                                ? 'border-fjord-accent bg-fjord-accent shadow-[inset_0_0_0_2px_var(--color-fjord-card)]'
                                : 'border-fjord-fg-faint'}"
                            ></span>
                            <span class="flex flex-col flex-1 min-w-0">
                              <span class="flex items-center justify-between gap-2 min-w-0">
                                <span class="flex items-center gap-2 min-w-0">
                                  <DistroMark distro={detectJailDistro(r.version)} size={15} tile={false} />
                                  <span class="text-sm font-medium text-fjord-fg-body truncate">{r.version}</span>
                                </span>
                                <span class="shrink-0 text-[10px] px-1.5 py-0.5 rounded {r.fetched ? 'bg-fjord-success/15 text-fjord-success' : 'bg-fjord-inset text-fjord-fg-dim'}">
                                  {r.fetched ? 'cached' : 'downloads on create'}
                                </span>
                              </span>
                              <span class="text-xs text-fjord-fg-dim leading-snug break-words">Full FreeBSD base system (/etc/rc, pkg, sshd, cron) without container layers.</span>
                            </span>
                          </button>
                        {/each}
                      {/if}
                    {/if}

                    {#if isFreeBSD && linuxDisabled}
                      <div class="px-3 pt-2 pb-1 flex items-center justify-between gap-2 text-[11px] font-semibold uppercase tracking-wider text-fjord-fg-dim border-t border-fjord-border/60 mt-1">
                        <span class="truncate">Linux (Ubuntu, Debian, Alpine…)</span>
                      </div>
                      <div class="px-3 py-2 flex items-center justify-between gap-2 text-xs text-fjord-fg-dim">
                        <span class="min-w-0">{linuxSettings && !linuxSettings.ready ? 'Linuxulator is not set up.' : 'Linux containers are turned off.'}</span>
                        {#if !linuxSettings || linuxSettings.ready}
                          <button
                            type="button"
                            on:click={enableLinuxContainers}
                            disabled={enablingLinux}
                            class="shrink-0 px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-warning/15 text-fjord-warning border border-fjord-warning/40 hover:bg-fjord-warning/25 disabled:opacity-40"
                          >{enablingLinux ? 'Enabling…' : 'Enable Linux'}</button>
                        {:else}
                          <a href="#/settings/extensions" on:click={() => (baseMenuOpen = false)} class="shrink-0 text-fjord-accent hover:underline">Open Extensions</a>
                        {/if}
                      </div>
                    {/if}

                    <div class="px-3 pt-2 pb-1 text-[11px] font-semibold uppercase tracking-wider text-fjord-fg-dim border-t border-fjord-border/60 mt-1">
                      Other
                    </div>
                    <button
                      type="button"
                      role="menuitemradio"
                      aria-checked={selection === '__custom__'}
                      on:click={() => chooseItem('__custom__')}
                      class="w-full flex items-start gap-2.5 px-3 py-2 text-left whitespace-normal hover:bg-fjord-border/50 focus:outline-none focus:bg-fjord-border/50 {selection === '__custom__' ? 'bg-fjord-border/30' : ''}"
                    >
                      <span
                        class="mt-1 w-3 h-3 shrink-0 rounded-full border {selection === '__custom__'
                          ? 'border-fjord-accent bg-fjord-accent shadow-[inset_0_0_0_2px_var(--color-fjord-card)]'
                          : 'border-fjord-fg-faint'}"
                      ></span>
                      <span class="flex flex-col flex-1 min-w-0">
                        <span class="text-sm font-medium text-fjord-fg-body">Custom image…</span>
                        <span class="text-xs text-fjord-fg-dim leading-snug break-words">Any OCI image from GHCR, Docker Hub, or a local registry.</span>
                      </span>
                    </button>
                  </div>
                {/if}

                {#if isNativeRelease}
                  <select
                    aria-label="Jail type"
                    bind:value={jailType}
                    class="shrink-0 w-full sm:w-28 bg-fjord-inset border border-fjord-border rounded-lg sm:rounded-l-none sm:rounded-r-lg px-2.5 py-2 text-sm text-fjord-fg-secondary focus:outline-none focus:border-fjord-accent"
                  >
                    <option value="thin">Thin</option>
                    <option value="thick">Thick</option>
                  </select>
                {:else if selection !== '__custom__' && selectedBase}
                  {#if loadingTags}
                    <div class="shrink-0 w-full sm:w-32 bg-fjord-inset border border-fjord-border rounded-lg sm:rounded-l-none sm:rounded-r-lg px-2.5 py-2 text-xs text-fjord-fg-muted flex items-center gap-1.5">
                      <Spinner size={12} /> tags…
                    </div>
                  {:else}
                    <select
                      aria-label="Version or tag"
                      bind:value={baseTag}
                      style="field-sizing: content;"
                      class="shrink-0 w-full sm:w-auto sm:max-w-48 bg-fjord-inset border border-fjord-border rounded-lg sm:rounded-l-none sm:rounded-r-lg px-2.5 py-2 text-sm font-mono text-fjord-fg-secondary focus:outline-none focus:border-fjord-accent"
                    >
                      {#each availableTags as t}
                        <option value={t}>:{t}</option>
                      {/each}
                    </select>
                  {/if}
                {/if}
              </div>

              {#if selectedDescription}
                <p class="mt-1.5 text-xs text-fjord-fg-dim max-w-prose">{selectedDescription}</p>
              {/if}
            {/if}
          </div>
        </div>

        {#if !isNativeRelease && selection === '__custom__'}
          <div class="space-y-2">
            <input
              type="text"
              bind:value={customImage}
              placeholder={isFreeBSD ? 'e.g. ghcr.io/freebsd/freebsd-runtime:15.2' : 'e.g. docker.io/library/ubuntu:24.04'}
              class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
            />
            <label class="flex items-center gap-2 text-xs text-fjord-fg-muted cursor-pointer">
              <input type="checkbox" bind:checked={customKeepAlive} class="accent-fjord-accent" />
              Keep running with idle loop (for bare OS images without their own entrypoint)
            </label>
          </div>
        {/if}

        <!-- InstallWizard-style defaults summary + single Options toggle -->
        <div class="flex flex-wrap items-end gap-x-4 gap-y-2 text-sm border-t border-fjord-border pt-4">
          <dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 min-w-0 text-xs sm:text-sm" data-jail-summary>
            <dt class="text-fjord-fg-dim">Engine</dt>
            <dd class="text-fjord-fg-body">{effectiveEngine || 'default'}</dd>
            <dt class="text-fjord-fg-dim">Network</dt>
            <dd class="text-fjord-fg-body">{networkSummary}</dd>
            {#if isNativeRelease}
              <dt class="text-fjord-fg-dim">Layout</dt>
              <dd class="text-fjord-fg-body">{jailType === 'thin' ? 'Thin (shared read-only base)' : 'Thick (independent copy)'}</dd>
            {/if}
            {#if activeMounts.length > 0}
              <dt class="text-fjord-fg-dim">Folders</dt>
              <dd class="text-fjord-fg-body font-mono text-xs break-all">
                {activeMounts.map((m) => `${m.host.trim()} → ${m.dest.trim()}${m.readOnly ? ' (ro)' : ''}`).join(', ')}
              </dd>
            {/if}
            {#if parsedPackages.length > 0}
              <dt class="text-fjord-fg-dim">Packages</dt>
              <dd class="text-fjord-fg-body font-mono text-xs">{parsedPackages.join(', ')}</dd>
            {/if}
          </dl>
          <button
            type="button"
            on:click={() => (showOptions = !showOptions)}
            aria-expanded={showOptions}
            class="ml-auto flex items-center gap-1 text-sm font-medium text-fjord-accent hover:underline"
          >Options <Icon name="chevron-right" size={13} class="transition-transform {showOptions ? 'rotate-90' : ''}" /></button>
        </div>

        {#if showOptions}
          <div class="space-y-4 pt-1">
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label for="cj-net" class="block text-xs font-medium text-fjord-fg-secondary mb-1">Network</label>
                <select
                  id="cj-net"
                  bind:value={network}
                  on:change={() => (userPickedNet = true)}
                  class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm text-fjord-fg focus:outline-none focus:border-fjord-accent"
                >
                  <option value="bridge">Bridge (NAT)</option>
                  {#if !isDirectorEngine}
                    <option value="host">Host network</option>
                    <option value="none">None (isolated)</option>
                  {/if}
                  {#each networks as n}
                    <option value={n.name}>{n.name}{n.driver ? ` (${n.driver})` : ''}</option>
                  {/each}
                </select>
              </div>
              {#if !builtInNets.has(network)}
                <div>
                  <label for="cj-ip" class="block text-xs font-medium text-fjord-fg-secondary mb-1">Static IP (optional)</label>
                  <input
                    id="cj-ip"
                    type="text"
                    bind:value={staticIP}
                    placeholder="DHCP / pool if blank"
                    class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
                  />
                </div>
              {:else if network !== 'none'}
                <div>
                  <label for="cj-port" class="block text-xs font-medium text-fjord-fg-secondary mb-1">Web port (optional)</label>
                  <input
                    id="cj-port"
                    type="text"
                    bind:value={webPort}
                    placeholder="e.g. 8080"
                    class="w-full bg-fjord-inset border rounded-lg px-3 py-2 text-sm font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent {portProblem ? 'border-fjord-danger/60' : 'border-fjord-border'}"
                  />
                  {#if portProblem}
                    <p class="mt-1 text-xs text-fjord-danger">{portProblem}</p>
                  {/if}
                </div>
              {/if}
            </div>

            <div>
              <label for="cj-pkgs" class="block text-xs font-medium text-fjord-fg-secondary mb-1">Packages to pre-install (optional)</label>
              <input
                id="cj-pkgs"
                type="text"
                bind:value={packagesText}
                placeholder="e.g. tmux git mosquitto"
                class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
              />
            </div>

            {#if appDataLocations.length > 1}
              <div>
                <label for="cj-appdata" class="block text-xs font-medium text-fjord-fg-secondary mb-1">App data</label>
                <select
                  id="cj-appdata"
                  bind:value={appDataChoice}
                  class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
                >
                  {#each appDataLocations as loc, i}
                    <option value={loc}>{loc}{i === 0 ? ' (default)' : ''}</option>
                  {/each}
                </select>
                <p class="mt-1 text-xs text-fjord-fg-dim">Default folder base for folder sets using <code class="font-mono">{'{{appdata}}'}</code>.</p>
              </div>
            {/if}

            <div class="space-y-2">
              <div class="block text-xs font-medium text-fjord-fg-secondary">Folders (optional)</div>
              {#if mountRows.length > 0}
                <div class="space-y-2">
                  {#each mountRows as row, idx (idx)}
                    <div class="flex flex-col sm:flex-row sm:items-center gap-1.5">
                      <div class="flex items-center gap-1.5 sm:flex-1 sm:min-w-0">
                        <input
                          type="text"
                          aria-label="Host folder path"
                          bind:value={row.host}
                          placeholder="/mnt/data"
                          class="flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-lg px-2.5 py-1.5 text-xs font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
                        />
                        <button
                          type="button"
                          on:click={() => (pickRowIdx = idx)}
                          title="Browse host folders"
                          class="shrink-0 px-2.5 py-1.5 rounded-lg text-xs bg-fjord-inset border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg"
                        >Browse…</button>
                      </div>
                      <div class="flex flex-wrap sm:flex-nowrap items-center gap-1.5 sm:flex-1 sm:min-w-0">
                        <span class="text-fjord-fg-dim text-xs px-0.5 shrink-0">→</span>
                        <input
                          type="text"
                          aria-label="Mount path inside {isFreeBSD ? 'jail' : 'container'}"
                          bind:value={row.dest}
                          placeholder="/data"
                          class="flex-1 min-w-28 bg-fjord-inset border border-fjord-border rounded-lg px-2.5 py-1.5 text-xs font-mono text-fjord-fg focus:outline-none focus:border-fjord-accent"
                        />
                        <label class="shrink-0 inline-flex items-center gap-1 text-xs text-fjord-fg-muted cursor-pointer px-1" title="Mount read-only inside the {isFreeBSD ? 'jail' : 'container'}">
                          <input type="checkbox" bind:checked={row.readOnly} class="accent-fjord-accent" />
                          <span>Read-only</span>
                        </label>
                        {#if hasSELinux}
                          <label class="shrink-0 inline-flex items-center gap-1 text-xs text-fjord-fg-muted cursor-pointer px-1" title="Relabel host folder so containers can access it under SELinux (:z)">
                            <input
                              type="checkbox"
                              checked={row.selinux === 'z' || row.selinux === 'Z'}
                              on:change={(e) => (row.selinux = e.currentTarget.checked ? 'z' : '')}
                              class="accent-fjord-accent"
                            />
                            <span>SELinux (:z)</span>
                          </label>
                        {/if}
                        <button
                          type="button"
                          on:click={() => removeMountRow(idx)}
                          title="Remove folder"
                          class="shrink-0 p-1 text-fjord-fg-dim hover:text-fjord-danger transition-colors"
                        ><Icon name="trash" size={13} /></button>
                      </div>
                    </div>
                  {/each}
                </div>
              {/if}

              <div class="flex flex-wrap items-center gap-3">
                <button
                  type="button"
                  on:click={addMountRow}
                  class="text-xs text-fjord-fg-muted hover:text-fjord-fg flex items-center gap-1"
                ><Icon name="plus" size={12} /> Add folder</button>
                {#if folderSets.length > 0}
                  <select
                    aria-label="Add a folder set"
                    class="text-xs bg-fjord-inset border border-fjord-border rounded-md px-2 py-1 text-fjord-fg-secondary focus:outline-none focus:border-fjord-accent"
                    on:change={(e) => {
                      applyFolderSet(e.currentTarget.value);
                      e.currentTarget.value = '';
                    }}
                  >
                    <option value="">Add folder set…</option>
                    {#each folderSets as fs}
                      <option value={fs.id}>{fs.name}</option>
                    {/each}
                  </select>
                {/if}
              </div>

              {#if mountProblem}
                <p class="text-xs text-fjord-danger">{mountProblem}</p>
              {/if}
              {#if skippedRemoteNote}
                <p class="text-xs text-fjord-fg-dim">{skippedRemoteNote}</p>
              {/if}
            </div>

            {#if showAdvanced}
              <div class="border-t border-fjord-border/60 pt-3">
                <button
                  type="button"
                  on:click={() => (showAdvancedFold = !showAdvancedFold)}
                  aria-expanded={showAdvancedFold}
                  class="flex items-center gap-1 text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg"
                >Advanced <Icon name="chevron-right" size={12} class="transition-transform {showAdvancedFold ? 'rotate-90' : ''}" /></button>

                {#if showAdvancedFold}
                  <div class="mt-3 space-y-3">
                    {#if !isNativeRelease && availableOciEngines.length > 1}
                      <div>
                        <label for="cj-eng" class="block text-xs font-medium text-fjord-fg-secondary mb-1">Engine</label>
                        <select
                          id="cj-eng"
                          bind:value={ociEngine}
                          on:change={() => (userPickedNet = false)}
                          class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm text-fjord-fg focus:outline-none focus:border-fjord-accent"
                        >
                          {#each availableOciEngines as e}
                            <option value={e.name}>{e.name}</option>
                          {/each}
                        </select>
                      </div>
                    {/if}

                    {#if isFreeBSD}
                      <div class="space-y-2">
                        <span class="block text-xs font-medium text-fjord-fg-secondary">Jail permissions</span>
                        <div class="space-y-1.5 text-xs">
                          <label class="flex items-start gap-2 cursor-pointer">
                            <input type="checkbox" bind:checked={allowMlock} class="mt-0.5 accent-fjord-accent" />
                            <span>
                              <code class="font-mono text-fjord-fg-body">allow.mlock</code>
                              <span class="text-fjord-fg-dim ml-1.5">.NET, WireGuard, Vault</span>
                            </span>
                          </label>
                          <label class="flex items-start gap-2 cursor-pointer">
                            <input type="checkbox" bind:checked={allowRawSockets} class="mt-0.5 accent-fjord-accent" />
                            <span>
                              <code class="font-mono text-fjord-fg-body">allow.raw_sockets</code>
                              <span class="text-fjord-fg-dim ml-1.5">ping, traceroute</span>
                            </span>
                          </label>
                          <label class="flex items-start gap-2 cursor-pointer">
                            <input type="checkbox" bind:checked={allowSysvipc} class="mt-0.5 accent-fjord-accent" />
                            <span>
                              <code class="font-mono text-fjord-fg-body">allow.sysvipc</code>
                              <span class="text-fjord-fg-dim ml-1.5">PostgreSQL, shared memory</span>
                            </span>
                          </label>
                        </div>
                      </div>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}
          </div>
        {/if}

        {#if errorMsg}
          <div class="bg-fjord-danger/10 border border-fjord-danger/40 text-fjord-danger rounded-lg px-3 py-2 text-sm">
            {errorMsg}
          </div>
        {/if}

        {#if blockReason}
          <p id="cj-block-reason" class="text-xs {mountProblem || portProblem || cleanName === 'reorder' ? 'text-fjord-danger' : 'text-fjord-fg-muted'}">{blockReason}</p>
        {/if}

        <div class="pt-3 border-t border-fjord-border flex flex-wrap items-center justify-between gap-3">
          <div class="flex items-center gap-2.5" data-jail-start-after-create>
            <Switch bind:checked={startAfterCreate} label="Start after creating" />
            <span class="text-sm text-fjord-fg-body">Start after creating</span>
          </div>
          <div class="flex items-center gap-2 ml-auto">
            <button
              type="button"
              on:click={() => dispatch('close')}
              disabled={creating}
              class="px-4 py-2 rounded-lg text-sm font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors disabled:opacity-40"
            >Cancel</button>
            <button
              type="submit"
              disabled={!canSubmit}
              title={blockReason || undefined}
              aria-describedby={blockReason ? 'cj-block-reason' : undefined}
              class="flex items-center gap-2 bg-fjord-accent hover:bg-fjord-accent-hover text-white font-medium py-2 px-5 rounded-lg text-sm disabled:opacity-50"
            >
              {#if creating}
                <Spinner size={14} /> Creating…
              {:else if startAfterCreate}
                Create &amp; open shell
              {:else}
                Create stopped
              {/if}
            </button>
          </div>
        </div>
      </form>

      {#if output}
        <div class="mt-4 bg-fjord-inset border border-fjord-border rounded-xl overflow-hidden">
          <div class="px-3 py-2 bg-fjord-card border-b border-fjord-border text-xs font-medium text-fjord-fg-secondary">
            Output
          </div>
          <pre class="p-3 text-xs font-mono text-fjord-fg-body overflow-x-auto max-h-72 whitespace-pre-wrap">{output}</pre>
        </div>
      {/if}
    {/if}
  </div>
</div>

{#if pickRowIdx !== null}
  <DirPicker
    start={mountRows[pickRowIdx]?.host || storageBase || '/mnt'}
    on:select={(e) => {
      if (pickRowIdx !== null && mountRows[pickRowIdx]) {
        const picked = e.detail;
        const curDest = mountRows[pickRowIdx].dest.trim();
        const leaf = picked.split('/').filter(Boolean).pop() || 'data';
        mountRows[pickRowIdx] = {
          ...mountRows[pickRowIdx],
          host: picked,
          dest: curDest || `/${leaf}`,
        };
        mountRows = mountRows;
      }
      pickRowIdx = null;
    }}
    on:close={() => (pickRowIdx = null)}
  />
{/if}

{#if showIconPicker}
  <IconPickerModal
    deferSave={true}
    hasCustomIcon={!!pendingIcon}
    stackDisplayName={name.trim() || (isFreeBSD ? 'new jail' : 'new container')}
    on:picked={(e) => {
      pendingIcon = e.detail;
      showIconPicker = false;
    }}
    on:close={() => (showIconPicker = false)}
  />
{/if}
