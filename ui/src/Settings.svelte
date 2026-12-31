<script lang="ts">
  import Account from './Account.svelte';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';
  import { isoDateTime } from './when';
  import { zfsHintMountpoint } from './restorePoints';
  import { groupNoticesByKind, type FleetNotice } from './failureNotices';
  import { jobsStore, runningJobOf } from './jobs';
  import { onMount, onDestroy, createEventDispatcher, tick } from 'svelte';
  import { resultLine, runSummary, type AutoUpdate } from './autoupdate';
  import Icon from './Icon.svelte';
  import { LOCALES, currentLocale, setLocale, type Locale } from './locale';
  import { FORMATS, currentDateFormat, setDateFormat, formatById, formatDate } from './dateFormat';
  import { currentTimeFormat, setTimeFormat, formatTime, type TimeFormat } from './timeFormat';
  import { currentTimezone, dateParts, setEffectiveTimezone } from './timezone';
  import TimezoneField from './TimezoneField.svelte';
  import Spinner from './Spinner.svelte';
  import EmptyState from './EmptyState.svelte';
  import DirPicker from './DirPicker.svelte';
  import FolderRows from './FolderRows.svelte';
  import Switch from './Switch.svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import FixSnippet from './FixSnippet.svelte';
  import LinuxulatorBadge from './LinuxulatorBadge.svelte';
  import { invalidateJailBases } from './jailBases';
  import { invalidateAppIcons } from './appIcons';
  import { browserZone } from './setupPlan';
  import { copyText } from './clipboard';
  import { toast } from './toast';
  import {
    names,
    deviceTrust,
    trustPage,
    linkProvider,
    unlinkProvider,
    renameSelf,
    loadSelfHTTPS,
    publishSelfHTTPS,
    unpublishSelfHTTPS,
    setRequireHTTPS,
    confirmRequireHTTPS,
    probeSelfHTTPSPing,
    isLoopbackHost,
    isSelfHTTPSOrigin,
    isBlockedPlainHTTP,
    type SelfHTTPSState,
  } from './names';
  import NamesPrompt from './NamesPrompt.svelte';
  // Names tab: this fjord's name as a proxy lists it, and a proxy on another
  // machine linked by the link from its Connected apps page.
  let selfName = '';
  let selfEdited = false;
  $: if (!selfEdited && $names.self) selfName = $names.self.name;
  let linkText = '';
  let linkBusy = false;
  let linkError = '';
  async function doLink() {
    linkBusy = true; linkError = '';
    try { const p = await linkProvider(linkText); linkText = ''; await loadSelfHttpsState(); toast(`Linked to ${p.provider}: your apps can get names like radarr.${p.domain}`, { kind: 'success' }); }
    catch (err: any) { linkError = err?.message || String(err); }
    finally { linkBusy = false; }
  }
  async function doUnlink() {
    try { await unlinkProvider(); selfHttps = null; selfPingState = 'idle'; clearConfirmTick(); toast('Unlinked. Names it gave stay on the proxy; fjord no longer changes them.'); }
    catch (err: any) { toast(`Could not unlink: ${err?.message || err}`, { kind: 'error' }); }
  }
  async function saveSelf() {
    try { await renameSelf(selfName); selfEdited = false; toast(`Proxies now list this fjord as "fjord on ${selfName}"`, { kind: 'success' }); }
    catch (err: any) { toast(`Could not rename: ${err?.message || err}`, { kind: 'error' }); }
  }

  let selfHttps: SelfHTTPSState | null = null;
  let selfHttpsName = 'fjord';
  let selfHttpsBusy = false;
  let selfHttpsError = '';
  let selfPingState: 'idle' | 'checking' | 'ok' | 'unreachable' = 'idle';
  let lastPingHostname = '';
  let confirmSeconds = 0;
  let confirmPollAttempts = 0;
  let confirmTimer: ReturnType<typeof setInterval> | undefined;
  let confirmRevertPoll: ReturnType<typeof setTimeout> | undefined;
  let selfHttpsLoadedKey = '';
  let selfHttpsSeq = 0;

  function clearConfirmTick() {
    clearInterval(confirmTimer);
    confirmTimer = undefined;
    clearTimeout(confirmRevertPoll);
    confirmRevertPoll = undefined;
  }

  function scheduleRevertPoll(st: SelfHTTPSState) {
    clearTimeout(confirmRevertPoll);
    confirmRevertPoll = setTimeout(async () => {
      const next = await loadSelfHttpsState(true);
      if ((!next || next.pendingConfirm) && confirmPollAttempts < 6) {
        confirmPollAttempts += 1;
        scheduleRevertPoll(next ?? st);
      } else {
        confirmPollAttempts = 0;
      }
    }, 1000);
  }

  function syncConfirmCountdown(st: SelfHTTPSState | null) {
    clearConfirmTick();
    if (!st?.pendingConfirm || !st.pendingConfirmUntil) {
      confirmSeconds = 0;
      confirmPollAttempts = 0;
      return;
    }
    const update = () => {
      const target = Date.parse(st.pendingConfirmUntil || '');
      const rem = Number.isNaN(target) ? 0 : Math.max(0, Math.ceil((target - Date.now()) / 1000));
      confirmSeconds = rem;
      if (rem === 0) {
        clearConfirmTick();
        confirmPollAttempts = 0;
        scheduleRevertPoll(st);
      }
    };
    update();
    if (confirmSeconds > 0) {
      confirmPollAttempts = 0;
      confirmTimer = setInterval(update, 1000);
    }
  }

  onDestroy(clearConfirmTick);

  async function checkSelfHttpsPing(hostname = selfHttps?.hostname || '') {
    if (!hostname) {
      selfPingState = 'idle';
      return;
    }
    selfPingState = 'checking';
    const ok = await probeSelfHTTPSPing(hostname);
    if (selfHttps?.hostname === hostname) {
      selfPingState = ok ? 'ok' : 'unreachable';
    }
  }

  async function loadSelfHttpsState(fromRevertPoll = false): Promise<SelfHTTPSState | null> {
    const seq = ++selfHttpsSeq;
    try {
      const st = await loadSelfHTTPS();
      if (seq !== selfHttpsSeq) return null;
      selfHttps = st;
      if (st.name) selfHttpsName = st.name;
      if (!fromRevertPoll || !st.pendingConfirm) {
        syncConfirmCountdown(st);
      }
      if (st.enabled && st.hostname && st.hostname !== lastPingHostname) {
        lastPingHostname = st.hostname;
        checkSelfHttpsPing(st.hostname);
      } else if (!st.enabled) {
        lastPingHostname = '';
        selfPingState = 'idle';
      }
      return st;
    } catch {
      return null;
    }
  }

  function refreshSelfHttpsTab(provider?: string, ready?: boolean) {
    const key = `${provider || ''}:${ready ? '1' : '0'}`;
    if (key === selfHttpsLoadedKey && selfHttps !== null) return;
    selfHttpsLoadedKey = key;
    loadSelfHttpsState();
  }

  async function doPublishSelfHttps() {
    selfHttpsBusy = true;
    selfHttpsError = '';
    try {
      const st = await publishSelfHTTPS(selfHttpsName.trim() || 'fjord');
      selfHttpsSeq++;
      selfHttps = st;
      if (st.name) selfHttpsName = st.name;
      lastPingHostname = st.hostname || '';
      syncConfirmCountdown(st);
      toast(`Published https://${st.hostname}`, { kind: 'success' });
      if (st.hostname) await checkSelfHttpsPing(st.hostname);
    } catch (err: any) {
      selfHttpsError = err?.message || String(err);
    } finally {
      selfHttpsBusy = false;
    }
  }

  async function doUnpublishSelfHttps() {
    selfHttpsBusy = true;
    selfHttpsError = '';
    try {
      const st = await unpublishSelfHTTPS();
      selfHttpsSeq++;
      selfHttps = st;
      lastPingHostname = '';
      selfPingState = 'idle';
      syncConfirmCountdown(st);
      toast('Removed Fjord HTTPS address');
    } catch (err: any) {
      toast(err?.message || 'Could not remove HTTPS address', { kind: 'error' });
    } finally {
      selfHttpsBusy = false;
    }
  }

  async function doToggleRequireHttps(next: boolean) {
    if (!selfHttps) return;
    selfHttpsBusy = true;
    try {
      const st = await setRequireHTTPS(next);
      selfHttpsSeq++;
      selfHttps = st;
      syncConfirmCountdown(st);
      if (!next) {
        toast('Plain HTTP access allowed again', { kind: 'success' });
      }
    } catch (err: any) {
      selfHttps = { ...selfHttps, requireHttps: !next };
      toast(err?.message || 'Could not update HTTPS requirement', { kind: 'error' });
    } finally {
      selfHttpsBusy = false;
    }
  }

  async function doConfirmSelfHttps() {
    selfHttpsBusy = true;
    try {
      const st = await confirmRequireHTTPS();
      selfHttpsSeq++;
      selfHttps = st;
      syncConfirmCountdown(st);
      toast('HTTPS required on LAN', { kind: 'success' });
    } catch (err: any) {
      toast(err?.message || 'Could not confirm HTTPS access', { kind: 'error' });
      await loadSelfHttpsState();
    } finally {
      selfHttpsBusy = false;
    }
  }

  $: onSelfHttpsOrigin =
    typeof location !== 'undefined' && isSelfHTTPSOrigin(location.protocol, location.hostname, selfHttps?.hostname);
  $: onLoopbackOrigin = typeof location !== 'undefined' && isLoopbackHost(location.hostname);
  $: blockedPlainHttpOrigin =
    typeof location !== 'undefined' && isBlockedPlainHTTP(location.protocol, location.hostname, !!selfHttps?.requireHttps);
  $: requireSwitchDisabled =
    !selfHttps ||
    selfHttpsBusy ||
    blockedPlainHttpOrigin ||
    (!selfHttps.requireHttps && (!selfHttps.canRequire || selfPingState !== 'ok'));
  $: requireDisabledNote =
    !selfHttps || selfHttps.requireHttps
      ? ''
      : !selfHttps.canRequire && selfHttps.cannotRequireReason
        ? selfHttps.cannotRequireReason
        : selfPingState === 'checking'
          ? 'Checking HTTPS reachability before allowing Require HTTPS.'
          : selfPingState !== 'ok'
            ? 'Verify HTTPS reachability above before requiring HTTPS.'
            : '';
  $: selfTrustHref = $names.provider ? trustPage($names, nameStacks, $deviceTrust) : '';
  import RestartChoice from './RestartChoice.svelte';
  import { DEFAULT_RETRIES } from './restartPolicy';

  type About = {
    version: string;
    engine: string;
    os: string;
    fjordRoot: string;
    stacksDir: string;
    catalogs: number;
    listen: string;
  };

  let about: About | null = null;
  let loading = true;
  let error = '';

  let tzConfigured = '';
  let tzHost = '';
  let tzEffective = currentTimezone();
  let tzSaving = false;

  async function loadTimezone() {
    try {
      const r = await fetch('/api/settings/timezone');
      if (!r.ok) return;
      const d = await r.json();
      tzConfigured = d.timezone ?? '';
      tzHost = d.host ?? '';
      tzEffective = d.effective ?? '';
      if (tzEffective) setEffectiveTimezone(tzEffective, tzConfigured);
    } catch {}
  }

  async function saveTimezone(next: string) {
    tzSaving = true;
    try {
      const r = await fetch('/api/settings/timezone', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ timezone: next }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      const d = await r.json();
      tzConfigured = d.timezone ?? '';
      tzHost = d.host ?? '';
      tzEffective = d.effective ?? '';
      setEffectiveTimezone(tzEffective, tzConfigured);
      toast(tzConfigured ? `Timezone set to ${tzEffective}` : `Timezone set to automatic (${tzEffective})`, { kind: 'success' });
      if (au) loadAuto();
      if (rpSettings) loadRestorePointSettings();
    } catch (e: any) {
      toast(e?.message || 'Could not save timezone', { kind: 'error' });
    } finally {
      tzSaving = false;
    }
  }

  onMount(async () => {
    loadTimezone();
    loadLinuxContainers();
    try {
      const res = await fetch('/api/about');
      if (!res.ok) throw new Error(await res.text());
      about = await res.json();
    } catch (e: any) {
      error = e.message || 'Failed to load daemon info';
    } finally {
      loading = false;
    }
  });


  // ---- engines (the first "plugin" category) ----
  type EngineRow = { name: string; description?: string; available: boolean; enabled: boolean; default: boolean; reason?: string; warning?: string; canInstall?: boolean; restartPolicies?: string[]; restartOnExit?: boolean };
  let engines: EngineRow[] = [];
  let defaultEngine = '';
  let installingEngine = '';
  let togglingEngine = '';
  async function toggleEngine(name: string, enabled: boolean) {
    togglingEngine = name;
    try {
      const res = await fetch('/api/engine/toggle', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name, enabled }),
      });
      if (!res.ok) {
        // A blocked disable comes back as JSON with the offending stacks listed.
        // Read the body ONCE as text; a text/plain 409 would otherwise throw
        // "body stream already read" on the fallback and hide the real message.
        let msg = `HTTP ${res.status}`;
        const raw = (await res.text()).trim();
        try {
          const j = JSON.parse(raw);
          msg = j.error || msg;
          if (j.stacks?.length) msg += '\n• ' + j.stacks.join('\n• ');
        } catch {
          msg = raw || msg;
        }
        throw new Error(msg);
      }
      await Promise.all([loadEngines(), loadLinuxContainers()]);
      dispatch('engines-changed');
      toast(enabled ? `${name} enabled` : `${name} disabled`, { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Could not change engine', { kind: 'error', timeout: 8000 });
    } finally {
      togglingEngine = '';
    }
  }
  $: availableEngines = engines.filter((e) => e.available);

  // Settings is organized into tabs; the active one lives in the URL
  // (#/settings/<tab>), owned by App: it arrives as a prop, changes go up.
  export let tab: 'general' | 'storage' | 'extensions' | 'catalogs' | 'maintenance' | 'names' | 'account' = 'general';
  // A linked proxy has no page here: the apps it has not named yet are
  // offered on this tab instead.
  let nameStacks: any[] = [];
  $: if (activeTab === 'names' && $names.provider && $names.ready && !nameStacks.length)
    fetch('/api/stacks').then((r) => (r.ok ? r.json() : [])).then((s) => (nameStacks = s || [])).catch(() => {});
  $: if (activeTab === 'names') {
    refreshSelfHttpsTab($names.provider, $names.ready);
  } else {
    selfHttpsLoadedKey = '';
  }
  const dispatch = createEventDispatcher();
  const locale = currentLocale();
  // Every ISO 8601 date format there is, then a few that are not.
  let dateFormat = currentDateFormat();
  $: chosenFormat = formatById(dateFormat);
  let timeFormat: TimeFormat = currentTimeFormat();
  const sampleTime = new Date(2026, 10, 27, 14, 5, 0);
  const formatHM = (hm: string, fmt: TimeFormat) => {
    const [h, m] = hm.split(':').map(Number);
    if (Number.isNaN(h) || Number.isNaN(m)) return hm;
    return formatTime(new Date(2000, 0, 1, h, m, 0), fmt);
  };
  const now = new Date();
  const isoCount = FORMATS.filter((f) => f.iso).length;
  const todayIn = (format: string, tz = tzEffective) => {
    const p = dateParts(now, tz);
    return formatDate(p.year, p.month, p.day, format, locale);
  };
  let activeTab: 'general' | 'storage' | 'extensions' | 'catalogs' | 'maintenance' | 'names' | 'account' = tab;
  $: activeTab = tab;
  function selectTab(t: 'general' | 'storage' | 'extensions' | 'catalogs' | 'maintenance' | 'names' | 'account') {
    activeTab = t;
    dispatch('tab', t);
  }

  // ---- automatic updates (Updates tab) ----
  let au: AutoUpdate | null = null;
  let auStart = '03:00';
  let auEnd = '05:00';
  let auDefaultForNew = false;
  let auSavingDefault = false;
  let auCheckStopped = false;
  let auSavingCheckStopped = false;
  let auSavingAll = false;
  let auConfirmAll: boolean | null = null;
  let auLastRunOpen = true;
  let auStarting = false;
  let auLoaded = false;
  let auPoll: ReturnType<typeof setTimeout> | undefined;
  async function loadAuto() {
    clearTimeout(auPoll);
    try {
      const r = await fetch('/api/autoupdate');
      if (!r.ok) return;
      au = await r.json();
      // The fields take the saved window once: later loads (after a save, or
      // while a run is watched) must not undo what is being typed.
      if (au && !auLoaded) {
        ({ start: auStart, end: auEnd } = au);
        auDefaultForNew = !!au.defaultForNew;
        auCheckStopped = !!au.checkStopped;
        auLoaded = true;
      } else if (au) {
        if (!auSavingDefault) auDefaultForNew = !!au.defaultForNew;
        if (!auSavingCheckStopped) auCheckStopped = !!au.checkStopped;
      }
      if (au?.running) auPoll = setTimeout(loadAuto, 3000);
    } catch {
      // shown as it was; the next visit asks again
    }
  }
  $: if (activeTab === 'maintenance') loadAuto();
  onDestroy(() => clearTimeout(auPoll));
  async function saveDefaultForNew(next: boolean) {
    auSavingDefault = true;
    const r = await fetch('/api/autoupdate', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ defaultForNew: next }),
    }).catch(() => null);
    auSavingDefault = false;
    if (!r?.ok) {
      auDefaultForNew = !next;
      toast(`Keep new apps up to date: ${(await r?.text())?.trim() || 'not saved'}`, { kind: 'error' });
    } else {
      auDefaultForNew = next;
    }
    await loadAuto();
  }
  async function saveCheckStopped(next: boolean) {
    auSavingCheckStopped = true;
    const r = await fetch('/api/autoupdate', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ checkStopped: next }),
    }).catch(() => null);
    auSavingCheckStopped = false;
    if (!r?.ok) {
      auCheckStopped = !next;
      toast(`Check stopped apps for updates: ${(await r?.text())?.trim() || 'not saved'}`, { kind: 'error' });
    } else {
      auCheckStopped = next;
    }
    await loadAuto();
  }
  async function setAllStacks(on: boolean) {
    auSavingAll = true;
    const r = await fetch('/api/autoupdate/all', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ on }),
    }).catch(() => null);
    auSavingAll = false;
    if (!r?.ok) {
      toast(`Existing apps: ${(await r?.text())?.trim() || 'not saved'}`, { kind: 'error' });
    } else {
      const d = await r.json().catch(() => null);
      const n = d?.stacksTotal ?? au?.stacksTotal ?? 0;
      toast(on ? `Keep up to date turned on for all ${n} apps.` : `Keep up to date turned off for all ${n} apps.`, { kind: 'success' });
    }
    await loadAuto();
  }
  async function saveWindow() {
    if (!auStart || !auEnd || auStart === auEnd) return;
    const r = await fetch('/api/autoupdate', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ start: auStart, end: auEnd }),
    }).catch(() => null);
    if (!r?.ok) toast(`Update window: ${(await r?.text())?.trim() || 'not saved'}`, { kind: 'error' });
    await loadAuto();
  }
  async function resumeAuto() {
    const r = await fetch('/api/autoupdate/resume', { method: 'POST' }).catch(() => null);
    if (!r?.ok) toast(`Resume: ${(await r?.text())?.trim() || 'failed'}`, { kind: 'error' });
    await loadAuto();
  }
  async function runNow() {
    auStarting = true;
    auLastRunOpen = false;
    const r = await fetch('/api/autoupdate/run', { method: 'POST' }).catch(() => null);
    auStarting = false;
    if (!r?.ok) toast(`Run now: ${(await r?.text())?.trim() || 'did not start'}`, { kind: 'error' });
    await loadAuto();
  }

  // ---- provider plugins (homelab, ...) ----
  type PluginRow = { name: string; label: string; description: string; enabled: boolean };
  let plugins: PluginRow[] = [];
  let togglingPlugin = '';
  async function loadPlugins() {
    try {
      const r = await fetch('/api/plugins');
      if (r.ok) plugins = (await r.json()).plugins || [];
    } catch {}
  }
  onMount(loadPlugins);
  async function togglePlugin(name: string, enabled: boolean) {
    togglingPlugin = name;
    try {
      const r = await fetch('/api/plugins', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name, enabled }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      await Promise.all([loadPlugins(), loadFolderSets()]); // presets follow the plugin
      toast(enabled ? `${name} enabled` : `${name} disabled`, { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Could not change plugin', { kind: 'error' });
    } finally {
      togglingPlugin = '';
    }
  }
  // ---- Linux containers (Linuxulator) ----
  type LinuxContainersState = {
    enabled: boolean;
    supported: boolean;
    ready: boolean;
    canInstall?: boolean;
    detail?: string;
    fix?: string;
  };
  let linuxContainers: LinuxContainersState | null = null;
  let togglingLinuxContainers = false;
  let enablingLinuxulator = false;
  let linuxulatorError = '';
  async function loadLinuxContainers() {
    try {
      const r = await fetch('/api/settings/linux-containers', { cache: 'no-store' });
      if (r.ok) linuxContainers = await r.json();
    } catch {}
  }
  async function toggleLinuxContainers(enabled: boolean) {
    togglingLinuxContainers = true;
    linuxulatorError = '';
    try {
      const r = await fetch('/api/settings/linux-containers', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      linuxContainers = await r.json();
      await Promise.all([loadCatalogs(), loadEngines()]);
      dispatch('engines-changed');
      toast(enabled ? 'Linux containers enabled' : 'Linux containers disabled', { kind: 'success' });
    } catch (e: any) {
      toast(e?.message || 'Could not update Linux containers setting', { kind: 'error' });
    } finally {
      togglingLinuxContainers = false;
    }
  }
  async function enableLinuxulator() {
    if (enablingLinuxulator) return;
    enablingLinuxulator = true;
    linuxulatorError = '';
    try {
      const r = await fetchWithStepUp(
        '/api/setup/install',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ id: 'linuxulator', timezone: browserZone() }),
        },
        'Confirm your password to enable Linux compatibility on this host.',
      );
      if (!r.ok) {
        const msg = (await r.text()).trim();
        if (isStepUpCancelled(r.status, msg)) return;
        throw new Error(msg || `HTTP ${r.status}`);
      }
      await loadLinuxContainers();
      if (linuxContainers?.ready) {
        toast('Linux compatibility enabled', { kind: 'success' });
      }
    } catch (e: any) {
      linuxulatorError = e?.message || 'Could not enable Linux compatibility';
    } finally {
      enablingLinuxulator = false;
    }
  }
  async function loadEngines() {
    try {
      const res = await fetch('/api/engine');
      if (res.ok) {
        const d = await res.json();
        engines = d.engines || [];
        defaultEngine = d.default || 'podman';
      }
    } catch {
      // no engine info -> section hidden
    }
  }
  onMount(loadEngines);

  async function setDefaultEngine(name: string) {
    if (name === defaultEngine) return;
    try {
      const res = await fetch('/api/engine', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ default: name }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      defaultEngine = (await res.json()).default;
      toast(`Default engine set to ${defaultEngine}`, { kind: 'success' });
      await loadEngines();
      dispatch('engines-changed');
    } catch (e: any) {
      toast(e.message || 'Could not set default engine', { kind: 'error' });
    }
  }

  async function installEngine(name: string) {
    installingEngine = name;
    try {
      const res = await fetchWithStepUp(
        '/api/engine/install',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ name }),
        },
        'Confirm your password to install this engine on the host.',
      );
      if (!res.ok) {
        const msg = (await res.text()).trim();
        if (isStepUpCancelled(res.status, msg)) return;
        throw new Error(msg || `HTTP ${res.status}`);
      }
      const { restartRequired } = await res.json();
      if (restartRequired) toast(`${name} installed: restart fjordd to enable it`, { kind: 'success', timeout: 8000 });
      else toast(`${name} installed and ready`, { kind: 'success' });
      await loadEngines();
      dispatch('engines-changed');
    } catch (e: any) {
      toast(e.message || `Could not install ${name}`, { kind: 'error' });
    } finally {
      installingEngine = '';
    }
  }

  // ---- App data locations (managed storage bases) ----
  // An ordered list; the first is the default. With more than one, the install
  // wizard offers a pick. No separate "default" concept in the UI: the daemon
  // falls back to <fjord files>/containers when the list is empty.
  let appData: string[] = [];
  let savedAppData: string[] = [];
  $: appDataDirty =
    JSON.stringify(appData.map((l) => l.trim())) !== JSON.stringify(savedAppData.map((l) => l.trim()));
  let pickAppData: number | null = null; // DirPicker target row
  // Long-form detail lives in help panels so the page reads as one list + one list.
  const storageHelp =
    "The first location is the default. Add more (an SSD pool, a bulk disk) and the install wizard lets you pick one per app.\nChanges affect new installs only; installed apps keep their folders.\nIf a folder with the app's name already exists in a location it is kept as-is (data and ownership untouched), so to bring existing data in, install the app under that name.\nFolder sets can refer to the chosen location as {{appdata}} and to the app's folder name as {{stack}}.";
  const folderSetHelp =
    "Name a set of host folders once (your movies, your TV, your downloads). At install, any host-path field offers \"Add folder set…\" to drop them in.\nWith the Homelab extension on (Settings → Extensions), preset sets (Movies, TV, …) carry their icon and are picked up automatically by apps with a matching folder at install. Sets you name yourself show a folder icon and are added by hand.\nFolders may use {{stack}} (the app's folder name) and {{appdata}} (the App data folder), e.g. {{appdata}}/{{stack}}/data.";
  let savingStorage = false;
  function moveAppData(i: number, dir: -1 | 1) {
    const j = i + dir;
    if (j < 0 || j >= appData.length) return;
    const next = [...appData];
    [next[i], next[j]] = [next[j], next[i]];
    appData = next;
  }
  async function makeLocationDefault(path: string) {
    const clean = path.trim().replace(/\/+$/, '');
    const next = [clean, ...appData.map((x) => x.trim().replace(/\/+$/, '')).filter((x) => x && x !== clean)];
    appData = next;
    await saveStorage();
  }
  $: defaultAppDataPath = (appData[0] || '').trim().replace(/\/+$/, '');
  $: defaultLocInfo = storageDatasets?.locations?.find((l) => l.path === defaultAppDataPath);
  $: otherDatasetLoc = storageDatasets?.locations?.find((l) => l.isDataset && l.path !== defaultAppDataPath);
  // Which inline help panel is open ('' = none); a click toggles, not a hover.
  let helpOpen: '' | 'appdata' | 'sets' = '';
  interface StorageLocationInfo {
    path: string;
    dataset?: string;
    isDataset: boolean;
    creatable?: boolean;
    targetDataset?: string;
    reason?: string;
    zfsCreateHint?: string;
  }
  interface StorageStackInfo {
    name: string;
    displayName: string;
    dataset?: string;
    plainFolder?: string;
    eligible: boolean;
    reason?: string;
    targetDir?: string;
    targetDataset?: string;
    crossLocation?: boolean;
    existingDataset?: boolean;
    sizeBytes: number;
  }
  interface MigrateAllStatus {
    running: boolean;
    stopping?: boolean;
    total?: number;
    done?: number;
    current?: string;
    moved?: string[];
    failed?: Record<string, string>;
    keepOld?: boolean;
  }
  interface StoragePoolInfo {
    name: string;
    mountpoint?: string;
    availableBytes?: number;
  }
  interface StorageDatasetsData {
    hasZfs: boolean;
    canCreateDataset?: boolean;
    suggestedLocation?: string;
    suggestedDataset?: string;
    zfsCreateHint?: string;
    pools?: StoragePoolInfo[];
    locations: StorageLocationInfo[];
    stacks: StorageStackInfo[];
    migrateAll?: MigrateAllStatus;
  }
  let storageDatasets: StorageDatasetsData | null = null;
  let maintenancePool = '';
  let creatingStorageDataset = '';
  let migratingStack = '';
  let confirmMigrateStack: StorageStackInfo | null = null;
  let migrateKeepOld = true;
  let confirmMigrateAll = false;
  let migrateAllKeepOld = true;
  let zfsDialogPrevFocus: HTMLElement | null = null;

  function openMigrateStackDialog(st: StorageStackInfo) {
    if (typeof document !== 'undefined') {
      zfsDialogPrevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
    migrateKeepOld = true;
    confirmMigrateStack = st;
  }

  function closeMigrateStackDialog() {
    confirmMigrateStack = null;
    const target = zfsDialogPrevFocus;
    zfsDialogPrevFocus = null;
    if (target?.isConnected) target.focus();
  }

  function openMigrateAllDialog() {
    if (typeof document !== 'undefined') {
      zfsDialogPrevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
    migrateAllKeepOld = true;
    confirmMigrateAll = true;
  }

  function closeMigrateAllDialog() {
    confirmMigrateAll = false;
    const target = zfsDialogPrevFocus;
    zfsDialogPrevFocus = null;
    if (target?.isConnected) target.focus();
  }

  function onSettingsKeydown(e: KeyboardEvent) {
    if (e.key !== 'Escape' || e.defaultPrevented) return;
    if (confirmMigrateStack) {
      e.preventDefault();
      closeMigrateStackDialog();
    } else if (confirmMigrateAll) {
      e.preventDefault();
      closeMigrateAllDialog();
    }
  }
  let migrateAllStarting = false;
  let lastSeenMigrateJobKey = '';
  let datasetsExpanded = false;
  let datasetsTouched = false;
  $: activeMigrateJob = runningJobOf($jobsStore, 'migrate-all') || runningJobOf($jobsStore, 'migrate-dataset');
  $: {
    const doneJobs = $jobsStore.filter((j) => (j.kind === 'migrate-all' || j.kind === 'migrate-dataset') && j.status !== 'running');
    const key = doneJobs.map((j) => `${j.id}:${j.status}`).join(',');
    if (key && key !== lastSeenMigrateJobKey) {
      lastSeenMigrateJobKey = key;
      if (activeTab === 'maintenance') {
        loadStorageDatasets();
        loadRestorePointSettings();
      }
    }
  }
  const fmtBytes = (n: number) =>
    n < 1024
      ? `${n} B`
      : n < 1024 ** 2
        ? `${(n / 1024).toFixed(0)} KB`
        : n < 1024 ** 3
          ? `${(n / 1024 ** 2).toFixed(1)} MB`
          : n < 1024 ** 4
            ? `${(n / 1024 ** 3).toFixed(1)} GB`
            : `${(n / 1024 ** 4).toFixed(2)} TB`;

  interface RestorePointSettings {
    hasZfs: boolean;
    defaultPolicy: 'off' | 'updates' | 'daily';
    retentionDays: number;
    dailyTime: string;
    readyCount: number;
    dailyCount: number;
    totalCount: number;
    running: boolean;
    next?: string;
    last?: { at?: string; saved?: number; failed?: number; errors?: string[] };
  }
  let rpSettings: RestorePointSettings | null = null;
  let rpDefaultPolicy: 'off' | 'updates' | 'daily' = 'updates';
  let rpRetentionDays = 30;
  let rpDailyTime = '02:00';
  let rpSaving = false;
  let rpStarting = false;
  let rpNotifyDone = false;
  let rpPoll: ReturnType<typeof setTimeout> | undefined;

  async function loadRestorePointSettings() {
    clearTimeout(rpPoll);
    try {
      const r = await fetch('/api/settings/restore-points');
      if (!r.ok) return;
      const d: RestorePointSettings = await r.json();
      rpSettings = d;
      rpDefaultPolicy = d.defaultPolicy || 'updates';
      rpRetentionDays = d.retentionDays || 30;
      rpDailyTime = d.dailyTime || '02:00';
      if (d.running) {
        rpPoll = setTimeout(loadRestorePointSettings, 1500);
      } else if (rpNotifyDone) {
        rpNotifyDone = false;
        const saved = d.last?.saved ?? 0;
        const failed = d.last?.failed ?? 0;
        if (failed > 0) {
          toast(
            saved > 0
              ? `Saved ${saved} restore ${saved === 1 ? 'point' : 'points'}; ${failed} failed`
              : `Restore point run failed for ${failed} ${failed === 1 ? 'app' : 'apps'}`,
            { kind: 'error' },
          );
        } else {
          toast(saved === 1 ? 'Saved restore point for 1 app' : `Saved restore points for ${saved} apps`, { kind: 'success' });
        }
      }
    } catch {}
  }
  onDestroy(() => clearTimeout(rpPoll));

  async function saveRestorePointSettings(patch: { defaultPolicy?: string; retentionDays?: number; dailyTime?: string }) {
    rpSaving = true;
    try {
      const r = await fetch('/api/settings/restore-points', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(patch),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      await loadRestorePointSettings();
      toast('Restore point settings saved', { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Save failed', { kind: 'error' });
      await loadRestorePointSettings();
    } finally {
      rpSaving = false;
    }
  }

  async function runDailyRestorePointsNow() {
    rpStarting = true;
    try {
      const r = await fetch('/api/settings/restore-points/run', { method: 'POST' });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      rpNotifyDone = true;
      await Promise.all([loadRestorePointSettings(), loadNotices()]);
    } catch (e: any) {
      toast(e.message || 'Failed to save restore points', { kind: 'error' });
    } finally {
      rpStarting = false;
    }
  }

  async function loadStorageDatasets() {
    try {
      const r = await fetch('/api/settings/storage/datasets');
      if (r.ok) {
        storageDatasets = await r.json();
        if (!maintenancePool) {
          if (storageDatasets?.suggestedDataset) {
            maintenancePool = storageDatasets.suggestedDataset.split('/')[0] || '';
          } else if (storageDatasets?.pools?.length) {
            maintenancePool = storageDatasets.pools[0].name;
          }
        }
        if (!datasetsTouched) {
          const locs = storageDatasets?.locations || [];
          const hasDatasetLoc = locs.some((l) => l.isDataset);
          const nonDs = locs.filter((l) => !l.isDataset);
          datasetsExpanded = !!((!hasDatasetLoc && nonDs.length > 0 && storageDatasets?.zfsCreateHint) || activeMigrateJob);
        }
      }
    } catch {}
  }

  async function startMigrateAll() {
    if (migrateAllStarting) return;
    migrateAllStarting = true;
    try {
      const r = await fetch('/api/settings/storage/datasets/migrate-all', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ keepOld: migrateAllKeepOld }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
    } catch (e: any) {
      toast(e.message || 'Could not start bulk migration', { kind: 'error' });
    } finally {
      migrateAllStarting = false;
    }
  }

  let fleetNotices: FleetNotice[] = [];
  async function loadNotices() {
    try {
      const r = await fetch('/api/notices');
      if (r.ok) fleetNotices = (await r.json()).notices || [];
    } catch {}
  }
  $: noticeGroups = groupNoticesByKind(fleetNotices);

  $: if (activeTab === 'maintenance') {
    loadRestorePointSettings();
    loadStorageDatasets();
    loadNotices();
  }

  async function moveStackToDataset(name: string, keepOld = true) {
    if (migratingStack) return;
    migratingStack = name;
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(name)}/migrate-dataset`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ keepOld }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      const res = await r.json().catch(() => null);
      if (res?.adopted) {
        toast(`Using ${res.dataset || 'existing dataset'} for ${name}`, { kind: 'success' });
      } else {
        toast(`${name} moved to its own dataset`, { kind: 'success' });
      }
      await Promise.all([loadStorageDatasets(), loadRestorePointSettings()]);
    } catch (e: any) {
      toast(e.message || `Could not move ${name}`, { kind: 'error' });
    } finally {
      migratingStack = '';
    }
  }

  async function loadStorage() {
    try {
      const r = await fetch('/api/settings/storage');
      if (r.ok) {
        const d = await r.json();
        appData = d.locations || [d.base];
        savedAppData = [...appData];
      }
    } catch {}
    await loadStorageDatasets();
  }
  onMount(loadStorage);
  async function saveStorage() {
    savingStorage = true;
    try {
      const r = await fetchWithStepUp(
        '/api/settings/storage',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ locations: appData.map((l) => l.trim()).filter(Boolean) }),
        },
        'Confirm your password to add an app data location.',
      );
      if (!r.ok) {
        const msg = (await r.text()).trim();
        if (isStepUpCancelled(r.status, msg)) return;
        throw new Error(msg || `HTTP ${r.status}`);
      }
      await loadStorage();
      toast('App data locations saved', { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Save failed', { kind: 'error' });
    } finally {
      savingStorage = false;
    }
  }

  async function createStorageDataset(path: string, makeDefault = true, pool = '') {
    if (creatingStorageDataset) return;
    creatingStorageDataset = path;
    try {
      const r = await fetch('/api/settings/storage/datasets', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ path, makeDefault, pool: pool || undefined }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      const d = await r.json();
      await Promise.all([loadStorage(), loadRestorePointSettings()]);
      toast(`Created ZFS dataset ${d.dataset || path}`, { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Could not create ZFS dataset', { kind: 'error' });
    } finally {
      creatingStorageDataset = '';
    }
  }

  // ---- advanced: install wizard disclosure level ----
  let wizardDetail = 1;
  let savingWizard = false;
  async function loadWizard() {
    try {
      const r = await fetch('/api/settings/wizard');
      if (r.ok) wizardDetail = Number((await r.json()).detail) || 1;
    } catch {}
  }
  onMount(loadWizard);
  async function saveWizard(detail: number) {
    savingWizard = true;
    try {
      const r = await fetch('/api/settings/wizard', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ detail }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      wizardDetail = detail;
      toast(detail === 1 ? 'Install wizard back to essentials' : 'Install wizard detail saved', { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Save failed', { kind: 'error' });
      await loadWizard();
    } finally {
      savingWizard = false;
    }
  }

  // ---- advanced: the restart policy new installs take, per engine ----
  type RestartDefault = { policy: string; retries: number };
  let restartDefaults: Record<string, RestartDefault> = {};
  let savingRestart = '';
  $: restartEngines = engines.filter((e) => e.enabled && e.restartPolicies?.length);
  async function loadRestart() {
    try {
      const r = await fetch('/api/settings/restart');
      if (!r.ok) return;
      const d: Record<string, { policy: string; retries?: number }> = await r.json();
      restartDefaults = Object.fromEntries(
        Object.entries(d).map(([eng, v]) => [eng, { policy: v.policy || 'unless-stopped', retries: v.retries || DEFAULT_RETRIES }]),
      );
    } catch {}
  }
  onMount(loadRestart);
  async function saveRestart(engine: string) {
    await tick(); // the bound policy and count reach here after the change event
    const d = restartDefaults[engine];
    savingRestart = engine;
    try {
      const r = await fetch('/api/settings/restart', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ engine, policy: d.policy, retries: d.policy === 'on-failure' ? d.retries : 0 }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      toast(`Restart for new ${engine} installs saved`, { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Save failed', { kind: 'error' });
      await loadRestart();
    } finally {
      savingRestart = '';
    }
  }

  // ---- folder sets (homelab provider plugin) ----
  // A folder set is a named set of host folders; the install wizard offers
  // them as "Add folder set…" on any host-path field. No roles, no auto-matching.
  type FolderSet = { id: string; name: string; folders: string[]; match?: string };
  let folderSets: FolderSet[] = [];
  let setPresets: { name: string; match: string }[] = [];
  let savingSets = false;
  let setsDirty = false;
  async function loadFolderSets() {
    try {
      const r = await fetch('/api/folder-sets');
      if (r.ok) {
        const d = await r.json();
        folderSets = d.sets || [];
        setPresets = d.presets || [];
        setsDirty = false;
      }
    } catch {}
  }
  onMount(loadFolderSets);
  const touchSets = () => {
    folderSets = folderSets;
    setsDirty = true;
  };
  // Presets not yet defined, offered as one-click additions.
  $: unusedPresets = setPresets.filter((p) => !folderSets.some((l) => l.name.trim().toLowerCase() === p.name.toLowerCase()));
  // The name is a set's identity; flag repeats before the server refuses them.
  $: dupSetNames = new Set(
    folderSets.map((l) => l.name.trim().toLowerCase()).filter((n, i, all) => n && all.indexOf(n) !== i),
  );
  // Preset-backed sets get a kind icon (film, tv, ...) instead of a label;
  // custom sets a plain folder. Keyed by preset name, so renames keep it.
  const PRESET_ICON: Record<string, string> = { movies: 'film', tv: 'tv', music: 'music', downloads: 'download', books: 'book', audiobooks: 'headphones', ebooks: 'book', photos: 'image' };
  const setIcon = (l: FolderSet) => (l.match ? PRESET_ICON[l.name.trim().toLowerCase()] || 'folder' : 'folder');
  function addFolderSet(name = '', match = '') {
    folderSets = [...folderSets, { id: '', name, folders: [''], match }];
    setsDirty = true;
  }
  function removeFolderSet(i: number) {
    folderSets = folderSets.filter((_, x) => x !== i);
    setsDirty = true;
  }
  async function saveFolderSets() {
    savingSets = true;
    try {
      const r = await fetchWithStepUp(
        '/api/folder-sets',
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ sets: folderSets }),
        },
        'Confirm your password to add a host folder set.',
      );
      if (!r.ok) {
        const msg = (await r.text()).trim();
        if (isStepUpCancelled(r.status, msg)) return;
        throw new Error(msg || `HTTP ${r.status}`);
      }
      await loadFolderSets();
      toast('Folder sets saved', { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Save failed', { kind: 'error' });
    } finally {
      savingSets = false;
    }
  }

  // ---- catalogs management ----
  type CatalogRow = { id: string; name: string; url: string; kind?: string; os?: string[]; apps: number; bases?: number; enabled?: boolean; icon?: string; builtin?: boolean; fetchedAt?: string };
  const isBaseCatalog = (c: CatalogRow) => c.kind === 'bases' || ((c.bases ?? 0) > 0 && c.apps === 0);
  $: isForeignLinuxCatalog = (c: { os?: string[] }) =>
    !!linuxContainers?.supported && !!c.os?.includes('linux') && !c.os?.includes(about?.os || '');
  $: linuxGateOff = !!linuxContainers?.supported && !linuxContainers.enabled;
  // When the catalogs were fetched and refresh next, in the date format.
  const ago = (iso?: string) => (iso ? isoDateTime(iso) : '');
  const until = ago;

  // ---- automatic catalog refresh ----
  const REFRESH_LABELS: Record<string, string> = { off: 'Off', '1h': 'Hourly', '6h': 'Every 6 hours', '24h': 'Daily' };
  let refreshInterval = '6h';
  let refreshOptions: string[] = ['off', '1h', '6h', '24h'];
  let refreshDefault = '6h';
  let refreshLastRun = '';
  let refreshLastError = '';
  let refreshNextDue = '';
  let savingRefresh = false;
  async function loadRefresh() {
    try {
      const r = await fetch('/api/settings/catalog-refresh');
      if (r.ok) {
        const d = await r.json();
        refreshInterval = d.interval;
        refreshOptions = d.options || refreshOptions;
        refreshDefault = d.default || refreshDefault;
        refreshLastRun = d.lastRun || '';
        refreshLastError = d.lastError || '';
        refreshNextDue = d.nextDue || '';
      }
    } catch {}
  }
  onMount(loadRefresh);
  async function saveRefresh(interval: string) {
    savingRefresh = true;
    try {
      const r = await fetch('/api/settings/catalog-refresh', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ interval }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
      await loadRefresh();
      toast(interval === 'off' ? 'Automatic refresh off' : `Catalogs refresh ${REFRESH_LABELS[interval].toLowerCase()}`, { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Save failed', { kind: 'error' });
    } finally {
      savingRefresh = false;
    }
  }
  let catalogs: CatalogRow[] = [];
  let newName = '';
  let newURL = '';
  let adding = false;
  let busy = ''; // catalog id with an in-flight refresh
  let confirmDelete = '';
  $: appCatalogs = catalogs.filter((c) => !isBaseCatalog(c));
  $: baseCatalogs = catalogs
    .filter((c) => isBaseCatalog(c))
    .sort((a, b) => {
      const host = about?.os || '';
      const aNative = !host || !a.os?.length || a.os.includes(host) ? 0 : 1;
      const bNative = !host || !b.os?.length || b.os.includes(host) ? 0 : 1;
      return aNative - bNative;
    });
  $: movableCount = appCatalogs.filter((c) => !c.builtin).length;

  type DirectoryCatalog = {
    id: string;
    name: string;
    kind?: string;
    description?: string;
    maintainer?: string;
    url: string;
    icon?: string;
    os?: string[];
    engines?: string[];
  };
  let defaultCatalogURL = '';
  let defaultCatalogName = 'daemonless';
  let catalogDirectory: DirectoryCatalog[] = [];
  let brokenDirIcons: Record<string, boolean> = {};
  let customCatalogTarget: '' | 'apps' | 'bases' = '';
  let addingURL = '';
  function normCatalogURL(u: string): string {
    return (u || '').trim().replace(/\/+$/, '').replace(/\/catalog\.json$/i, '').replace(/\/+$/, '');
  }
  async function loadCatalogs() {
    try {
      const [res, st, dirRes] = await Promise.all([
        fetch('/api/catalogs'),
        fetch('/api/setup/state'),
        fetch('/api/catalogs/directory'),
      ]);
      if (res.ok) catalogs = await res.json();
      if (st.ok) {
        const j = await st.json();
        defaultCatalogURL = j.defaultCatalog || '';
        defaultCatalogName = j.defaultCatalogName || defaultCatalogName;
      }
      if (dirRes.ok) {
        const dir = await dirRes.json();
        catalogDirectory = Array.isArray(dir) ? dir : [];
      } else if (defaultCatalogURL) {
        catalogDirectory = [{ id: defaultCatalogName, name: defaultCatalogName, url: defaultCatalogURL }];
      }
    } catch {
      // list stays stale; individual actions surface their own errors
    }
  }
  onMount(loadCatalogs);
  $: configuredCatalogURLs = new Set(catalogs.map((c: any) => normCatalogURL(c.url)).filter(Boolean));
  $: availableCatalogs = catalogDirectory.filter(
    (d) => d.url && !configuredCatalogURLs.has(normCatalogURL(d.url)),
  );
  $: availableAppCatalogs = availableCatalogs.filter((d) => d.kind !== 'bases');
  $: availableBaseCatalogs = availableCatalogs.filter((d) => d.kind === 'bases');
  $: showSyntheticLinuxBases =
    linuxGateOff &&
    !baseCatalogs.some((c) => isForeignLinuxCatalog(c)) &&
    !availableBaseCatalogs.some((c) => isForeignLinuxCatalog(c));

  async function addCatalogSource(name: string, rawURL: string, clearInputs: boolean) {
    const cleanName = name.trim();
    const cleanURL = normCatalogURL(rawURL);
    if (!cleanName || !cleanURL) return;
    adding = true;
    addingURL = cleanURL;
    try {
      const res = await fetch('/api/catalogs', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: cleanName, url: cleanURL }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      const added = await res.json();
      invalidateJailBases();
      invalidateAppIcons();
      const isBasesOnly = (added.bases ?? 0) > 0 && !added.apps;
      const where = isBasesOnly ? 'Base image catalogs' : 'App catalogs';
      const countText = isBasesOnly ? `${added.bases} bases` : `${added.apps} apps`;
      toast(`Added "${added.name}" to ${where} (${countText})`, { kind: 'success' });
      if (clearInputs) {
        newName = '';
        newURL = '';
        customCatalogTarget = '';
      }
      await loadCatalogs();
    } catch (e: any) {
      toast(e.message || 'Add failed', { kind: 'error' });
    } finally {
      adding = false;
      addingURL = '';
    }
  }

  function addCatalog() {
    return addCatalogSource(newName, newURL, true);
  }

  async function refreshCatalog(id: string) {
    busy = id;
    try {
      const res = await fetch(`/api/catalogs/${encodeURIComponent(id)}/refresh`, { method: 'POST' });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      invalidateJailBases();
      invalidateAppIcons();
      toast('Catalog refreshed', { kind: 'success' });
      await loadCatalogs();
    } catch (e: any) {
      toast(e.message || 'Refresh failed', { kind: 'error' });
    } finally {
      busy = '';
    }
  }

  // Enable/disable a catalog: kept configured + cached, but its apps are shown or
  // hidden in the store. No re-fetch needed, so it's instant.
  async function toggleCatalog(id: string, enabled: boolean) {
    try {
      const res = await fetch(`/api/catalogs/${encodeURIComponent(id)}/toggle`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      invalidateJailBases();
      invalidateAppIcons();
      await loadCatalogs();
      toast(enabled ? 'Catalog enabled' : 'Catalog disabled', { kind: 'success' });
    } catch (e: any) {
      toast(e.message || 'Could not change catalog', { kind: 'error' });
    }
  }

  // Reorder = set priority (top = highest). Drives icon coalesce + the install
  // wizard's repository order/default. Only configured catalogs move; the local
  // seed stays pinned at the bottom as the fallback.
  async function moveCatalog(idx: number, dir: -1 | 1) {
    const movable = appCatalogs.filter((c) => !c.builtin);
    const j = idx + dir;
    if (j < 0 || j >= movable.length) return;
    [movable[idx], movable[j]] = [movable[j], movable[idx]];
    try {
      const res = await fetch('/api/catalogs/reorder', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ order: movable.map((c) => c.id) }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      await loadCatalogs();
    } catch (e: any) {
      toast(e.message || 'Reorder failed', { kind: 'error' });
    }
  }

  // Drag-and-drop priority reordering (same effect as moveCatalog's arrows):
  // only configured catalogs participate; the builtin seed stays pinned last.
  let dragCat = '';
  let dropCat = ''; // row hovered during a drag
  let dropCatAfter = false; // drop below (vs above) the hovered row
  function onCatDragOver(e: DragEvent, id: string) {
    if (!dragCat || dragCat === id) return;
    e.preventDefault();
    const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
    dropCatAfter = e.clientY > r.top + r.height / 2;
    dropCat = id;
  }
  function clearCatDrag() {
    dragCat = '';
    dropCat = '';
  }
  async function commitCatalogDrop(targetId: string) {
    const id = dragCat;
    if (!id || id === targetId) return clearCatDrag();
    const order = appCatalogs.filter((c) => !c.builtin).map((c) => c.id).filter((x) => x !== id);
    let idx = order.indexOf(targetId);
    idx = idx < 0 ? order.length : idx + (dropCatAfter ? 1 : 0);
    order.splice(idx, 0, id);
    clearCatDrag();
    try {
      const res = await fetch('/api/catalogs/reorder', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ order }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      await loadCatalogs();
    } catch (e: any) {
      toast(e.message || 'Reorder failed', { kind: 'error' });
    }
  }

  // Inline catalog rename: display name only; id/cache/priority unchanged.
  let editingCatalog: string | null = null;
  let catalogNameEdit = '';
  async function commitCatalogRename(id: string) {
    editingCatalog = null;
    const name = catalogNameEdit.trim();
    const cur = catalogs.find((c) => c.id === id);
    if (!name || !cur || name === cur.name) return;
    try {
      const res = await fetch(`/api/catalogs/${encodeURIComponent(id)}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      toast(`Renamed to ${name}`, { kind: 'success' });
      await loadCatalogs();
    } catch (e: any) {
      toast(e.message || 'Rename failed', { kind: 'error' });
    }
  }

  async function removeCatalog(id: string) {
    confirmDelete = '';
    try {
      const res = await fetch(`/api/catalogs/${encodeURIComponent(id)}`, { method: 'DELETE' });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      invalidateJailBases();
      invalidateAppIcons();
      toast('Catalog removed', { kind: 'success' });
      await loadCatalogs();
    } catch (e: any) {
      toast(e.message || 'Remove failed', { kind: 'error' });
    }
  }

  // Configuration is env-driven (rc.conf on the host), so this page shows the
  // effective values rather than editing them.
  // Engines get their own table below; the identity table is host/config only.
  $: rows = about
    ? [
        { label: 'Platform', value: about.os },
        { label: 'Listen Address', value: about.listen },
      ]
    : [];
</script>

<svelte:window on:keydown={onSettingsKeydown} />

<div class="flex flex-col h-full">
  <div class="mb-4 shrink-0">
    <h2 class="text-2xl font-bold text-fjord-fg">Settings</h2>
    <p class="text-sm text-fjord-fg-dim">Daemon identity and effective configuration.</p>
  </div>

  <div class="flex-1 overflow-y-auto">
    {#if loading}
      <div class="flex items-center gap-3 text-fjord-fg-dim text-sm"><Spinner size={18} /> Loading…</div>
    {:else if error}
      <EmptyState icon="alert" title="Daemon Info Unavailable" description={error} />
    {:else if about}
      <div class="flex items-center gap-3 mb-5">
        <div class="w-12 h-12 rounded-xl bg-fjord-accent/15 border border-fjord-accent/30 flex items-center justify-center text-fjord-accent">
          <Icon name="mountain" size={26} />
        </div>
        <div>
          <div class="text-lg font-bold text-fjord-fg">fjord</div>
          <div class="text-sm text-fjord-fg-dim font-mono">v{about.version}</div>
        </div>
      </div>

      <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border max-w-2xl">
        {#each rows as r}
          <div class="flex items-center gap-4 px-4 py-3">
            <span class="w-40 shrink-0 text-sm text-fjord-fg-muted">{r.label}</span>
            <span class="min-w-0 flex-1 text-sm text-fjord-fg-body font-mono truncate" title={r.value}>{r.value}</span>
          </div>
        {/each}
      </div>

      <!-- General / Storage / Extensions / Catalogs / Maintenance / Names / Account tabs -->
      <div role="tablist" aria-label="Settings sections" class="flex overflow-x-auto overflow-y-hidden gap-x-1 mt-5 mb-5 -mx-4 px-4 sm:mx-0 sm:px-0 border-b border-fjord-border max-w-2xl">
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'general'}
          on:click={() => selectTab('general')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'general'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">General</button
        >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'storage'}
          on:click={() => selectTab('storage')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'storage'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">Storage</button
        >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'extensions'}
          on:click={() => selectTab('extensions')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'extensions'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">Extensions</button
        >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'catalogs'}
          on:click={() => selectTab('catalogs')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'catalogs'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">Catalogs</button
        >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'maintenance'}
          on:click={() => selectTab('maintenance')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'maintenance'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">Maintenance</button
        >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'names'}
          on:click={() => selectTab('names')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'names'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">Names</button
        >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'account'}
          on:click={() => selectTab('account')}
          class="shrink-0 whitespace-nowrap px-3 py-2 text-sm font-medium border-b-2 transition-colors {activeTab === 'account'
            ? 'border-fjord-accent text-fjord-fg'
            : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}">Account</button
        >
      </div>

      {#if activeTab === 'general'}
      <div class="max-w-2xl">
        <div class="border border-fjord-border rounded-xl divide-y divide-fjord-border">
          <div class="flex flex-col sm:flex-row sm:items-center gap-1.5 sm:gap-4 px-4 py-3">
            <label for="fjord-locale" class="sm:w-32 lg:w-40 shrink-0 text-sm text-fjord-fg-muted">Language</label>
            <select
              id="fjord-locale"
              value={locale}
              on:change={(e) => setLocale(e.currentTarget.value as Locale)}
              class="self-start bg-fjord-inset border border-fjord-border rounded-lg px-2 py-1 text-sm text-fjord-fg-body focus:border-fjord-accent outline-none"
            >
              {#each LOCALES as l (l.id)}<option value={l.id}>{l.name}</option>{/each}
            </select>
          </div>
          <div class="flex flex-col sm:flex-row sm:items-start gap-1.5 sm:gap-4 px-4 py-3">
            <label for="fjord-date-format" class="sm:w-32 lg:w-40 shrink-0 sm:pt-1 text-sm text-fjord-fg-muted">Date format</label>
            <div class="min-w-0 flex-1">
              <select
                id="fjord-date-format"
                data-date-format
                value={dateFormat}
                on:change={(e) => {
                  dateFormat = e.currentTarget.value;
                  setDateFormat(dateFormat);
                }}
                title="{chosenFormat.description} ({chosenFormat.ref})"
                class="w-full max-w-md bg-fjord-inset border border-fjord-border rounded-lg pl-2 pr-8 py-1 text-sm text-fjord-fg-body truncate focus:border-fjord-accent outline-none"
              >
                <optgroup label="ISO 8601">
                  {#each FORMATS.filter((f) => f.iso) as f (f.id)}<option value={f.id}>{f.standard} · {f.format}</option>{/each}
                </optgroup>
                <optgroup label="Other">
                  {#each FORMATS.filter((f) => !f.iso) as f (f.id)}<option value={f.id}>{f.standard} · {todayIn(f.format)}</option>{/each}
                </optgroup>
              </select>
              <p class="mt-1.5 text-xs text-fjord-fg-dim" data-date-format-note>
                Dates look like {todayIn(chosenFormat.format)}.
                {#if chosenFormat.url}
                  <a href={chosenFormat.url} target="_blank" rel="noopener noreferrer" class="text-fjord-accent hover:underline">{chosenFormat.ref}</a>
                {:else if chosenFormat.id === 'month-first'}
                  We listed {isoCount} ISO 8601 formats and you chose a crime. Is 03/04 in March or April? Depends who you ask.
                {:else if chosenFormat.id === 'day-first'}
                  We listed {isoCount} ISO 8601 formats and you chose a crime. 02/11 is November here and February across the ocean.
                {:else}
                  We listed {isoCount} ISO 8601 formats and you chose a crime. Lovely to read, impossible to sort.
                {/if}
              </p>
            </div>
          </div>
          <div class="flex flex-col sm:flex-row sm:items-start gap-1.5 sm:gap-4 px-4 py-3">
            <span class="sm:w-32 lg:w-40 shrink-0 sm:pt-1 text-sm text-fjord-fg-muted">Time format</span>
            <div class="min-w-0 flex-1">
              <div class="inline-flex flex-wrap rounded-lg border border-fjord-border bg-fjord-inset p-0.5 text-sm max-w-full" data-time-format>
                {#each ['24', '12', 'iso'] as id (id)}
                  <button
                    type="button"
                    on:click={() => {
                      timeFormat = id as TimeFormat;
                      setTimeFormat(timeFormat);
                    }}
                    class="whitespace-nowrap rounded-md px-3 py-1 text-xs transition-colors {timeFormat === id
                      ? 'bg-fjord-border font-semibold text-fjord-fg'
                      : 'text-fjord-fg-muted hover:text-fjord-fg'}"
                  >{#if id === '24'}24-hour{:else if id === '12'}12-hour{:else}ISO 8601{/if}</button>
                {/each}
              </div>
              <p class="mt-1.5 text-xs text-fjord-fg-dim" data-time-format-note>
                {timeFormat === 'iso'
                  ? `${todayIn(chosenFormat.format, tzEffective)}T${formatTime(sampleTime, 'iso', false, tzEffective)}`
                  : `${todayIn(chosenFormat.format, tzEffective)} ${formatTime(sampleTime, timeFormat, false, tzEffective)}`}
              </p>
            </div>
          </div>
          <div class="flex flex-col sm:flex-row sm:items-center gap-1.5 sm:gap-4 px-4 py-3">
            <label for="fjord-timezone" class="sm:w-32 lg:w-40 shrink-0 text-sm text-fjord-fg-muted">Timezone</label>
            <div class="min-w-0 flex-1 max-w-md flex items-center gap-2" data-timezone-setting>
              <TimezoneField
                id="fjord-timezone"
                allowAuto
                hostZone={tzHost}
                value={tzConfigured}
                on:change={(e) => saveTimezone(e.detail)}
              />
              {#if tzSaving}
                <Spinner size={14} />
              {/if}
            </div>
          </div>
        </div>

        <h3 class="text-sm font-semibold text-fjord-fg-secondary mt-8 mb-1">Install wizard detail</h3>
        <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
          How much the install wizard shows before you click anything. The defaults are chosen so an app works
          without touching them; every field is still one click away at the lowest level. Raise this only if
          you change the same fields on every install and know what they do.
        </p>
        <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
          {#each [
            { v: 1, label: 'Essentials only', hint: 'Required fields and the stack name. Options and Advanced stay folded.' },
            { v: 2, label: 'Expand Options', hint: 'Also opens paths, ports and image tags on every install.' },
            { v: 3, label: 'Expand everything', hint: 'Also opens Advanced: engine, networks, raw environment. For people who read the compose file anyway.' },
          ] as o (o.v)}
            <div class="flex items-center gap-3 px-4 py-3">
              <button
                on:click={() => wizardDetail !== o.v && saveWizard(o.v)}
                disabled={savingWizard}
                title={wizardDetail === o.v ? 'Current level' : 'Use this level'}
                aria-label="Install wizard detail: {o.label}"
                class="shrink-0 w-6 h-6 rounded-full border flex items-center justify-center transition-colors {wizardDetail === o.v
                  ? 'bg-fjord-accent border-fjord-accent text-white'
                  : 'border-fjord-border text-transparent hover:border-fjord-accent'}"
                ><Icon name="check" size={13} /></button
              >
              <div class="min-w-0 flex-1">
                <div class="flex items-center gap-2">
                  <span class="text-sm font-medium text-fjord-fg">{o.label}</span>
                  {#if o.v === 1}<span class="text-[10px] font-semibold uppercase tracking-wide text-fjord-success">recommended</span>{/if}
                </div>
                <div class="text-xs text-fjord-fg-dim">{o.hint}</div>
              </div>
            </div>
          {/each}
        </div>

        {#if restartEngines.length}
          <h3 class="text-sm font-semibold text-fjord-fg-secondary mt-8 mb-1">Restart for new installs</h3>
          <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
            What a newly installed app does when it stops, and at boot, per engine: each offers what it can do. The
            install wizard starts from this under Options, and each stack's own setting is in its page's header.
          </p>
          <div class="space-y-4">
            {#each restartEngines as e (e.name)}
              {#if restartDefaults[e.name]}
                <div class="flex flex-col gap-1">
                  <label class="text-sm font-medium text-fjord-fg" for="default-restart-{e.name}">{e.name}</label>
                  <RestartChoice
                    id="default-restart-{e.name}"
                    policies={e.restartPolicies}
                    onExit={!!e.restartOnExit}
                    bind:policy={restartDefaults[e.name].policy}
                    bind:retries={restartDefaults[e.name].retries}
                    disabled={savingRestart === e.name}
                    on:change={() => saveRestart(e.name)}
                  />
                </div>
              {/if}
            {/each}
          </div>
        {/if}

        <h3 class="text-sm font-semibold text-fjord-fg-secondary mt-8 mb-1">First-run setup</h3>
        <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">Storage, Homelab folder presets, catalog and the quick guide, as shown on first launch. Nothing is reset; it only walks through the same settings again.</p>
        <button
          on:click={async () => {
            try {
              await fetch('/api/setup/state', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ done: false }) });
            } catch {}
            location.hash = '#/setup';
          }}
          class="px-3 py-1.5 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors">Run setup again</button
        >
      </div>
      {/if}

      {#if activeTab === 'storage'}
      <!-- app data (managed storage base) -->
      <div class="max-w-2xl">
        <div class="flex items-center gap-1.5 mb-1.5">
          <h3 class="text-sm font-semibold text-fjord-fg-secondary">App data</h3>
          <button
            type="button"
            on:click={() => (helpOpen = helpOpen === 'appdata' ? '' : 'appdata')}
            aria-expanded={helpOpen === 'appdata'}
            aria-label="About the App data folder"
            class="flex items-center justify-center min-w-[32px] min-h-[32px] -my-1 rounded-full text-fjord-fg-dim hover:text-fjord-fg hover:bg-fjord-border transition-colors {helpOpen === 'appdata' ? 'text-fjord-fg bg-fjord-border' : ''}"
            ><Icon name="help" size={14} /></button
          >
        </div>
        {#if helpOpen === 'appdata'}
          <div class="text-xs text-fjord-fg-muted bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 mb-2 whitespace-pre-line leading-relaxed">{storageHelp}</div>
        {/if}
        <div class="space-y-2">
          {#each appData as loc, i (i)}
            {@const locInfo = storageDatasets?.locations?.find((l) => l.path === loc.trim().replace(/\/+$/, ''))}
            <div class="flex flex-wrap sm:flex-nowrap items-center gap-2">
              <input
                bind:value={appData[i]}
                spellcheck="false"
                placeholder="/containers"
                class="basis-full sm:basis-auto sm:flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body font-mono focus:outline-none focus:border-fjord-accent"
              />
              {#if i === 0}
                <span class="shrink-0 text-[10px] font-semibold uppercase tracking-wide text-fjord-fg-secondary border border-fjord-border bg-fjord-inset rounded px-1.5 py-0.5">Default</span>
              {/if}
              {#if storageDatasets?.hasZfs && locInfo}
                <span class="shrink-0 text-[10px] font-medium rounded px-1.5 py-0.5 border {locInfo.isDataset ? 'border-fjord-success/40 bg-fjord-success/10 text-fjord-success' : 'border-fjord-border text-fjord-fg-dim'}">
                  {locInfo.isDataset ? 'ZFS dataset' : 'Plain folder'}
                </span>
                {#if i > 0 && storageDatasets.canCreateDataset && !locInfo.isDataset && locInfo.creatable && locInfo.targetDataset}
                  <button
                    type="button"
                    disabled={!!creatingStorageDataset}
                    on:click={() => createStorageDataset(locInfo.path, i === 0)}
                    title={`Create ${locInfo.targetDataset}`}
                    class="shrink-0 px-2.5 py-1.5 rounded-md text-xs font-medium border border-fjord-border bg-fjord-inset text-fjord-fg-secondary hover:border-fjord-accent hover:text-fjord-fg transition-colors disabled:opacity-50"
                  >{creatingStorageDataset === locInfo.path ? 'Creating…' : 'Create dataset'}</button>
                {/if}
              {/if}
              <button on:click={() => (pickAppData = i)} title="Browse" class="shrink-0 px-2.5 py-1.5 rounded-md text-xs bg-fjord-inset border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg">Browse…</button>
              {#if appData.length > 1}
                <button on:click={() => moveAppData(i, -1)} disabled={i === 0} aria-label="Move location up" title="Move up (the top one is the default)" class="shrink-0 min-w-[32px] min-h-[32px] inline-flex items-center justify-center rounded-md text-fjord-fg-dim hover:text-fjord-fg hover:bg-fjord-border/40 disabled:opacity-30">↑</button>
                <button on:click={() => moveAppData(i, 1)} disabled={i === appData.length - 1} aria-label="Move location down" title="Move down" class="shrink-0 min-w-[32px] min-h-[32px] inline-flex items-center justify-center rounded-md text-fjord-fg-dim hover:text-fjord-fg hover:bg-fjord-border/40 disabled:opacity-30">↓</button>
                <button on:click={() => (appData = appData.filter((_, x) => x !== i))} aria-label="Remove location" title="Remove location" class="shrink-0 min-w-[32px] min-h-[32px] inline-flex items-center justify-center rounded-md text-fjord-fg-dim hover:text-fjord-danger hover:bg-fjord-border/40 transition-colors"><Icon name="trash" size={15} /></button>
              {/if}
            </div>
          {/each}
        </div>
        <div class="flex items-center gap-2 mt-2">
          <button on:click={() => (appData = [...appData, ''])} class="text-xs text-fjord-fg-muted hover:text-fjord-fg flex items-center gap-1"><Icon name="plus" size={12} /> Add location</button>
          {#if appDataDirty || savingStorage}
            <button
              on:click={saveStorage}
              disabled={savingStorage}
              class="ml-auto shrink-0 bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-1.5 px-4 rounded-lg disabled:opacity-50"
              >{savingStorage ? 'Saving…' : 'Save'}</button
            >
          {/if}
        </div>
        {#if storageDatasets?.hasZfs && defaultLocInfo && !defaultLocInfo.isDataset}
          <div class="mt-2.5 rounded-lg border border-fjord-warning/35 bg-fjord-warning/10 px-3.5 py-2.5 space-y-2.5">
            {#if storageDatasets.canCreateDataset && defaultLocInfo.creatable && defaultLocInfo.targetDataset}
              <div class="flex flex-wrap items-center justify-between gap-3">
                <p class="max-w-prose text-xs text-fjord-fg-body">
                  Default location <span class="font-mono">{defaultLocInfo.path}</span> is a plain folder on the OS root dataset.
                  Create ZFS dataset <span class="font-mono">{defaultLocInfo.targetDataset}</span> so new apps get automatic restore points.
                </p>
                <button
                  type="button"
                  disabled={!!creatingStorageDataset}
                  on:click={() => createStorageDataset(defaultLocInfo.path, true)}
                  class="shrink-0 rounded-lg border border-fjord-accent/40 bg-fjord-accent/15 px-3 py-1.5 text-xs font-medium text-fjord-accent hover:bg-fjord-accent hover:text-white transition-colors disabled:opacity-50"
                >{creatingStorageDataset === defaultLocInfo.path ? 'Creating…' : 'Create ZFS dataset'}</button>
              </div>
            {:else}
              <div class="flex flex-wrap items-center justify-between gap-3">
                <p class="max-w-prose text-xs text-fjord-fg-body">
                  Default location <span class="font-mono">{defaultLocInfo.path}</span> sits on the OS root dataset{defaultLocInfo.reason ? ` (${defaultLocInfo.reason})` : ''}, so new apps stored here cannot save ZFS restore points.
                </p>
                <div class="flex flex-wrap items-center gap-2 shrink-0">
                  {#if otherDatasetLoc}
                    <button
                      type="button"
                      disabled={savingStorage}
                      on:click={() => makeLocationDefault(otherDatasetLoc.path)}
                      class="shrink-0 rounded-lg border border-fjord-border bg-fjord-inset px-3 py-1.5 text-xs font-medium text-fjord-fg hover:border-fjord-accent transition-colors disabled:opacity-50"
                    >Make {otherDatasetLoc.path} default</button>
                  {/if}
                  {#if storageDatasets.canCreateDataset && storageDatasets.suggestedLocation && storageDatasets.suggestedLocation !== defaultLocInfo.path}
                    <button
                      type="button"
                      disabled={!!creatingStorageDataset}
                      on:click={() => createStorageDataset(storageDatasets?.suggestedLocation || '/containers', true)}
                      class="shrink-0 rounded-lg border border-fjord-accent/40 bg-fjord-accent/15 px-3 py-1.5 text-xs font-medium text-fjord-accent hover:bg-fjord-accent hover:text-white transition-colors disabled:opacity-50"
                    >{creatingStorageDataset ? 'Creating…' : `Use ${storageDatasets.suggestedLocation} dataset`}</button>
                  {/if}
                </div>
              </div>
              {#if defaultLocInfo.zfsCreateHint || storageDatasets.zfsCreateHint}
                <details class="text-xs">
                  <summary class="cursor-pointer text-fjord-fg-muted hover:text-fjord-fg select-none">
                    How to move <span class="font-mono">{defaultLocInfo.path}</span> onto a ZFS dataset
                  </summary>
                  <div class="mt-2">
                    <FixSnippet fix={defaultLocInfo.zfsCreateHint || storageDatasets.zfsCreateHint || ''} />
                  </div>
                </details>
              {/if}
            {/if}
          </div>
        {/if}
        <p class="text-xs text-fjord-fg-dim max-w-prose mt-1.5">
          Each app gets its own folder in the location chosen at install, like
          <span class="font-mono text-fjord-fg-muted">{(appData[0] || '').trim().replace(/\/+$/, '') || '…'}/radarr</span>.
        </p>
        <p class="text-xs text-fjord-fg-faint mt-2">
          fjord keeps its own files in <span class="font-mono">{about.fjordRoot}</span>.
        </p>
      </div>

        <!-- Folder sets (homelab provider plugin) -->
        <div class="max-w-2xl mt-8">
          <div class="flex items-center gap-1.5 mb-1">
            <h3 class="text-sm font-semibold text-fjord-fg-secondary">Folder sets</h3>
            <button
              type="button"
              on:click={() => (helpOpen = helpOpen === 'sets' ? '' : 'sets')}
              aria-expanded={helpOpen === 'sets'}
              aria-label="About folder sets"
              class="flex items-center justify-center w-5 h-5 rounded-full text-fjord-fg-dim hover:text-fjord-fg hover:bg-fjord-border transition-colors {helpOpen === 'sets' ? 'text-fjord-fg bg-fjord-border' : ''}"
              ><Icon name="help" size={13} /></button
            >
          </div>
          {#if helpOpen === 'sets'}
            <div class="text-xs text-fjord-fg-muted bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 mb-2 whitespace-pre-line leading-relaxed">{folderSetHelp}</div>
          {/if}
          <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">Reusable host folders, offered on any path field at install.</p>

          {#each folderSets as lib, i (i)}
            <div class="border border-fjord-border rounded-xl p-3 mb-3">
              <div class="flex items-center gap-2 mb-2">
                <span
                  class="shrink-0 w-7 h-7 rounded-md border flex items-center justify-center {lib.match ? 'text-fjord-accent border-fjord-accent/40 bg-fjord-accent/10' : 'text-fjord-fg-dim border-fjord-border bg-fjord-inset'}"
                  title={lib.match ? `Apps with a ${lib.name.trim().toLowerCase() || 'matching'} folder get this set at install` : 'Added to apps by hand'}
                  ><Icon name={setIcon(lib)} size={15} /></span
                >
                <input
                  list="set-presets"
                  bind:value={lib.name}
                  on:input={touchSets}
                  placeholder="Name (Movies)"
                  class="flex-1 min-w-0 bg-fjord-inset border rounded-md px-2 py-1.5 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent {dupSetNames.has(lib.name.trim().toLowerCase()) ? 'border-fjord-danger/60' : 'border-fjord-border'}"
                />
                <button on:click={() => removeFolderSet(i)} aria-label="Remove folder set" title="Remove folder set" class="shrink-0 text-fjord-fg-dim hover:text-fjord-danger transition-colors"><Icon name="trash" size={15} /></button>
              </div>
              {#if dupSetNames.has(lib.name.trim().toLowerCase())}
                <p class="text-xs text-fjord-danger mb-2">Another folder set already has this name: rename it or move its folders into the other one.</p>
              {/if}

              <FolderRows bind:folders={lib.folders} name={lib.name} on:change={touchSets} />
            </div>
          {/each}
          <datalist id="set-presets">{#each setPresets as p}<option value={p.name}></option>{/each}</datalist>

          <div class="flex items-center gap-2 flex-wrap">
            <button on:click={() => addFolderSet()} class="flex items-center gap-1.5 text-sm text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border rounded-lg px-3 py-1.5"><Icon name="plus" size={13} /> Add folder set</button>
            {#each unusedPresets as p}
              <button on:click={() => addFolderSet(p.name, p.match)} title="Add a {p.name} set that apps pick up automatically" class="flex items-center gap-1 text-xs text-fjord-fg-muted hover:text-fjord-fg border border-fjord-border/60 rounded-lg px-2 py-1"><Icon name={PRESET_ICON[p.name.toLowerCase()] || 'folder'} size={12} /> {p.name}</button>
            {/each}
            {#if setsDirty}
              <button on:click={saveFolderSets} disabled={savingSets || dupSetNames.size > 0} title={dupSetNames.size ? 'Fix duplicate folder set names first' : ''} class="ml-auto bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-1.5 px-4 rounded-lg disabled:opacity-50">{savingSets ? 'Saving…' : 'Save folder sets'}</button>
            {/if}
          </div>
        </div>

      {/if}

      {#if activeTab === 'extensions'}
        <div class="max-w-2xl">
          <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">Engines</h3>
          <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
            Container runtimes stacks can run on. <b>Enable</b> the ones this host should use; the
            <b>default</b> (checkmark) is used by new installs unless you pick another in the wizard. A stack's
            engine is fixed once installed, so an engine can't be disabled while stacks run on it.
          </p>
          <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
            {#each engines as e (e.name)}
              <div class="flex items-center gap-3 px-4 py-3">
                <button
                  on:click={() => e.enabled && setDefaultEngine(e.name)}
                  disabled={!e.enabled}
                  aria-label={e.default ? `${e.name} (default engine)` : `Set ${e.name} as default engine`}
                  title={e.enabled ? (e.default ? 'Default engine' : 'Set as default') : 'Enable this engine first'}
                  class="shrink-0 w-6 h-6 rounded-full border flex items-center justify-center transition-colors {e.default
                    ? 'bg-fjord-accent border-fjord-accent text-white'
                    : e.enabled
                      ? 'border-fjord-fg-dim/70 text-transparent hover:border-fjord-accent hover:bg-fjord-accent/10'
                      : 'border-fjord-border/50 text-transparent cursor-not-allowed opacity-40'}"
                  ><Icon name="check" size={13} /></button
                >
                <div class="min-w-0 flex-1">
                  <div class="flex items-center gap-2">
                    <span class="text-sm font-medium text-fjord-fg">{e.name}</span>
                    {#if e.default}<span class="text-[10px] font-semibold uppercase tracking-wide text-fjord-accent">default</span>{/if}
                    {#if e.available && !e.enabled}<span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">disabled</span>{/if}
                    {#if !e.available}<span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">not installed</span>{/if}
                  </div>
                  <div class="text-xs text-fjord-fg-dim truncate" title={e.available ? e.description : e.reason}>
                    {e.available ? e.description : e.reason || e.description}
                  </div>
                  {#if e.warning}
                    <div class="flex items-start gap-1.5 text-xs text-fjord-warning mt-1">
                      <Icon name="alert" size={12} class="shrink-0 mt-0.5" /> <span>{e.warning}</span>
                    </div>
                  {/if}
                </div>
                {#if !e.available && e.canInstall}
                  <button
                    on:click={() => installEngine(e.name)}
                    disabled={installingEngine === e.name}
                    class="shrink-0 flex items-center gap-1.5 bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-1.5 px-3 rounded-lg disabled:opacity-50"
                    >{#if installingEngine === e.name}<Spinner size={13} /> Installing…{:else}<Icon name="plus" size={13} /> Install{/if}</button
                  >
                {:else if e.available}
                  <Switch
                    checked={e.enabled}
                    disabled={togglingEngine === e.name}
                    title={e.enabled ? 'Disable this engine' : 'Enable this engine'}
                    label={e.enabled ? 'Disable ' + e.name : 'Enable ' + e.name}
                    on:change={(ev) => toggleEngine(e.name, ev.detail)}
                  />
                {/if}
              </div>
            {/each}
          </div>
        </div>

        <!-- features (provider plugins) -->
        <div class="max-w-2xl mt-8">
          <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">Features</h3>
          <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">Optional behaviors on top of the core. Homelab adds the Movies, TV, and Music presets under Storage → Folder sets and their automatic pick-up at install.</p>
          <div class="border border-fjord-border rounded-xl divide-y divide-fjord-border">
              {#each plugins as p (p.name)}
                <div class="flex items-center gap-3 px-4 py-3">
                  <div class="min-w-0 flex-1">
                    <div class="flex items-center gap-2">
                      <span class="text-sm font-medium text-fjord-fg">{p.label}</span>
                      {#if !p.enabled}<span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">off</span>{/if}
                    </div>
                    <div class="text-xs text-fjord-fg-dim">{p.description}</div>
                  </div>
                  <Switch
                    checked={p.enabled}
                    disabled={togglingPlugin === p.name}
                    title={p.enabled ? `Turn ${p.label} off` : `Turn ${p.label} on`}
                    label={p.enabled ? 'Disable ' + p.label : 'Enable ' + p.label}
                    on:change={(ev) => togglePlugin(p.name, ev.detail)}
                  />
                </div>
              {/each}
              {#if linuxContainers?.supported}
                <div class="px-4 py-3 space-y-2.5" data-setting-linux-containers>
                  <div class="flex items-center gap-3">
                    <div class="min-w-0 flex-1">
                      <div class="flex items-center gap-2">
                        <span class="text-sm font-medium text-fjord-fg">Allow Linux containers (Linuxulator)</span>
                        {#if !linuxContainers.enabled}<span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">off</span>{/if}
                      </div>
                      <div class="text-xs text-fjord-fg-dim">Pull and run Linux container images via Linuxulator, and show Linux catalogs in Settings → Catalogs.</div>
                    </div>
                    <Switch
                      checked={linuxContainers.enabled}
                      disabled={togglingLinuxContainers}
                      title={linuxContainers.enabled ? 'Turn Linux containers off' : 'Turn Linux containers on'}
                      label={linuxContainers.enabled ? 'Disable Allow Linux containers (Linuxulator)' : 'Enable Allow Linux containers (Linuxulator)'}
                      on:change={(ev) => linuxContainers && toggleLinuxContainers(ev.detail)}
                    />
                  </div>
                  {#if linuxContainers.enabled && !linuxContainers.ready}
                    <div class="rounded-lg border border-fjord-warning/40 bg-fjord-warning/10 p-3 space-y-2">
                      <div class="flex items-start justify-between gap-3">
                        <div class="flex items-start gap-2 min-w-0">
                          <Icon name="alert" size={15} class="text-fjord-warning shrink-0 mt-0.5" />
                          <div class="min-w-0">
                            <div class="text-xs font-semibold text-fjord-fg">Linux compatibility (Linuxulator) is not active</div>
                            {#if linuxContainers.detail}
                              <div class="text-xs text-fjord-fg-secondary mt-0.5">{linuxContainers.detail}</div>
                            {/if}
                          </div>
                        </div>
                        {#if linuxContainers.canInstall}
                          <button
                            type="button"
                            disabled={enablingLinuxulator}
                            on:click={enableLinuxulator}
                            class="shrink-0 flex items-center gap-1.5 px-3 py-1.5 rounded-md text-xs font-semibold bg-fjord-accent text-white hover:bg-fjord-accent-hover transition-colors disabled:opacity-60"
                          >
                            {#if enablingLinuxulator}<Spinner size={12} /> Enabling…{:else}Enable Linux compatibility{/if}
                          </button>
                        {/if}
                      </div>
                      {#if !linuxContainers.canInstall && linuxContainers.fix}
                        <FixSnippet fix={linuxContainers.fix} />
                      {/if}
                      {#if linuxulatorError}
                        <div class="text-xs text-fjord-danger">{linuxulatorError}</div>
                      {/if}
                    </div>
                  {/if}
                </div>
              {/if}
          </div>
        </div>



      {/if}

      {#if activeTab === 'catalogs'}
      <div class="max-w-2xl">
        <!-- automatic refresh -->
        <div class="flex flex-wrap items-center gap-x-3 gap-y-2 mb-5">
          <span class="text-xs font-semibold text-fjord-fg-muted">Refresh automatically</span>
          <div class="flex items-center gap-1">
            {#each refreshOptions as o}
              <button
                on:click={() => refreshInterval !== o && saveRefresh(o)}
                disabled={savingRefresh}
                class="px-2.5 py-1 rounded-md text-xs font-medium transition-colors {refreshInterval === o
                  ? 'bg-fjord-accent text-white'
                  : 'bg-fjord-card border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg'}"
                >{REFRESH_LABELS[o] ?? o}{#if o === refreshDefault && refreshInterval !== o}<span class="ml-1 text-[9px] uppercase tracking-wide opacity-60">default</span>{/if}</button
              >
            {/each}
          </div>
          <span class="text-[11px] text-fjord-fg-dim">
            {#if refreshInterval === 'off'}Only the Refresh buttons update catalogs.
            {:else if refreshLastError}<span class="text-fjord-warning">Last automatic refresh failed: {refreshLastError}</span>
            {:else if refreshNextDue}Next {until(refreshNextDue)}{#if refreshLastRun} · last run {ago(refreshLastRun)}{/if}
            {/if}
          </span>
        </div>

        <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">App catalogs</h3>
        <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
          App sources for the store. Each is a base URL publishing <code>catalog.json</code>, icons, and
          manifests (another fjord instance's <code>/catalog</code> URL also works). Order sets
          <b>priority</b>: the highest-priority catalog provides an app's icon and default repository.
        </p>

        {#if appCatalogs.length > 0}
          <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border mb-3">
            {#each appCatalogs as c, i (c.id)}
              {@const blockedByLinux = isForeignLinuxCatalog(c) && linuxGateOff}
              <!-- svelte-ignore a11y-no-static-element-interactions -->
              <div
                draggable={!c.builtin && movableCount > 1}
                on:dragstart={() => (dragCat = c.id)}
                on:dragend={clearCatDrag}
                on:dragover={(e) => onCatDragOver(e, c.id)}
                on:drop={() => commitCatalogDrop(c.id)}
                class="flex items-center gap-3 px-4 py-3 border-y-2 border-transparent transition-colors {!c.builtin &&
                movableCount > 1
                  ? 'cursor-grab active:cursor-grabbing'
                  : ''} {dragCat === c.id ? 'opacity-40' : ''} {dropCat === c.id && !dropCatAfter
                  ? '!border-t-fjord-accent'
                  : ''} {dropCat === c.id && dropCatAfter ? '!border-b-fjord-accent' : ''}"
              >
                {#if !c.builtin && movableCount > 1}
                  <div class="shrink-0 flex flex-col -my-1 {blockedByLinux ? 'opacity-45' : ''}">
                    <button
                      on:click={() => moveCatalog(i, -1)}
                      disabled={i === 0}
                      aria-label="Move {c.name} higher priority"
                      title="Higher priority"
                      class="text-fjord-fg-dim hover:text-fjord-fg disabled:opacity-30 disabled:hover:text-fjord-fg-dim"
                      ><Icon name="chevron-up" size={14} /></button
                    >
                    <button
                      on:click={() => moveCatalog(i, 1)}
                      disabled={i === movableCount - 1}
                      aria-label="Move {c.name} lower priority"
                      title="Lower priority"
                      class="text-fjord-fg-dim hover:text-fjord-fg disabled:opacity-30 disabled:hover:text-fjord-fg-dim"
                      ><Icon name="chevron-down" size={14} /></button
                    >
                  </div>
                {/if}
                <div class="shrink-0 w-8 h-8 rounded-md bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden text-fjord-fg-muted {blockedByLinux ? 'opacity-45' : ''}">
                  {#if c.icon}
                    <img src={c.icon} alt={c.name} class="w-5 h-5 object-contain" />
                  {:else}
                    <Icon name={c.builtin ? 'drive' : 'globe'} size={16} />
                  {/if}
                </div>
                <div class="min-w-0 flex-1">
                  <div class="flex items-center gap-2 flex-wrap {blockedByLinux ? 'opacity-50' : ''}">
                    {#if editingCatalog === c.id}
                      <!-- svelte-ignore a11y-autofocus -->
                      <input
                        autofocus
                        bind:value={catalogNameEdit}
                        on:keydown={(e) => { if (e.key === 'Enter') commitCatalogRename(c.id); else if (e.key === 'Escape') editingCatalog = null; }}
                        on:blur={() => (editingCatalog = null)}
                        class="text-sm font-medium text-fjord-fg bg-fjord-inset border border-fjord-accent rounded px-1.5 py-0.5 min-w-0 focus:outline-none"
                      />
                    {:else if c.builtin}
                      <span class="text-sm font-medium text-fjord-fg">{c.name}</span>
                    {:else}
                      <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
                      <span
                        on:click={() => { editingCatalog = c.id; catalogNameEdit = c.name; }}
                        title="Click to rename"
                        class="text-sm font-medium text-fjord-fg cursor-text hover:bg-fjord-border/40 rounded px-1 -mx-1"
                      >{c.name}</span>
                    {/if}
                    {#if isForeignLinuxCatalog(c)}
                      <LinuxulatorBadge compact />
                    {/if}
                    <span class="text-[11px] text-fjord-fg-dim">{#if c.apps > 0 && (c.bases ?? 0) > 0}{c.apps} apps, {c.bases} bases{:else}{c.apps} apps{/if}{#if c.fetchedAt} · fetched {ago(c.fetchedAt)}{/if}</span>
                    {#if c.enabled === false && !blockedByLinux}<span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">disabled</span>{/if}
                  </div>
                  <div class="text-xs text-fjord-fg-dim font-mono truncate {blockedByLinux ? 'opacity-45' : ''}" title={c.url}>
                    {c.url || 'seeded on disk, remove to stop serving it'}
                  </div>
                  {#if blockedByLinux}
                    <div class="text-xs text-fjord-fg-muted mt-1">
                      Inactive because Linux containers are turned off in
                      <button
                        type="button"
                        on:click={() => selectTab('extensions')}
                        class="text-fjord-accent hover:underline font-medium"
                      >Extensions</button>.
                    </div>
                  {/if}
                </div>
                {#if !c.builtin}
                  <Switch
                    checked={!blockedByLinux && (c.enabled ?? true)}
                    disabled={blockedByLinux}
                    title={blockedByLinux ? 'Turn on Allow Linux containers in Extensions first' : ((c.enabled ?? true) ? 'Disable: hide its apps from the store' : 'Enable: show its apps in the store')}
                    label={(c.enabled ?? true) ? 'Disable ' + c.name : 'Enable ' + c.name}
                    on:change={(ev) => !blockedByLinux && toggleCatalog(c.id, ev.detail)}
                  />
                  <button
                    on:click={() => refreshCatalog(c.id)}
                    disabled={busy === c.id}
                    aria-label="Refresh {c.name}"
                    title="Re-fetch this catalog"
                    class="shrink-0 flex items-center justify-center w-7 h-7 rounded-md text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border transition-colors disabled:opacity-50"
                    ><Icon name="refresh" size={14} class={busy === c.id ? 'animate-spin' : ''} /></button
                  >
                {/if}
                {#if confirmDelete === c.id}
                  <button on:click={() => removeCatalog(c.id)} class="text-xs px-2 py-1 rounded bg-fjord-danger hover:bg-fjord-danger-hover text-white">Remove</button>
                  <button on:click={() => (confirmDelete = '')} class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-fg">Cancel</button>
                {:else}
                  <button
                    on:click={() => (confirmDelete = c.id)}
                    class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-danger hover:bg-fjord-border transition-colors"
                    >Remove</button
                  >
                {/if}
              </div>
            {/each}
          </div>
        {:else}
          <p class="text-xs text-fjord-fg-faint italic mb-3">No app catalogs configured.</p>
        {/if}

        {#if availableAppCatalogs.length > 0}
          <div class="mt-3" data-available-catalogs>
            <div class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide mb-2 px-0.5">Available</div>
            <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
              {#each availableAppCatalogs as d (d.url)}
                <div class="flex items-center gap-3 px-4 py-3">
                  <div class="shrink-0 w-8 h-8 rounded-md bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden text-fjord-fg-muted">
                    {#if d.icon && !brokenDirIcons[d.url]}
                      <img
                        src={d.icon}
                        alt=""
                        class="w-5 h-5 object-contain"
                        on:error={() => (brokenDirIcons = { ...brokenDirIcons, [d.url]: true })}
                      />
                    {:else}
                      <Icon name="globe" size={16} />
                    {/if}
                  </div>
                  <div class="min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="text-sm font-medium text-fjord-fg">{d.name}</span>
                      {#each d.engines || [] as eng}
                        <span class="text-[10px] font-medium font-mono px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">{eng}</span>
                      {/each}
                      {#if linuxContainers?.supported && d.os?.includes('linux') && !d.os?.includes(about?.os || '')}
                        <LinuxulatorBadge compact />
                      {/if}
                    </div>
                    {#if d.description}
                      <div class="text-xs text-fjord-fg-dim">{d.description}</div>
                    {:else}
                      <div class="text-xs text-fjord-fg-dim font-mono truncate" title={d.url}>{d.url}</div>
                    {/if}
                  </div>
                  <button
                    type="button"
                    on:click={() => addCatalogSource(d.name, d.url, false)}
                    disabled={adding}
                    class="shrink-0 flex items-center gap-1.5 text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                  >{#if adding && addingURL === normCatalogURL(d.url)}<Spinner size={12} /> Adding…{:else}Add{/if}</button>
                </div>
              {/each}
            </div>
          </div>
        {/if}

        {#if customCatalogTarget === 'apps'}
          <div class="mt-3 flex flex-wrap items-center gap-2" data-custom-catalog-form>
            <input
              bind:value={newName}
              placeholder="name (e.g. homelab)"
              class="w-44 shrink-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
            />
            <input
              bind:value={newURL}
              placeholder={defaultCatalogURL || 'https://.../v1/apps'}
              class="flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body font-mono focus:outline-none focus:border-fjord-accent"
            />
            <button
              type="button"
              on:click={addCatalog}
              disabled={adding || !newName.trim() || !newURL.trim()}
              class="shrink-0 flex items-center gap-2 bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-2 px-4 rounded-lg disabled:opacity-50"
            ><Icon name="plus" size={13} /> {adding && addingURL === normCatalogURL(newURL) ? 'Adding…' : 'Add'}</button>
            <button
              type="button"
              on:click={() => { customCatalogTarget = ''; newName = ''; newURL = ''; }}
              disabled={adding}
              class="shrink-0 text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg py-2 px-2.5 rounded-lg transition-colors"
            >Cancel</button>
          </div>
        {:else}
          <div class="mt-3">
            <button
              type="button"
              data-custom-catalog-toggle
              on:click={() => { customCatalogTarget = 'apps'; newName = ''; newURL = ''; }}
              class="inline-flex items-center gap-1.5 text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors"
            ><Icon name="plus" size={13} /> Add app catalog URL</button>
          </div>
        {/if}

        <div class="mt-8" data-base-catalogs>
          <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">Base image catalogs</h3>
          <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
            {#if about?.os === 'freebsd'}
              OS base image sources offered when creating a persistent jail, with version tags cached from each catalog.
            {:else}
              OS base image sources offered when creating a persistent container, with version tags cached from each catalog.
            {/if}
          </p>

          {#if baseCatalogs.length > 0 || showSyntheticLinuxBases}
            <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border mb-3">
              {#each baseCatalogs as c (c.id)}
                {@const blockedByLinux = isForeignLinuxCatalog(c) && linuxGateOff}
                <div class="flex items-center gap-3 px-4 py-3" data-catalog-blocked={blockedByLinux ? 'linux' : undefined}>
                  <div class="shrink-0 w-8 h-8 rounded-md bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden text-fjord-fg-muted {blockedByLinux ? 'opacity-45' : ''}">
                    {#if c.icon}
                      <img src={c.icon} alt={c.name} class="w-5 h-5 object-contain" />
                    {:else}
                      <Icon name="terminal" size={16} />
                    {/if}
                  </div>
                  <div class="min-w-0 flex-1">
                    <div class="flex items-center gap-2 flex-wrap {blockedByLinux ? 'opacity-50' : ''}">
                      {#if editingCatalog === c.id}
                        <!-- svelte-ignore a11y-autofocus -->
                        <input
                          autofocus
                          bind:value={catalogNameEdit}
                          on:keydown={(e) => { if (e.key === 'Enter') commitCatalogRename(c.id); else if (e.key === 'Escape') editingCatalog = null; }}
                          on:blur={() => (editingCatalog = null)}
                          class="text-sm font-medium text-fjord-fg bg-fjord-inset border border-fjord-accent rounded px-1.5 py-0.5 min-w-0 focus:outline-none"
                        />
                      {:else}
                        <button
                          type="button"
                          on:click={() => { editingCatalog = c.id; catalogNameEdit = c.name; }}
                          title="Click to rename"
                          class="text-sm font-medium text-fjord-fg text-left cursor-text hover:bg-fjord-border/40 rounded px-1 -mx-1"
                        >{c.name}</button>
                      {/if}
                      {#if isForeignLinuxCatalog(c)}
                        <LinuxulatorBadge compact />
                      {/if}
                      <span class="text-[11px] text-fjord-fg-dim">{c.bases ?? 0} {(c.bases ?? 0) === 1 ? 'base' : 'bases'}{#if c.fetchedAt} · fetched {ago(c.fetchedAt)}{/if}</span>
                      {#if c.enabled === false && !blockedByLinux}<span class="text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">disabled</span>{/if}
                    </div>
                    <div class="text-xs text-fjord-fg-dim font-mono truncate {blockedByLinux ? 'opacity-45' : ''}" title={c.url}>
                      {c.url}
                    </div>
                    {#if blockedByLinux}
                      <div class="text-xs text-fjord-fg-muted mt-1">
                        Inactive because Linux containers are turned off in
                        <button
                          type="button"
                          on:click={() => selectTab('extensions')}
                          class="text-fjord-accent hover:underline font-medium"
                        >Extensions</button>.
                      </div>
                    {/if}
                  </div>
                  {#if !c.builtin}
                    <Switch
                      checked={!blockedByLinux && (c.enabled ?? true)}
                      disabled={blockedByLinux}
                      title={blockedByLinux ? 'Turn on Allow Linux containers in Extensions first' : ((c.enabled ?? true) ? 'Disable base images from this catalog' : 'Enable base images from this catalog')}
                      label={(c.enabled ?? true) ? 'Disable ' + c.name : 'Enable ' + c.name}
                      on:change={(ev) => !blockedByLinux && toggleCatalog(c.id, ev.detail)}
                    />
                    <button
                      on:click={() => refreshCatalog(c.id)}
                      disabled={busy === c.id}
                      aria-label="Refresh {c.name}"
                      title="Re-fetch this catalog"
                      class="shrink-0 flex items-center justify-center w-7 h-7 rounded-md text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border transition-colors disabled:opacity-50"
                      ><Icon name="refresh" size={14} class={busy === c.id ? 'animate-spin' : ''} /></button
                    >
                  {/if}
                  {#if confirmDelete === c.id}
                    <button on:click={() => removeCatalog(c.id)} class="text-xs px-2 py-1 rounded bg-fjord-danger hover:bg-fjord-danger-hover text-white">Remove</button>
                    <button on:click={() => (confirmDelete = '')} class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-fg">Cancel</button>
                  {:else}
                    <button
                      on:click={() => (confirmDelete = c.id)}
                      class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-danger hover:bg-fjord-border transition-colors"
                      >Remove</button
                    >
                  {/if}
                </div>
              {/each}
              {#if showSyntheticLinuxBases}
                <div class="flex items-center gap-3 px-4 py-3" data-catalog-blocked="linux">
                  <div class="shrink-0 w-8 h-8 rounded-md bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden text-fjord-fg-muted opacity-45">
                    <Icon name="terminal" size={16} />
                  </div>
                  <div class="min-w-0 flex-1">
                    <div class="flex items-center gap-2 flex-wrap opacity-50">
                      <span class="text-sm font-medium text-fjord-fg">Linux Bases</span>
                      <LinuxulatorBadge compact />
                    </div>
                    <div class="text-xs text-fjord-fg-muted mt-0.5">
                      Inactive because Linux containers are turned off in
                      <button
                        type="button"
                        on:click={() => selectTab('extensions')}
                        class="text-fjord-accent hover:underline font-medium"
                      >Extensions</button>.
                    </div>
                  </div>
                </div>
              {/if}
            </div>
          {:else if availableBaseCatalogs.length === 0}
            <p class="text-xs text-fjord-fg-faint italic mb-3">No base image catalogs configured.</p>
          {/if}

          {#if availableBaseCatalogs.length > 0}
            <div class="mt-3" data-available-base-catalogs>
              <div class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide mb-2 px-0.5">Available</div>
              <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
                {#each availableBaseCatalogs as d (d.url)}
                  <div class="flex items-center gap-3 px-4 py-3">
                    <div class="shrink-0 w-8 h-8 rounded-md bg-fjord-bg border border-fjord-border flex items-center justify-center overflow-hidden text-fjord-fg-muted">
                      {#if d.icon && !brokenDirIcons[d.url]}
                        <img
                          src={d.icon}
                          alt=""
                          class="w-5 h-5 object-contain"
                          on:error={() => (brokenDirIcons = { ...brokenDirIcons, [d.url]: true })}
                        />
                      {:else}
                        <Icon name="terminal" size={16} />
                      {/if}
                    </div>
                    <div class="min-w-0 flex-1">
                      <div class="flex flex-wrap items-center gap-2">
                        <span class="text-sm font-medium text-fjord-fg">{d.name}</span>
                        {#each d.engines || [] as eng}
                          <span class="text-[10px] font-medium font-mono px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-dim">{eng}</span>
                        {/each}
                        {#if linuxContainers?.supported && d.os?.includes('linux') && !d.os?.includes(about?.os || '')}
                          <LinuxulatorBadge compact />
                        {/if}
                      </div>
                      {#if d.description}
                        <div class="text-xs text-fjord-fg-dim">{d.description}</div>
                      {:else}
                        <div class="text-xs text-fjord-fg-dim font-mono truncate" title={d.url}>{d.url}</div>
                      {/if}
                    </div>
                    <button
                      type="button"
                      on:click={() => addCatalogSource(d.name, d.url, false)}
                      disabled={adding}
                      class="shrink-0 flex items-center gap-1.5 text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                    >{#if adding && addingURL === normCatalogURL(d.url)}<Spinner size={12} /> Adding…{:else}Add{/if}</button>
                  </div>
                {/each}
              </div>
            </div>
          {/if}

          {#if customCatalogTarget === 'bases'}
            <div class="mt-3 flex flex-wrap items-center gap-2" data-custom-base-catalog-form>
              <input
                bind:value={newName}
                placeholder="name (e.g. custom-bases)"
                class="w-44 shrink-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
              />
              <input
                bind:value={newURL}
                placeholder="https://.../v1/bases"
                class="flex-1 min-w-0 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body font-mono focus:outline-none focus:border-fjord-accent"
              />
              <button
                type="button"
                on:click={addCatalog}
                disabled={adding || !newName.trim() || !newURL.trim()}
                class="shrink-0 flex items-center gap-2 bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-2 px-4 rounded-lg disabled:opacity-50"
              ><Icon name="plus" size={13} /> {adding && addingURL === normCatalogURL(newURL) ? 'Adding…' : 'Add'}</button>
              <button
                type="button"
                on:click={() => { customCatalogTarget = ''; newName = ''; newURL = ''; }}
                disabled={adding}
                class="shrink-0 text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg py-2 px-2.5 rounded-lg transition-colors"
              >Cancel</button>
            </div>
          {:else}
            <div class="mt-3">
              <button
                type="button"
                data-custom-base-catalog-toggle
                on:click={() => { customCatalogTarget = 'bases'; newName = ''; newURL = ''; }}
                class="inline-flex items-center gap-1.5 text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors"
              ><Icon name="plus" size={13} /> Add base catalog URL</button>
            </div>
          {/if}
        </div>
      </div>

      {/if}
    {/if}

    {#if activeTab === 'maintenance'}
      {#key `${dateFormat}:${timeFormat}:${tzEffective}`}
      <div class="max-w-2xl flex flex-col gap-6" data-updates-settings>
        {#if noticeGroups.length > 0}
          <div data-maintenance-notices class="rounded-xl border border-fjord-danger/30 bg-fjord-danger/10 px-4 py-3 text-sm text-fjord-fg-body space-y-2.5">
            {#each noticeGroups as g (g.kind)}
              <div>
                <div class="font-semibold text-fjord-danger">
                  {#if g.kind === 'daily-restore-point'}
                    {g.items.length === 1 ? '1 app has failing restore points' : `${g.items.length} apps have failing restore points`}
                  {:else if g.kind === 'auto-update-no-snapshot'}
                    {g.items.length === 1 ? '1 app skipped automatic updates (no restore point)' : `${g.items.length} apps skipped automatic updates (no restore point)`}
                  {:else if g.kind === 'health-recovery'}
                    {g.items.length === 1 ? '1 app has failing health checks' : `${g.items.length} apps have failing health checks`}
                  {:else}
                    {g.items.length === 1 ? '1 app has failing automatic updates' : `${g.items.length} apps have failing automatic updates`}
                  {/if}
                </div>
                <div class="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-xs">
                  {#each g.items as item (item.stack)}
                    <button
                      type="button"
                      on:click={() => dispatch('select-stack', item.stack)}
                      class="underline decoration-dotted text-fjord-fg hover:text-fjord-accent transition-colors"
                      title={item.message || undefined}
                    >{item.displayName || item.stack}{#if item.count > 1} ({item.count}×){/if}{#if item.dismissed} (dismissed){/if}</button>
                  {/each}
                </div>
              </div>
            {/each}
          </div>
        {/if}

        {#if au?.paused}
          <div data-au-paused class="flex items-center gap-3 px-4 py-2.5 rounded-xl bg-fjord-danger/10 border border-fjord-danger/25 text-sm text-fjord-fg-body">
            <span class="flex-1">
              <b>Paused</b> since {isoDateTime(au.paused)}: two automatic updates failed within a day. See Last run
              below for details. Nothing updates by itself until you resume.
            </span>
            <button on:click={resumeAuto}
              class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium bg-fjord-accent text-white hover:bg-fjord-accent-hover transition-colors"
              >Resume</button>
          </div>
        {/if}

        <div>
          <div class="flex flex-wrap items-baseline justify-between gap-2 mb-2 px-0.5">
            <h3 class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide">Update checks</h3>
          </div>
          <div class="rounded-xl border border-fjord-border bg-fjord-card divide-y divide-fjord-border overflow-hidden">
            <div class="flex items-center justify-between gap-4 px-4 py-3" data-au-check-stopped>
              <div class="min-w-0 max-w-prose">
                <div class="text-sm font-medium text-fjord-fg">Check stopped apps for updates</div>
                <p class="text-xs text-fjord-fg-muted mt-0.5">
                  Include intentionally stopped apps in update badges and Update all. Automatic updates always skip stopped apps.
                </p>
              </div>
              <Switch checked={auCheckStopped} disabled={auSavingCheckStopped} label="Check stopped apps for updates" on:change={(e) => saveCheckStopped(e.detail)} />
            </div>
          </div>
        </div>

        <div>
          <div class="flex flex-wrap items-baseline justify-between gap-2 mb-2 px-0.5">
            <h3 class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide">Automatic updates</h3>
            <span class="text-xs text-fjord-fg-dim">Rebuilds and minor versions; majors wait</span>
          </div>
          <div class="rounded-xl border border-fjord-border bg-fjord-card divide-y divide-fjord-border overflow-hidden">
            <div class="flex items-center justify-between gap-4 px-4 py-3" data-au-default-for-new>
              <div class="min-w-0 max-w-prose">
                <div class="text-sm font-medium text-fjord-fg">Keep new apps up to date</div>
                <p class="text-xs text-fjord-fg-muted mt-0.5">
                  Change per app in the install wizard or its Settings tab.
                </p>
              </div>
              <Switch checked={auDefaultForNew} disabled={auSavingDefault} label="Keep new apps up to date" on:change={(e) => saveDefaultForNew(e.detail)} />
            </div>

            <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
              <div class="min-w-0">
                <div class="text-sm font-medium text-fjord-fg">Update window</div>
                {#if au?.next && !au?.running}
                  <div class="text-xs text-fjord-fg-muted mt-0.5" data-au-next>
                    Next: <span class="font-mono">{isoDateTime(au.next)}</span>
                  </div>
                {/if}
              </div>
              <div class="flex items-center gap-2 text-sm">
                <input id="au-start" aria-label="Update window start" type="time" step="900" bind:value={auStart} on:change={saveWindow}
                  class="bg-fjord-inset border border-fjord-border rounded-md px-2 py-1 font-mono text-fjord-fg-body focus:outline-none focus:border-fjord-accent" />
                <span class="text-xs text-fjord-fg-dim">to</span>
                <input id="au-end" aria-label="Update window end" type="time" step="900" bind:value={auEnd} on:change={saveWindow}
                  class="bg-fjord-inset border border-fjord-border rounded-md px-2 py-1 font-mono text-fjord-fg-body focus:outline-none focus:border-fjord-accent" />
              </div>
            </div>

            <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
              <div class="min-w-0">
                <div class="text-sm font-medium text-fjord-fg">Check for updates now</div>
                <div class="text-xs text-fjord-fg-muted mt-0.5">
                  {#if au?.running}
                    <span class="inline-flex items-center gap-1.5" data-au-running><Spinner size={12} /> Updating now…</span>
                  {:else}
                    One app at a time, checked to stay up.
                  {/if}
                </div>
              </div>
              <button on:click={runNow} disabled={!!au?.running || auStarting}
                class="shrink-0 text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                >Run now</button>
            </div>

            {#if (au?.stacksTotal ?? 0) > 0 || (au?.jailsTotal ?? 0) > 0}
              <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3" data-au-all-stacks>
                <div class="min-w-0 max-w-prose">
                  <div class="text-sm font-medium text-fjord-fg">
                    {(au?.stacksTotal ?? 0) > 0 ? 'Existing apps' : about?.os === 'freebsd' ? 'Existing jails' : 'Existing containers'}
                  </div>
                  {#if (au?.stacksTotal ?? 0) > 0}
                    <p class="text-xs text-fjord-fg-muted mt-0.5">
                      {au?.stacksOn ?? 0} of {au?.stacksTotal ?? 0} {(au?.stacksTotal ?? 0) === 1 ? 'app has' : 'apps have'} Keep up to date on.
                    </p>
                  {/if}
                  {#if (au?.jailsTotal ?? 0) > 0}
                    <p class="text-xs text-fjord-fg-dim mt-0.5">
                      {about?.os === 'freebsd' ? 'Jails' : 'Persistent containers'} are set individually in each {about?.os === 'freebsd' ? "jail's" : "container's"} Settings tab: {au?.jailsOn ?? 0} of {au?.jailsTotal ?? 0} on.
                    </p>
                  {/if}
                </div>
                {#if (au?.stacksTotal ?? 0) > 0}
                  <div class="flex items-center gap-2 shrink-0">
                    <button
                      type="button"
                      on:click={() => (auConfirmAll = true)}
                      disabled={auSavingAll || (au?.stacksOn ?? 0) >= (au?.stacksTotal ?? 0)}
                      class="text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                    >Turn on for all</button>
                    <button
                      type="button"
                      on:click={() => (auConfirmAll = false)}
                      disabled={auSavingAll || (au?.stacksOn ?? 0) === 0}
                      class="text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                    >Turn off for all</button>
                  </div>
                {/if}
              </div>
            {/if}

            <div class={au?.running ? 'opacity-60' : ''}>
              <button
                type="button"
                on:click={() => (auLastRunOpen = !auLastRunOpen)}
                disabled={!au?.last?.results?.length}
                class="w-full flex items-center justify-between gap-3 px-4 py-3 text-left transition-colors {au?.last?.results?.length ? 'hover:bg-fjord-border/20 cursor-pointer' : 'cursor-default'}"
              >
                <div class="min-w-0">
                  <div class="text-sm font-medium text-fjord-fg">{au?.running ? 'Previous run' : 'Last run'}</div>
                  {#if au?.last?.at && !au.last.at.startsWith('0001-')}
                    <div class="text-xs text-fjord-fg-muted mt-0.5" data-au-last>
                      {isoDateTime(au.last.at)}{au.last.trigger === 'automatic' ? '' : ', started by hand'}: {runSummary(au.last)}.
                    </div>
                  {:else}
                    <div class="text-xs text-fjord-fg-muted mt-0.5">Not run yet.</div>
                  {/if}
                </div>
                {#if au?.last?.results?.length}
                  <span class="inline-flex items-center gap-1 text-xs text-fjord-fg-muted shrink-0">
                    <span>Details</span>
                    <Icon name={auLastRunOpen ? 'chevron-up' : 'chevron-down'} size={12} />
                  </span>
                {/if}
              </button>
              {#if auLastRunOpen && au?.last?.results?.length}
                <div class="bg-fjord-inset border-t border-fjord-border px-4 py-2.5">
                  <ul class="divide-y divide-fjord-border/60 text-xs" data-au-results>
                    {#each au.last.results as r}
                      <li class="py-1.5 flex items-center justify-between gap-3">
                        <span class="font-medium text-fjord-fg-body">{r.stack}</span>
                        <span class={r.result === 'failed' || r.result === 'rolled back' ? 'text-fjord-danger' : r.result === 'updated' ? 'text-fjord-fg-body' : 'text-fjord-fg-muted'}>{resultLine(r)}</span>
                      </li>
                    {/each}
                  </ul>
                </div>
              {/if}
            </div>
          </div>
        </div>

        {#if storageDatasets?.hasZfs}
          {@const dsStacks = storageDatasets.stacks || []}
          {@const readyCount = dsStacks.filter((st) => !!st.dataset).length}
          {@const existingDsCount = dsStacks.filter((st) => !st.dataset && !!st.existingDataset).length}
          {@const plainFolderCount = dsStacks.filter((st) => !st.dataset && !st.existingDataset && !!st.plainFolder).length}
          {@const unmanagedCount = existingDsCount + plainFolderCount}
          {@const noDataCount = dsStacks.filter((st) => !st.dataset && !st.plainFolder).length}
          {@const statefulCount = readyCount + unmanagedCount}
          {@const datasetLocs = storageDatasets.locations.filter((l) => l.isDataset)}
          {@const nonDatasetLocs = storageDatasets.locations.filter((l) => !l.isDataset)}
          {@const needsZfsDatasetLoc = datasetLocs.length === 0 && nonDatasetLocs.length > 0 && !!storageDatasets.zfsCreateHint}
          {@const dailyCount = rpSettings?.dailyCount ?? 0}
          {@const rpCardDisabled = readyCount === 0 && (dsStacks.length > 0 || needsZfsDatasetLoc)}
          {@const showDailyRows = rpDefaultPolicy === 'daily' || dailyCount > 0}
          <div class="flex flex-col gap-6" data-restore-points-settings>
            <div>
              <h3 class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide mb-2 px-0.5">Restore points</h3>
              <div class="rounded-xl border border-fjord-border bg-fjord-card divide-y divide-fjord-border overflow-hidden {rpCardDisabled ? 'opacity-65' : ''}">
                <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
                  <div class="min-w-0 max-w-prose">
                    <div class="text-sm font-medium text-fjord-fg">New apps</div>
                    <p class="text-xs text-fjord-fg-muted mt-0.5">
                      {#if rpDefaultPolicy === 'off'}
                        New apps do not save automatic restore points unless turned on per app.
                      {:else if rpDefaultPolicy === 'daily'}
                        Saved before updates and daily at {formatHM(rpDailyTime, timeFormat)}. Change per app in its Settings tab.
                      {:else}
                        Saved automatically before updates. Change per app in its Settings tab.
                      {/if}
                    </p>
                  </div>
                  <div class="inline-flex rounded-lg border border-fjord-border bg-fjord-inset p-0.5 text-xs shrink-0">
                    {#each [
                      { id: 'off', label: 'Off' },
                      { id: 'updates', label: 'Before updates' },
                      { id: 'daily', label: 'Daily' },
                    ] as opt (opt.id)}
                      <button
                        type="button"
                        disabled={rpSaving || rpCardDisabled}
                        on:click={() => saveRestorePointSettings({ defaultPolicy: opt.id })}
                        class="rounded-md px-2.5 py-1 transition-colors disabled:pointer-events-none {rpDefaultPolicy === opt.id
                          ? 'bg-fjord-card font-semibold text-fjord-fg'
                          : 'text-fjord-fg-muted hover:text-fjord-fg'}"
                      >{opt.label}</button>
                    {/each}
                  </div>
                </div>

                <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
                  <div class="min-w-0 max-w-prose">
                    <div class="text-sm font-medium text-fjord-fg">Keep automatic restore points for</div>
                    <p class="text-xs text-fjord-fg-muted mt-0.5">Manual restore points stay until you delete them.</p>
                  </div>
                  <div class="inline-flex rounded-lg border border-fjord-border bg-fjord-inset p-0.5 text-xs shrink-0">
                    {#each [7, 14, 30, 90] as d (d)}
                      <button
                        type="button"
                        disabled={rpSaving || rpCardDisabled}
                        on:click={() => saveRestorePointSettings({ retentionDays: d })}
                        class="rounded-md px-2.5 py-1 transition-colors disabled:pointer-events-none {rpRetentionDays === d
                          ? 'bg-fjord-card font-semibold text-fjord-fg'
                          : 'text-fjord-fg-muted hover:text-fjord-fg'}"
                      >{d} days</button>
                    {/each}
                  </div>
                </div>

                {#if showDailyRows}
                  <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
                    <div class="min-w-0">
                      <div class="text-sm font-medium text-fjord-fg">Daily schedule time</div>
                      <p class="text-xs text-fjord-fg-muted mt-0.5">
                        {#if readyCount === 0}
                          No apps on a ZFS dataset yet.
                        {:else}
                          Applies to apps set to Daily ({dailyCount} of {readyCount} {readyCount === 1 ? 'app' : 'apps'} with a dataset).
                        {/if}
                      </p>
                    </div>
                    <input
                      type="time"
                      aria-label="Daily restore point time"
                      disabled={rpSaving || rpCardDisabled}
                      bind:value={rpDailyTime}
                      on:change={() => saveRestorePointSettings({ dailyTime: rpDailyTime })}
                      class="bg-fjord-inset border border-fjord-border rounded-md px-2 py-1 font-mono text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent disabled:opacity-50"
                    />
                  </div>

                  <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
                    <div class="min-w-0">
                      <div class="text-sm font-medium text-fjord-fg">Run daily restore points now</div>
                      <p class="text-xs text-fjord-fg-muted mt-0.5">
                        {#if rpSettings?.running || rpStarting}
                          Saving restore points…
                        {:else if dailyCount === 0}
                          No apps are set to Daily yet.
                        {:else if rpSettings?.next}
                          Next: <span class="font-mono">{isoDateTime(rpSettings.next)}</span>
                        {:else}
                          Saves a restore point for every app set to Daily.
                        {/if}
                      </p>
                    </div>
                    <button
                      type="button"
                      disabled={rpStarting || !!rpSettings?.running || dailyCount === 0 || rpCardDisabled}
                      on:click={runDailyRestorePointsNow}
                      class="shrink-0 text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg py-1.5 px-3 rounded-lg border border-fjord-border hover:bg-fjord-border/40 transition-colors disabled:opacity-40"
                    >Run now</button>
                  </div>
                {/if}
              </div>
            </div>

            <div>
              <h3 class="text-xs font-semibold text-fjord-fg-secondary uppercase tracking-wide mb-2 px-0.5">App datasets</h3>
              <div class="rounded-xl border border-fjord-border bg-fjord-card overflow-hidden">
                <button
                  type="button"
                  on:click={() => {
                    datasetsTouched = true;
                    datasetsExpanded = !datasetsExpanded;
                  }}
                  class="w-full flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-left hover:bg-fjord-border/20 transition-colors"
                >
                  <div class="min-w-0">
                    <div class="text-sm font-medium text-fjord-fg">
                      {#if statefulCount > 0}
                        {readyCount} of {statefulCount} {statefulCount === 1 ? 'app ready' : 'apps ready'} for restore points
                      {:else}
                        No apps with a data folder
                      {/if}
                    </div>
                    <div class="text-xs text-fjord-fg-muted mt-0.5">
                      {#if needsZfsDatasetLoc}
                        {nonDatasetLocs.map((l) => l.path).join(', ')} sits on the OS root dataset.
                      {:else if plainFolderCount === 0 && existingDsCount > 0}
                        Existing ZFS datasets are ready to use with fjord.
                      {:else if unmanagedCount > 0}
                        Each app needs its own ZFS dataset.
                      {:else if noDataCount > 0 && readyCount > 0}
                        Every app with a data folder has its own ZFS dataset ({noDataCount} without app data).
                      {:else if noDataCount > 0}
                        None of these apps use a dedicated app data folder.
                      {:else}
                        Every app on this host has its own ZFS dataset.
                      {/if}
                    </div>
                  </div>
                  <div class="flex items-center gap-2 shrink-0">
                    {#if needsZfsDatasetLoc}
                      <span class="rounded-full border border-fjord-accent/40 bg-fjord-accent/10 px-2 py-0.5 text-[11px] font-medium text-fjord-accent">Setup needed</span>
                    {:else if plainFolderCount === 0 && existingDsCount > 0}
                      <span class="rounded-full border border-fjord-accent/40 bg-fjord-accent/10 px-2 py-0.5 text-[11px] font-medium text-fjord-accent">{existingDsCount} existing {existingDsCount === 1 ? 'dataset' : 'datasets'}</span>
                    {:else if plainFolderCount > 0 && existingDsCount > 0}
                      <span class="rounded-full border border-fjord-accent/40 bg-fjord-accent/10 px-2 py-0.5 text-[11px] font-medium text-fjord-accent">{unmanagedCount} need setup</span>
                    {:else if unmanagedCount > 0}
                      <span class="rounded-full border border-fjord-accent/40 bg-fjord-accent/10 px-2 py-0.5 text-[11px] font-medium text-fjord-accent">{unmanagedCount} plain {unmanagedCount === 1 ? 'folder' : 'folders'}</span>
                    {:else if readyCount > 0}
                      <span class="rounded-full border border-fjord-success/40 bg-fjord-success/10 px-2 py-0.5 text-[11px] font-medium text-fjord-success">All ready</span>
                    {/if}
                    <span class="inline-flex items-center gap-1 text-xs text-fjord-fg-muted">Manage <Icon name={datasetsExpanded ? 'chevron-up' : 'chevron-down'} size={12} /></span>
                  </div>
                </button>

                {#if datasetsExpanded}
                  <div class="bg-fjord-inset border-t border-fjord-border px-4 py-3 space-y-3">
                    {#if needsZfsDatasetLoc}
                      <div class="rounded-lg border border-fjord-warning/35 bg-fjord-warning/10 px-3 py-2.5 text-xs text-fjord-fg-body space-y-2">
                        <div>
                          <span class="font-mono">{nonDatasetLocs.map((l) => l.path).join(', ')}</span> sits on the OS root dataset. fjord only snapshots dedicated app datasets so a restore never touches the OS.
                        </div>
                        {#if storageDatasets.canCreateDataset && storageDatasets.suggestedLocation}
                          {@const chosenPool = maintenancePool || (storageDatasets.suggestedDataset || '').split('/')[0] || 'zroot'}
                          {@const targetDs = chosenPool ? `${chosenPool}/${storageDatasets.suggestedLocation.replace(/^\/+/, '')}` : (storageDatasets.suggestedDataset || storageDatasets.suggestedLocation)}
                          {#if (storageDatasets.pools?.length ?? 0) > 1}
                            <div class="flex items-center gap-2 flex-wrap pt-0.5" data-zfs-pool-picker>
                              <span class="text-fjord-fg-muted">Pool</span>
                              {#each storageDatasets.pools || [] as p (p.name)}
                                <button
                                  type="button"
                                  on:click={() => (maintenancePool = p.name)}
                                  class="px-2 py-0.5 rounded-md font-mono border transition-colors {chosenPool === p.name
                                    ? 'border-fjord-accent bg-fjord-accent/15 text-fjord-fg font-semibold'
                                    : 'border-fjord-border bg-fjord-card text-fjord-fg-muted hover:text-fjord-fg'}"
                                >
                                  {p.name}{#if p.availableBytes} <span class="font-sans text-[11px] text-fjord-fg-dim">· {fmtBytes(p.availableBytes)} free</span>{/if}
                                </button>
                              {/each}
                            </div>
                          {/if}
                          <div class="flex flex-wrap items-center justify-between gap-3 pt-0.5">
                            <span class="text-fjord-fg-muted">
                              Creates <span class="font-mono">{targetDs}</span> and makes <span class="font-mono">{storageDatasets.suggestedLocation}</span> the default App data location.
                            </span>
                            <button
                              type="button"
                              disabled={!!creatingStorageDataset}
                              on:click={() => createStorageDataset(storageDatasets?.suggestedLocation || '/containers', true, (storageDatasets?.pools?.length ?? 0) > 1 ? chosenPool : '')}
                              class="shrink-0 rounded-lg bg-fjord-accent px-3 py-1.5 text-xs font-medium text-white hover:bg-fjord-accent-hover transition-colors disabled:opacity-50"
                            >{creatingStorageDataset ? 'Creating…' : `Use ${storageDatasets.suggestedLocation} dataset`}</button>
                          </div>
                        {:else}
                          <ol class="list-decimal list-inside space-y-1 text-fjord-fg-muted">
                            <li>
                              <span>Create a dedicated ZFS dataset on the host:</span>
                              <span class="mt-1 flex flex-wrap items-center gap-2">
                                <code class="rounded border border-fjord-border bg-fjord-bg px-2 py-0.5 font-mono text-fjord-fg">{storageDatasets.zfsCreateHint}</code>
                                <button
                                  type="button"
                                  class="text-fjord-accent hover:underline"
                                  on:click={async () => {
                                    if (await copyText(storageDatasets?.zfsCreateHint || '')) {
                                      toast('Command copied', { kind: 'success' });
                                    }
                                  }}
                                >Copy</button>
                              </span>
                            </li>
                            <li>
                              Add <span class="font-mono">{zfsHintMountpoint(storageDatasets.zfsCreateHint)}</span> in <button type="button" class="text-fjord-accent hover:underline" on:click={() => selectTab('storage')}>Settings → Storage</button> and move it to the top so new apps get their own dataset automatically.
                            </li>
                          </ol>
                        {/if}
                      </div>
                    {:else if nonDatasetLocs.length > 0 && datasetLocs.length > 0}
                      <div class="rounded-lg border border-fjord-border bg-fjord-card px-3 py-2 text-xs text-fjord-fg-muted">
                        {#if defaultLocInfo && !defaultLocInfo.isDataset}
                          Default location <span class="font-mono">{defaultLocInfo.path}</span> sits on the OS root dataset, so new apps stored there cannot save ZFS restore points. Set up <span class="font-mono">{defaultLocInfo.path}</span> on ZFS or make <span class="font-mono">{datasetLocs[0].path}</span> the default in <button type="button" class="text-fjord-accent hover:underline" on:click={() => selectTab('storage')}>Settings → Storage</button>.
                        {:else}
                          <span class="font-mono">{nonDatasetLocs.map((l) => l.path).join(', ')}</span> sits on the OS root dataset, so apps stored there cannot use restore points. New apps installed in <span class="font-mono">{datasetLocs[0].path}</span> get their own ZFS dataset automatically.
                        {/if}
                      </div>
                    {/if}

                    {#if dsStacks.length > 0}
                      {@const eligibleStacks = dsStacks.filter((st) => !st.dataset && st.eligible)}
                      {@const allExisting = eligibleStacks.length > 0 && eligibleStacks.every((st) => st.existingDataset)}
                      {@const someExisting = eligibleStacks.some((st) => st.existingDataset)}
                      {@const totalMoveBytes = eligibleStacks.reduce((sum, st) => sum + (st.sizeBytes || 0), 0)}
                      {#if eligibleStacks.length > 1}
                        <div class="flex flex-wrap items-center justify-between gap-2 pb-1">
                          <span class="text-xs text-fjord-fg-muted">
                            {#if allExisting}
                              {eligibleStacks.length} existing datasets ready to use
                            {:else if someExisting}
                              {eligibleStacks.length} apps ready for ZFS datasets{#if totalMoveBytes > 0} ({fmtBytes(totalMoveBytes)} to move){/if}
                            {:else}
                              {eligibleStacks.length} apps ready to move{#if totalMoveBytes > 0} ({fmtBytes(totalMoveBytes)} total){/if}
                            {/if}
                          </span>
                          <button
                            type="button"
                            data-migrate-all
                            disabled={migratingStack !== '' || migrateAllStarting || !!activeMigrateJob}
                            on:click={openMigrateAllDialog}
                            class="rounded-md border border-fjord-border bg-fjord-card px-2.5 py-1 text-xs font-medium text-fjord-fg hover:bg-fjord-border disabled:opacity-50"
                          >{#if activeMigrateJob}{allExisting ? 'Using…' : someExisting ? 'Working…' : 'Moving…'}{:else if allExisting}Use all ({eligibleStacks.length})…{:else if someExisting}Set up all ({eligibleStacks.length})…{:else}Move all ({eligibleStacks.length})…{/if}</button>
                        </div>
                      {/if}
                      <ul class="divide-y divide-fjord-border/60 text-xs">
                        {#each dsStacks as st (st.name)}
                          {@const isMoving = migratingStack === st.name || activeMigrateJob?.current === st.name}
                          <li class="py-2 flex flex-wrap items-center justify-between gap-2">
                            <div class="min-w-0">
                              <span class="font-medium text-fjord-fg">{st.displayName || st.name}</span>
                              {#if st.dataset}
                                <span class="ml-2 font-mono text-fjord-fg-dim">{st.dataset}</span>
                              {:else if st.plainFolder}
                                <span class="ml-2 font-mono text-fjord-fg-dim">{st.plainFolder}</span>
                                {#if st.eligible && st.targetDataset}
                                  {#if st.existingDataset}
                                    <div class="text-fjord-fg-dim mt-0.5">Existing dataset: <span class="font-mono">{st.targetDataset}</span></div>
                                  {:else}
                                    <div class="text-fjord-fg-dim mt-0.5">→ <span class="font-mono">{st.targetDataset}</span></div>
                                  {/if}
                                {/if}
                              {/if}
                              {#if !st.dataset && !st.eligible && st.reason}
                                <div class="text-fjord-fg-dim mt-0.5">{st.reason}</div>
                              {/if}
                            </div>
                            <div class="shrink-0">
                              {#if st.dataset}
                                <span class="rounded-full border border-fjord-success/40 bg-fjord-success/10 px-2 py-0.5 text-[11px] font-medium text-fjord-success">Own dataset</span>
                              {:else if st.eligible}
                                <button
                                  type="button"
                                  disabled={migratingStack !== '' || !!activeMigrateJob}
                                  on:click={() => openMigrateStackDialog(st)}
                                  class="rounded-md border border-fjord-border bg-fjord-card px-2.5 py-1 text-xs font-medium text-fjord-fg hover:bg-fjord-border disabled:opacity-50"
                                >{#if st.existingDataset}{isMoving ? 'Using…' : 'Use dataset…'}{:else}{isMoving ? 'Moving…' : 'Move to dataset…'}{/if}</button>
                              {:else if st.existingDataset}
                                <span class="rounded-full border border-fjord-border px-2 py-0.5 text-[11px] text-fjord-fg-dim">Existing dataset</span>
                              {:else if st.plainFolder}
                                <span class="rounded-full border border-fjord-border px-2 py-0.5 text-[11px] text-fjord-fg-dim">Plain folder</span>
                              {:else}
                                <span class="rounded-full border border-fjord-border px-2 py-0.5 text-[11px] text-fjord-fg-dim">No app data</span>
                              {/if}
                            </div>
                          </li>
                        {/each}
                      </ul>
                    {/if}
                  </div>
                {/if}
              </div>
            </div>
          </div>
        {/if}
      </div>
      {/key}
    {/if}

    {#if activeTab === 'names'}
      <div class="max-w-2xl flex flex-col gap-6">
        <div>
          <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">Reverse proxy</h3>
          {#if $names.provider && !$names.linked}
            <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
              <span class="font-mono">{$names.provider}</span>, installed here, gives your apps names{#if $names.domain} like <span class="font-mono">radarr.{$names.domain}</span>{/if}.
              {#if $names.error}<span class="text-fjord-warning">{$names.error}</span>{:else if $names.ready}Working. Apps get names from the ▾ beside Open, or at install.{:else}Not ready yet; finish its setup on its own page.{/if}
            </p>
            {#if $names.disconnected}
              <p class="text-xs text-fjord-fg-dim max-w-prose mb-2">
                In <span class="font-mono">{$names.provider}</span>'s Settings, open Connected apps, choose "Connect a fjord…", and paste the link here to reconnect.
              </p>
              <form on:submit|preventDefault={doLink} class="flex gap-2 flex-wrap" data-reconnect-local-proxy>
                <input bind:value={linkText} placeholder="https://proxy.apps.lan/link#code=XXXX-XXXX" spellcheck="false" autocomplete="off"
                  class="flex-1 basis-72 min-w-0 px-3 py-1.5 rounded-md bg-fjord-inset border border-fjord-border text-sm font-mono text-fjord-fg-body focus:outline-none focus:border-fjord-accent" />
                <button disabled={linkBusy || !linkText.trim()} class="px-4 py-1.5 rounded-md text-sm font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover disabled:opacity-40">{linkBusy ? 'Linking…' : 'Reconnect'}</button>
              </form>
              {#if linkError}<p class="text-xs text-fjord-warning mt-2">{linkError}</p>{/if}
            {/if}
            {#if $names.ready && nameStacks.length}
              <div class="mt-3"><NamesPrompt stack={{ name: $names.provider || '' }} stacks={nameStacks} /></div>
            {/if}
          {:else if $names.linked}
            <div class="bg-fjord-card border border-fjord-border rounded-lg p-4 flex items-center justify-between gap-3 flex-wrap">
              <div class="min-w-0">
                <div class="text-sm text-fjord-fg">Linked to <span class="font-mono">{$names.provider}</span>{#if $names.domain}: names like <span class="font-mono">radarr.{$names.domain}</span>{/if}</div>
                <div class="text-xs text-fjord-fg-dim mt-0.5">
                  {#if $names.error}<span class="text-fjord-warning">{$names.error}</span>{:else if $names.ready}Working. Apps get names from the ▾ beside Open, or at install.{:else}Not ready yet; finish its setup on its own page.{/if}
                </div>
              </div>
              <button on:click={doUnlink} class="shrink-0 px-3 py-1.5 rounded-md text-sm font-medium bg-fjord-card border border-fjord-border text-fjord-fg-secondary hover:text-fjord-danger hover:border-fjord-danger/40">Unlink</button>
            </div>
            {#if $names.disconnected}
              <div class="mt-3">
                <p class="text-xs text-fjord-fg-dim max-w-prose mb-2">
                  In <span class="font-mono">{$names.provider}</span>'s Settings, open Connected apps, choose "Connect a fjord…", and paste the link here to reconnect.
                </p>
                <form on:submit|preventDefault={doLink} class="flex gap-2 flex-wrap" data-reconnect-linked-proxy>
                  <input bind:value={linkText} placeholder="https://proxy.apps.lan/link#code=XXXX-XXXX" spellcheck="false" autocomplete="off"
                    class="flex-1 basis-72 min-w-0 px-3 py-1.5 rounded-md bg-fjord-inset border border-fjord-border text-sm font-mono text-fjord-fg-body focus:outline-none focus:border-fjord-accent" />
                  <button disabled={linkBusy || !linkText.trim()} class="px-4 py-1.5 rounded-md text-sm font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover disabled:opacity-40">{linkBusy ? 'Linking…' : 'Reconnect'}</button>
                </form>
                {#if linkError}<p class="text-xs text-fjord-warning mt-2">{linkError}</p>{/if}
              </div>
            {/if}
            {#if $names.ready && nameStacks.length}
              <div class="mt-3"><NamesPrompt stack={{ name: $names.provider || '' }} stacks={nameStacks} /></div>
            {/if}
          {:else}
            <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">
              A reverse proxy gives your apps names and HTTPS, like <span class="font-mono">radarr.apps.lan</span>. Install one from the store and it links by itself. One on another machine: open its Settings, Connected apps, "Connect a fjord…", and paste the link here.
            </p>
            <form on:submit|preventDefault={doLink} class="flex gap-2 flex-wrap">
              <input bind:value={linkText} placeholder="https://proxy.apps.lan/link#code=XXXX-XXXX" spellcheck="false" autocomplete="off"
                class="flex-1 basis-72 min-w-0 px-3 py-1.5 rounded-md bg-fjord-inset border border-fjord-border text-sm font-mono text-fjord-fg-body focus:outline-none focus:border-fjord-accent" />
              <button disabled={linkBusy || !linkText.trim()} class="px-4 py-1.5 rounded-md text-sm font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover disabled:opacity-40">{linkBusy ? 'Linking…' : 'Link'}</button>
            </form>
            {#if linkError}<p class="text-xs text-fjord-warning mt-2">{linkError}</p>{/if}
          {/if}
        </div>
        {#if $names.provider}
          <div>
            <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">Fjord HTTPS address</h3>
            {#if !$names.ready}
              <p class="text-xs text-fjord-fg-dim">Available once the reverse proxy is ready.</p>
            {:else if !selfHttps?.enabled}
              <form on:submit|preventDefault={doPublishSelfHttps} class="flex gap-2 flex-wrap items-center" data-self-https-publish>
                <div class="flex items-center rounded-md bg-fjord-inset border border-fjord-border focus-within:border-fjord-accent overflow-hidden">
                  <input
                    bind:value={selfHttpsName}
                    placeholder="fjord"
                    spellcheck="false"
                    autocomplete="off"
                    maxlength="40"
                    aria-label="Fjord HTTPS subdomain"
                    class="w-36 px-3 py-1.5 bg-transparent text-sm font-mono text-fjord-fg-body focus:outline-none"
                  />
                  {#if $names.domain}
                    <span class="pr-3 text-sm font-mono text-fjord-fg-dim select-none">.{$names.domain}</span>
                  {/if}
                </div>
                <button
                  disabled={selfHttpsBusy}
                  class="px-4 py-1.5 rounded-md text-sm font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover disabled:opacity-40"
                >{selfHttpsBusy ? 'Publishing…' : 'Publish'}</button>
              </form>
              {#if selfHttpsError}<p class="text-xs text-fjord-warning mt-2">{selfHttpsError}</p>{/if}
            {:else}
              <div class="bg-fjord-card border border-fjord-border rounded-lg divide-y divide-fjord-border" data-self-https-card>
                <div class="p-4 flex items-center justify-between gap-3 flex-wrap">
                  <div class="min-w-0 space-y-1">
                    <a
                      href="https://{selfHttps.hostname}"
                      target="_blank"
                      rel="noopener noreferrer"
                      class="text-sm font-mono text-fjord-accent hover:underline break-all"
                    >https://{selfHttps.hostname}</a>
                    <div class="flex flex-wrap items-center gap-2 text-xs">
                      {#if selfPingState === 'checking'}
                        <span class="inline-flex items-center gap-1.5 text-fjord-fg-dim"><Spinner size={12} /> Checking reachability…</span>
                      {:else if selfPingState === 'ok'}
                        <span class="text-fjord-success">Reachable over HTTPS</span>
                      {:else if selfPingState === 'unreachable'}
                        {#if $deviceTrust === 'untrusted' && selfTrustHref}
                          <span class="text-fjord-warning">Certificate not trusted in this browser.</span>
                          <a href={selfTrustHref} target="_blank" rel="noopener noreferrer" class="text-fjord-accent hover:underline">Trust certificate</a>
                        {:else}
                          <span class="text-fjord-warning">Not reachable from this browser yet.</span>
                        {/if}
                      {/if}
                    </div>
                  </div>
                  <div class="flex items-center gap-2 shrink-0">
                    {#if selfPingState !== 'ok' && selfPingState !== 'checking'}
                      <button
                        type="button"
                        on:click={() => checkSelfHttpsPing()}
                        class="px-3 py-1.5 rounded-md text-xs font-medium bg-fjord-card border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg"
                      >Check again</button>
                    {/if}
                    <button
                      type="button"
                      on:click={doUnpublishSelfHttps}
                      disabled={selfHttpsBusy || blockedPlainHttpOrigin}
                      class="px-3 py-1.5 rounded-md text-sm font-medium bg-fjord-card border border-fjord-border text-fjord-fg-secondary hover:text-fjord-danger hover:border-fjord-danger/40 disabled:opacity-40"
                    >Remove</button>
                  </div>
                </div>
                <div class="p-4 space-y-2.5">
                  <div class="flex items-center justify-between gap-4">
                    <span class="text-sm font-medium text-fjord-fg">Require HTTPS on LAN</span>
                    <Switch
                      checked={selfHttps.requireHttps}
                      disabled={requireSwitchDisabled}
                      label="Require HTTPS on LAN"
                      on:change={(e) => doToggleRequireHttps(e.detail)}
                    />
                  </div>
                  {#if requireDisabledNote}
                    <p class="text-xs text-fjord-fg-dim max-w-prose">{requireDisabledNote}</p>
                  {/if}
                  {#if selfHttps.pendingConfirm}
                    <div class="rounded-lg border border-fjord-accent/40 bg-fjord-accent/10 p-3 flex flex-wrap items-center justify-between gap-3" data-self-https-confirm>
                      {#if onSelfHttpsOrigin}
                        <p class="text-xs text-fjord-fg-body max-w-prose">Confirm within {confirmSeconds}s to keep HTTPS required, or plain HTTP returns automatically.</p>
                        <div class="flex items-center gap-2 shrink-0">
                          <button
                            type="button"
                            on:click={doConfirmSelfHttps}
                            disabled={selfHttpsBusy}
                            class="px-3 py-1.5 rounded-md text-xs font-semibold bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50"
                          >Confirm HTTPS access</button>
                          <button
                            type="button"
                            on:click={() => doToggleRequireHttps(false)}
                            disabled={selfHttpsBusy}
                            class="px-3 py-1.5 rounded-md text-xs font-medium border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg"
                          >Cancel</button>
                        </div>
                      {:else}
                        <p class="text-xs text-fjord-fg-body max-w-prose">Open the HTTPS address and confirm within {confirmSeconds}s, or plain HTTP returns automatically.</p>
                        <div class="flex items-center gap-2 shrink-0">
                          <a
                            href="https://{selfHttps.hostname}/#/settings/names"
                            class="px-3 py-1.5 rounded-md text-xs font-semibold bg-fjord-accent hover:bg-fjord-accent-hover text-white"
                          >Open HTTPS address</a>
                          {#if onLoopbackOrigin}
                            <button
                              type="button"
                              on:click={() => doToggleRequireHttps(false)}
                              disabled={selfHttpsBusy}
                              class="px-3 py-1.5 rounded-md text-xs font-medium border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg"
                            >Cancel</button>
                          {/if}
                        </div>
                      {/if}
                    </div>
                  {/if}
                  {#if selfHttps.requireHttps}
                    <p class="text-xs text-fjord-fg-dim max-w-prose">
                      Loopback and the host CLI stay open. On the host, run <code class="font-mono">fjord allow-http</code> to allow HTTP again.
                    </p>
                  {/if}
                </div>
              </div>
            {/if}
          </div>
        {/if}
        <div>
          <h3 class="text-sm font-semibold text-fjord-fg-secondary mb-1">This fjord</h3>
          <p class="text-xs text-fjord-fg-dim max-w-prose mb-3">How a proxy lists it when more than one fjord is connected. Its id{#if $names.self}&nbsp;(<span class="font-mono">{$names.self.id}</span>){/if} never changes.</p>
          <form on:submit|preventDefault={saveSelf} class="flex gap-2 flex-wrap items-center">
            <span class="text-sm text-fjord-fg-secondary">fjord on</span>
            <input bind:value={selfName} on:input={() => (selfEdited = true)} spellcheck="false" autocomplete="off" maxlength="40"
              class="basis-48 min-w-0 px-3 py-1.5 rounded-md bg-fjord-inset border border-fjord-border text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent" />
            <button disabled={!selfEdited || !selfName.trim()} class="px-4 py-1.5 rounded-md text-sm font-medium bg-fjord-card border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg disabled:opacity-40">Save</button>
          </form>
        </div>
      </div>
    {/if}

    {#if activeTab === 'account'}
      <Account />
    {/if}

    {#if about && activeTab !== 'names' && activeTab !== 'account'}
      <p class="text-xs text-fjord-fg-faint mt-6 max-w-2xl">
        Everything else comes from the daemon's environment (<code>FJORD_*</code> variables, via rc.conf on FreeBSD,
        the systemd unit on Linux, or the container environment). Host readiness checks live on the <b>System</b> page.
      </p>
    {/if}
  </div>
</div>

{#if pickAppData !== null}
  <DirPicker
    disallowRoot
    start={appData[pickAppData] || '/'}
    on:select={(e) => {
      if (pickAppData !== null) appData[pickAppData] = e.detail;
      appData = appData;
      pickAppData = null;
    }}
    on:close={() => (pickAppData = null)}
  />
{/if}

{#if confirmMigrateStack}
  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
  <div
    class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-50 p-4"
    on:click|self={closeMigrateStackDialog}
    role="dialog"
    aria-modal="true"
    aria-labelledby="migrate-stack-title"
    tabindex="-1"
  >
    <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-md p-6 flex flex-col gap-4">
      {#if confirmMigrateStack.existingDataset}
        <h3 id="migrate-stack-title" class="text-lg font-bold text-fjord-fg">Use existing dataset for {confirmMigrateStack.displayName || confirmMigrateStack.name}?</h3>
        <p class="text-fjord-fg-muted text-sm leading-relaxed">
          <span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.plainFolder}</span> is already mounted from <span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.targetDataset}</span>. fjord will use it for restore points without stopping the app or copying data.
        </p>
      {:else}
        <h3 id="migrate-stack-title" class="text-lg font-bold text-fjord-fg">Move {confirmMigrateStack.displayName || confirmMigrateStack.name} to its own ZFS dataset?</h3>
        <p class="text-fjord-fg-muted text-sm leading-relaxed">
          {#if confirmMigrateStack.crossLocation}
            Stops {confirmMigrateStack.displayName || confirmMigrateStack.name}, copies <span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.plainFolder}</span> to <span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.targetDir}</span> (<span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.targetDataset}</span>), updates its volume paths, and restarts it automatically. Reverts untouched if anything fails.
          {:else}
            Stops {confirmMigrateStack.displayName || confirmMigrateStack.name}, moves <span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.plainFolder}</span> into <span class="font-mono text-xs text-fjord-fg-body">{confirmMigrateStack.targetDataset}</span>, and restarts it automatically. Reverts untouched if anything fails.
          {/if}
        </p>
        <label class="flex items-start gap-2 text-xs text-fjord-fg-body cursor-pointer">
          <input type="checkbox" bind:checked={migrateKeepOld} class="mt-0.5 accent-fjord-accent" />
          <span>
            Keep the original folder as a backup copy
            <span class="block text-fjord-fg-muted mt-0.5">Renamed beside the dataset (<code class="font-mono">.pre-dataset-…</code>); uncheck to remove the old folder after the move succeeds.</span>
          </span>
        </label>
      {/if}
      <div class="flex justify-end gap-3 pt-1">
        <button
          type="button"
          on:click={closeMigrateStackDialog}
          class="px-4 py-2 rounded-md text-sm font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors"
        >Cancel</button>
        <button
          type="button"
          on:click={() => {
            const target = confirmMigrateStack;
            const keep = migrateKeepOld;
            closeMigrateStackDialog();
            if (target) moveStackToDataset(target.name, keep);
          }}
          class="px-4 py-2 rounded-md text-sm font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover transition-colors"
        >{confirmMigrateStack.existingDataset ? 'Use dataset' : 'Move to dataset'}</button>
      </div>
    </div>
  </div>
{/if}

{#if confirmMigrateAll}
  {@const eligibleNow = (storageDatasets?.stacks || []).filter((st) => !st.dataset && st.eligible)}
  {@const adoptNow = eligibleNow.filter((st) => st.existingDataset)}
  {@const moveNow = eligibleNow.filter((st) => !st.existingDataset)}
  {@const totalNow = moveNow.reduce((sum, st) => sum + (st.sizeBytes || 0), 0)}
  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
  <div
    class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-50 p-4"
    on:click|self={closeMigrateAllDialog}
    role="dialog"
    aria-modal="true"
    aria-labelledby="migrate-all-title"
    tabindex="-1"
  >
    <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-md p-6 flex flex-col gap-4">
      {#if moveNow.length === 0}
        <h3 id="migrate-all-title" class="text-lg font-bold text-fjord-fg">Use existing datasets for all {adoptNow.length} apps?</h3>
        <p class="text-fjord-fg-muted text-sm leading-relaxed">
          Uses all {adoptNow.length} existing ZFS datasets for restore points. No data is copied and apps stay running.
        </p>
      {:else if adoptNow.length > 0}
        <h3 id="migrate-all-title" class="text-lg font-bold text-fjord-fg">Set up ZFS datasets for all {eligibleNow.length} apps?</h3>
        <p class="text-fjord-fg-muted text-sm leading-relaxed">
          Uses {adoptNow.length} existing {adoptNow.length === 1 ? 'dataset' : 'datasets'} in place without downtime, and moves {moveNow.length} plain-folder {moveNow.length === 1 ? 'app' : 'apps'} one at a time{#if totalNow > 0} ({fmtBytes(totalNow)} total){/if}: stops each app, copies its data to its own dataset, and restarts it. If one fails, it reverts untouched and continues with the rest. Keeps running if you leave this page.
        </p>
      {:else}
        <h3 id="migrate-all-title" class="text-lg font-bold text-fjord-fg">Move all {eligibleNow.length} apps to ZFS datasets?</h3>
        <p class="text-fjord-fg-muted text-sm leading-relaxed">
          Moves apps one at a time{#if totalNow > 0} ({fmtBytes(totalNow)} total){/if}: stops each app, copies its data to its own dataset, and restarts it before starting the next. If one fails, it reverts untouched and continues with the rest. Keeps running if you leave this page.
        </p>
      {/if}
      {#if moveNow.length > 0}
        <label class="flex items-start gap-2 text-xs text-fjord-fg-body cursor-pointer">
          <input type="checkbox" bind:checked={migrateAllKeepOld} class="mt-0.5 accent-fjord-accent" />
          <span>
            Keep original folders as backup copies
            <span class="block text-fjord-fg-muted mt-0.5">Renamed beside each dataset (<code class="font-mono">.pre-dataset-…</code>); uncheck to remove each old folder after its move succeeds.</span>
          </span>
        </label>
      {/if}
      <div class="flex justify-end gap-3 pt-1">
        <button
          type="button"
          on:click={closeMigrateAllDialog}
          class="px-4 py-2 rounded-md text-sm font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors"
        >Cancel</button>
        <button
          type="button"
          on:click={() => {
            closeMigrateAllDialog();
            startMigrateAll();
          }}
          class="px-4 py-2 rounded-md text-sm font-medium text-white bg-fjord-accent hover:bg-fjord-accent-hover transition-colors"
        >{moveNow.length === 0 ? `Use all (${adoptNow.length})` : adoptNow.length > 0 ? `Set up all (${eligibleNow.length})` : `Move all (${eligibleNow.length})`}</button>
      </div>
    </div>
  </div>
{/if}

{#if auConfirmAll !== null}
  <ConfirmDialog
    title={auConfirmAll ? 'Turn Keep up to date on for all apps?' : 'Turn Keep up to date off for all apps?'}
    message={auConfirmAll
      ? `Turns automatic updates on for all ${au?.stacksTotal ?? 0} existing apps, overriding any turned off by hand.`
      : `Turns automatic updates off for all ${au?.stacksTotal ?? 0} existing apps, overriding your per-app switches.`}
    confirmLabel={auConfirmAll ? 'Turn on for all' : 'Turn off for all'}
    danger={!auConfirmAll}
    on:cancel={() => (auConfirmAll = null)}
    on:confirm={() => {
      const next = auConfirmAll;
      auConfirmAll = null;
      if (next !== null) setAllStacks(next);
    }}
  />
{/if}
