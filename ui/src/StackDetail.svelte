<script lang="ts">
  import { isoDate, isoDateTime } from './when';
  import { activeNotices, toldByNotice, type NoticeKind } from './failureNotices';
  import HistoryList from './HistoryList.svelte';
  import { onMount, tick } from 'svelte';
  import { staleNote } from './staleNote';
  import { ensureRemoteVolume, remoteKind } from './remote';
  import Editor from './Editor.svelte';
  import BottomDrawer from './BottomDrawer.svelte';
  import ChangeVersionModal from './ChangeVersionModal.svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import IconPickerModal from './IconPickerModal.svelte';
  import type { PendingIconSelection } from './iconPicker';
  import RestartPolicy from './RestartPolicy.svelte';
  import RecoveryPolicy from './RecoveryPolicy.svelte';
  import KeepUpToDate from './KeepUpToDate.svelte';
  import RestorePointPolicy from './RestorePointPolicy.svelte';
  import Switch from './Switch.svelte';
  import CreateModeSwitch from './CreateModeSwitch.svelte';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';
  import DirPicker from './DirPicker.svelte';
  import Spinner from './Spinner.svelte';
  import OpenMenu from './OpenMenu.svelte';
  import { names, openBy, deviceTrust, openUrl as nameOrAddress, opensByName, linkUrl } from './names';
  import TrustMark from './TrustMark.svelte';
  import NamesPrompt from './NamesPrompt.svelte';
  import Icon from './Icon.svelte';
  import Banner from './Banner.svelte';
  import { pickActiveBanner, type QueueEntry } from './bannerQueue';
  import { fitMenu } from './fitMenu';
  import { copyText } from './clipboard';
  import ServiceResources from './ServiceResources.svelte';
  import EngineMark from './EngineMark.svelte';
  import JailPackages from './JailPackages.svelte';
  import JailDaemons from './JailDaemons.svelte';
  import LinuxulatorBadge from './LinuxulatorBadge.svelte';
  import { appIcons, iconFor, imageIcons, initial, serviceIcon, tile } from './appIcons';
  import { randomStackName } from './stacks';
  import { toast } from './toast';
  import { directHostStore, openHow, noWebUI } from './appUrl';
  import { busyStep } from './busyStep';
  import { dockZoneLabel, loadSplitDock, resolveDropDock, type PanelDock, type SplitDock } from './panelDock';
  import { changeSentence } from './updateWords';
  import { parseEnv, missingVars, unusedVars, setEnvVar, isSecret, usedVars } from './composeVars';
  import { serviceLinks } from './serviceLinks';
  import VarsPanel from './VarsPanel.svelte';
  import { currentTimezone } from './timezone';
  import {
    BUSY_LABEL,
    currentImage,
    existingGroupsOf,
    isDraftEdited,
    isMultiImage,
    mergeServiceRuntime,
    newStackDraft as makeStackDraft,
    primaryContainer,
    stackImage,
    stackLabel as label,
    statusLabel,
    statusStyle,
    type Attachment,
    type Network,
    type ServiceUpdate,
    type Stack,
    type UpdateInfo,
  } from './stacks';

  export let stack: Stack;
  export let stacks: Stack[] = [];
  export let activeTab: 'compose' | 'makejail' | 'env' | 'net' | 'daemons' | 'packages' | 'history' | 'settings' = 'compose';
  export let originalCompose = '';
  export let originalEnv = '';
  export let originalDirector = '';
  export let originalMakejail = '';
  export let hostOS = '';
  export let engines: { name: string; available: boolean; enabled: boolean }[] = [];
  export let defaultEngine = 'podman';
  export let saving = false;
  export let isDirty = false;
  export let isDraft = false;
  export let drawerOpen = true;
  export let drawerTab: 'output' | 'logs' | 'shell' = 'output';
  export let networks: Network[] = [];
  export let svcNets: Record<string, Attachment[]> = {};
  export let namedVolumes: { name: string; kind?: string }[] = [];
  export let updateInfo: UpdateInfo | null = null;
  export let updateCheckedAt = 0;
  export let checkingUpdate = false;
  export let updatePanel = '';
  export let saveConflict = '';
  export let logs: Record<string, string> = {};
  export let execStatus: Record<string, 'idle' | 'running' | 'watching' | 'error'> = {};
  export let following: Record<string, boolean> = {};
  export let execMessage: Record<string, string> = {};
  export let needsApply: Record<string, boolean> = {};
  export let applyDismissed: Record<string, boolean> = {};
  export let failureDismissed: Record<string, boolean> = {};

  export let onSave: (
    overrideName?: string,
    overrideDisplayName?: string,
    pendingIcon?: PendingIconSelection | null,
    startAfterCreate?: boolean,
  ) => unknown = () => {};
  export let onSaveAndApply: () => unknown = () => {};
  export let onRevert: () => void = () => {};
  export let onReloadStack: (name: string) => void = () => {};
  export let onSelectStack: (stack: Stack | null, initialTab?: typeof activeTab) => Promise<void> | void = () => {};
  export let onLoadStacks: () => Promise<void> | void = () => {};
  export let onLoadVolumes: (stackId?: string) => Promise<void> | void = () => {};
  export let onCheckForUpdate: (name: string) => Promise<void> | void = () => {};
  export let onUp: (name: string) => Promise<void> | void = () => {};
  export let onDown: (name: string) => Promise<void> | void = () => {};
  export let onRestart: (name: string) => Promise<void> | void = () => {};
  export let onUpdate: (name: string, services?: string[]) => Promise<void> | void = () => {};
  export let onRollback: (name: string, service: string) => Promise<void> | void = () => {};
  export let onUnpin: (name: string, service: string) => Promise<void> | void = () => {};
  // The banner of an automatic update that failed and was rolled back.
  async function answerAutoRollback(answer: 'retry' | 'keep') {
    const name = stack.name;
    const r = await fetch(`/api/stacks/${encodeURIComponent(name)}/auto-rollback`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ answer }),
    }).catch(() => null);
    if (!r?.ok) toast(`${answer === 'retry' ? 'Try again' : 'Keep'}: ${(await r?.text())?.trim() || 'failed'}`, { kind: 'error' });
    await onSelectStack({ name } as Stack);
  }
  export let onUpgradeTo: (name: string, tag: string) => Promise<void> | void = () => {};
  export let onUpdatePicked: (name: string, svcs: ServiceUpdate[]) => Promise<void> | void = () => {};
  export let onApplyVersion: (
    change: { name: string; image: string; suggest?: string; service?: string },
    tag: string,
    pin: boolean,
  ) => Promise<void> | void = () => {};
  export let onDeleteStack: (name: string, withData?: boolean) => Promise<void> | void = () => {};
  export let onRenameStack: (id: string, newName: string) => Promise<void> | void = () => {};
  export let onSetStackGroup: (name: string, group: string) => Promise<void> | void = () => {};
  export let onDismissFailure: (name: string) => Promise<void> | void = () => {};
  export let onSwitchToJail: () => void = () => {};
  export let onCancelDraft: () => void = () => {};

  let drawer: BottomDrawer | null = null;
  export function stopLogs() {
    drawer?.stopLogs();
  }
  export function resetLogs() {
    drawer?.resetLogs();
  }
  export function followLogsIfActive(name: string) {
    drawer?.followLogsIfActive(name);
  }

  // Switch a draft's runtime: swap in that engine's starter files. The two
  // engines' files are different formats (compose vs director + Makejail), so
  // nothing carries over -- which was silent, and took every edit with it. An
  // edited draft asks first; an untouched one just switches.
  let engineSwitch = ''; // the engine a confirm is pending for
  let draftName = '';
  let draftSeedFor = '';
  let draftStartAfterCreate = true;
  let pendingDraftIcon: PendingIconSelection | null = null;
  let pendingDraftIconBroken = false;
  $: if (isDraft && stack?.name && stack.name !== draftSeedFor) {
    draftSeedFor = stack.name;
    draftName = stack.displayName || stack.name;
    draftStartAfterCreate = true;
    pendingDraftIcon = null;
    pendingDraftIconBroken = false;
  } else if (!isDraft && draftSeedFor) {
    draftSeedFor = '';
    draftStartAfterCreate = true;
    pendingDraftIcon = null;
    pendingDraftIconBroken = false;
  }
  $: if (pendingDraftIcon) pendingDraftIconBroken = false;
  $: cleanDraftName = draftName
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, '-')
    .replace(/^[-_]+|[-_]+$/g, '');
  $: draftNameValid = !!cleanDraftName && cleanDraftName !== 'reorder' && cleanDraftName !== 'new';
  $: draftNameTaken = !!cleanDraftName && stacks.some((s) => s.name === cleanDraftName);
  $: enabledEngines = engines.filter((e) => e.available && e.enabled);
  function saveCurrent() {
    if (isDraft) {
      if (!draftNameValid || draftNameTaken || saving) return;
      onSave(cleanDraftName, draftName.trim(), pendingDraftIcon, draftStartAfterCreate);
      return;
    }
    onSave();
  }
  function draftEdited(): boolean {
    return isDraftEdited(stack, defaultEngine, hostOS, currentTimezone() || 'UTC');
  }
  function setDraftEngine(engine: string, confirmed = false) {
    if (!stack || !isDraft || engine === (stack.engine ?? defaultEngine)) return;
    if (!confirmed && draftEdited()) {
      engineSwitch = engine;
      return;
    }
    engineSwitch = '';
    lastFile = 'compose';
    const next = makeStackDraft(engine, hostOS, stack.name, currentTimezone() || 'UTC');
    stack = next;
    activeTab = 'compose';
    onSelectStack(next, 'compose');
  }
  $: if (!isDraft) engineSwitch = '';
  const draftFiles = (engine: string) => (engine === 'appjail' ? 'a director file and a Makejail' : 'a compose.yaml');

  let actionsMenuOpen = false; // stack header overflow menu
  let editingName = false; // inline click-to-rename on the stack title
  let nameEdit = '';
  $: nameEditValid = /^[\p{L}\p{N}][\p{L}\p{N} ._-]{0,63}$/u.test(nameEdit);

  // Commit the inline rename: updates the stack's display label. Identity (id,
  // URL, containers) is unchanged, so it's instant -- no navigation, no restart.
  function commitRename() {
    editingName = false;
    const id = stack?.name;
    const next = nameEdit.trim();
    if (!id || !next || next === label(stack) || !nameEditValid) return;
    if (isDraft) {
      // Nothing on the server yet: keep the label on the draft; Create sends it.
      stack = { ...stack, displayName: next };
      return;
    }
    onRenameStack(id, next);
  }

  // Change-version modal: {name, image} of the stack being retagged, or null.
  // service set: that service alone (the Services tab); unset: the whole
  // single-image stack (the ⋮ menu).
  let changeVersion: { name: string; image: string; suggest?: string; service?: string } | null = null;
  let gpuBusy = false;
  async function toggleStackGPU(enabled: boolean) {
    if (!stack?.gpu || gpuBusy) return;
    gpuBusy = true;
    try {
      const r = await fetchWithStepUp(
        `/api/stacks/${encodeURIComponent(stack.name)}/gpu`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ enabled }),
        },
        'Confirm your password to enable host GPU access.',
      );
      if (!r.ok) {
        const msg = (await r.text()).trim();
        if (!isStepUpCancelled(r.status, msg)) {
          toast(msg || `HTTP ${r.status}`, { kind: 'error' });
        }
        await onSelectStack({ name: stack.name } as Stack);
        return;
      }
      applyDismissed[stack.name] = false;
      toast(
        enabled
          ? canStop
            ? 'Host GPU enabled. Click Apply Changes to restart with it.'
            : 'Host GPU enabled for the next start.'
          : canStop
            ? 'Host GPU disabled. Click Apply Changes to restart on CPU.'
            : 'Host GPU disabled for the next start.',
        { kind: 'success' },
      );
      await onSelectStack({ name: stack.name } as Stack);
    } finally {
      gpuBusy = false;
    }
  }

  let iconPickerOpen = false;
  let resettingIcon = false;
  let iconLoadFailed = false;
  let lastIconUrl = '';
  $: stackIconUrl = stack ? iconFor($appIcons, stack) : '';
  $: if (stackIconUrl !== lastIconUrl) {
    lastIconUrl = stackIconUrl;
    iconLoadFailed = false;
  }

  async function handleIconSaved(e: CustomEvent<{ icon: string; iconRev: string }>) {
    iconPickerOpen = false;
    if (!stack) return;
    stack = {
      ...stack,
      icon: e.detail.icon || undefined,
      iconRev: e.detail.iconRev || undefined,
    };
    await onLoadStacks();
  }

  async function resetStackIcon() {
    if (!stack || resettingIcon) return;
    resettingIcon = true;
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(stack.name)}/icon`, { method: 'DELETE' });
      if (!r.ok) {
        const msg = (await r.text()).trim();
        throw new Error(msg || `HTTP ${r.status}`);
      }
      const d = await r.json();
      stack = {
        ...stack,
        icon: d.icon || undefined,
        iconRev: d.iconRev || undefined,
      };
      await onLoadStacks();
    } catch (e: any) {
      toast(e?.message || 'Could not reset icon', { kind: 'error' });
    } finally {
      resettingIcon = false;
    }
  }

  $: visibleNotices = activeNotices(stack?.state?.failure_notices);
  let selectedNoticeId: string | null = null;
  let lastNoticeStack = '';
  $: if (stack?.name !== lastNoticeStack) {
    lastNoticeStack = stack?.name || '';
    selectedNoticeId = null;
    iconPickerOpen = false;
  }

  $: showSaveConflict = !!stack && saveConflict === stack.name;
  $: showUnsavedBanner = !!stack && (isDirty || saving) && !isDraft && !inFiles;
  $: showNeedsApply =
    !!stack &&
    (needsApply[stack.name] || pendingApply) &&
    !applyDismissed[stack.name] &&
    execStatus[stack.name] !== 'running';
  $: showAutoRollback = !!stack?.state?.auto_rollback && !busyNow;
  $: showLastFailure =
    !!stack?.state?.last_failure &&
    !stack?.state?.auto_rollback &&
    !visibleNotices.some(
      (n) =>
        n.kind === 'auto-update' ||
        n.kind === 'auto-update-no-snapshot' ||
        (n.kind === 'health-recovery' && stack?.state?.last_failure?.action === 'health'),
    ) &&
    !toldByNotice(stack.state.last_failure, stack.state?.failure_notices) &&
    !failureDismissed[stack.name] &&
    !busyNow;

  function noticeQueueTitle(kind: NoticeKind): string {
    if (kind === 'daily-restore-point') return 'Daily restore point failed';
    if (kind === 'auto-update-no-snapshot') return 'Automatic update skipped';
    if (kind === 'health-recovery') return 'Health check failed';
    return 'Automatic update failed';
  }

  type StackLogin = {
    user?: string;
    password?: string;
    default?: boolean;
    note?: string;
    dismissed?: boolean;
  };
  let stackLogin: StackLogin | null = null;
  let stackLoginBusy = false;
  let stackLoginPasswordShown = false;
  let bannerPasswordShown = false;
  let copiedLoginUser = false;
  let copiedLoginPassword = false;
  let copiedLoginUserTimer: ReturnType<typeof setTimeout> | undefined;
  let copiedLoginPasswordTimer: ReturnType<typeof setTimeout> | undefined;
  let lastLoginStack = '';
  let lastLoginKey = '';
  let loginLoadSeq = 0;

  async function loadStackLogin(name: string, clearFirst: boolean) {
    const seq = ++loginLoadSeq;
    if (clearFirst) {
      stackLogin = null;
      stackLoginPasswordShown = false;
      bannerPasswordShown = false;
      copiedLoginUser = false;
      copiedLoginPassword = false;
      clearTimeout(copiedLoginUserTimer);
      clearTimeout(copiedLoginPasswordTimer);
    }
    if (!name || isDraft) return;
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(name)}/login`);
      if (seq !== loginLoadSeq || name !== stack?.name) return;
      if (r.status === 200) {
        stackLogin = await r.json();
      } else if (r.status === 204) {
        stackLogin = null;
      }
    } catch {
      // no login card is the honest fallback
    }
  }

  $: loginStackName = isDraft ? '' : stack?.name || '';
  $: loginLoadKey = loginStackName ? `${loginStackName}\n${stack?.env || ''}` : '';
  $: if (loginLoadKey !== lastLoginKey) {
    const switched = loginStackName !== lastLoginStack;
    lastLoginStack = loginStackName;
    lastLoginKey = loginLoadKey;
    void loadStackLogin(loginStackName, switched);
  }

  async function setStackLoginDismissed(dismissed: boolean, targetName?: string) {
    const name = targetName || (isDraft ? '' : stack?.name || '');
    if (!name || stackLoginBusy) return;
    stackLoginBusy = true;
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(name)}/login`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ dismissed }),
      });
      if (!r.ok) {
        const msg = (await r.text()).trim();
        throw new Error(msg || `HTTP ${r.status}`);
      }
      if (r.status === 200 && name === stack?.name) {
        stackLogin = await r.json();
      }
    } catch (e: any) {
      toast(e?.message || 'Could not update sign-in banner', { kind: 'error' });
      throw e;
    } finally {
      stackLoginBusy = false;
    }
  }

  async function dismissLoginBanner() {
    const target = stack?.name;
    if (!target) return;
    try {
      await setStackLoginDismissed(true, target);
      bannerPasswordShown = false;
      toast('Sign-in banner dismissed · Still in Settings', {
        actionLabel: 'Undo',
        timeout: 10000,
        onAction: () => {
          void setStackLoginDismissed(false, target).catch(() => {});
        },
      });
    } catch {}
  }

  $: showLoginBanner = Boolean(
    !isDraft &&
      !busyNow &&
      statusLabel(stack?.status) === 'running' &&
      stackLogin &&
      !stackLogin.dismissed,
  );

  $: showGPUHint = Boolean(!isDraft && !busyNow && stack?.gpu?.enabled && stack.gpu.hint && stack.gpu.hintPending);
  $: gpuRenderDevice = (stack?.gpu?.devices || []).find((d) => d.includes('renderD')) || stack?.gpu?.devices?.[0] || '';
  let copiedGPUDevice = false;

  $: stackNoticeQueue = [
    ...(showSaveConflict
      ? [{ id: 'save-conflict', title: 'Not saved: compose changed on server', tone: 'danger' as const }]
      : []),
    ...(showUnsavedBanner
      ? [{ id: 'unsaved-edits', title: 'Unsaved changes', tone: 'warning' as const }]
      : []),
    ...(showNeedsApply
      ? [
          {
            id: 'needs-apply',
            title:
              execStatus[stack?.name || ''] === 'error'
                ? "Couldn't apply saved changes"
                : 'Saved changes are not applied yet',
            tone: (execStatus[stack?.name || ''] === 'error' ? 'danger' : 'warning') as 'danger' | 'warning',
          },
        ]
      : []),
    ...(showAutoRollback
      ? [
          {
            id: 'auto-rollback',
            title: `Automatic update${stack?.state?.auto_rollback?.to ? ` to ${stack.state.auto_rollback.to}` : ''} failed`,
            tone: (stack?.state?.auto_rollback?.back ? 'warning' : 'danger') as 'warning' | 'danger',
          },
        ]
      : []),
    ...visibleNotices.map((n) => ({
      id: `notice:${n.kind}`,
      title: noticeQueueTitle(n.kind),
      tone: 'danger' as const,
      subtitle: n.message || '',
    })),
    ...(showLastFailure && stack?.state?.last_failure
      ? [
          {
            id: 'last-failure',
            title: failedLabel(stack.state.last_failure.action),
            tone: 'danger' as const,
            subtitle: stack.state.last_failure.message || '',
          },
        ]
      : []),
    ...(showLoginBanner && stackLogin
      ? [
          {
            id: 'first-time-sign-in',
            title: stackLogin.default ? 'Default sign-in' : 'First-time sign-in',
            tone: (stackLogin.default ? 'warning' : 'info') as 'warning' | 'info',
            subtitle: stackLogin.default
              ? "The app's default login, the same everywhere it is installed: change it in the app."
              : stackLogin.note || 'Still available in Settings after dismissing.',
          },
        ]
      : []),
    ...(showGPUHint && stack?.gpu?.hint
      ? [
          {
            id: 'gpu-setup-hint',
            title: 'Finish GPU setup',
            tone: 'info' as const,
            subtitle: stack.gpu.hint,
          },
        ]
      : []),
  ] as QueueEntry[];

  $: activeStackNotice = pickActiveBanner(stackNoticeQueue, selectedNoticeId);
  $: if (selectedNoticeId && !stackNoticeQueue.some((q) => q.id === selectedNoticeId)) {
    selectedNoticeId = null;
  }
  let dismissingNotice = '';
  async function dismissNotice(kind: NoticeKind) {
    if (!stack || dismissingNotice) return;
    dismissingNotice = kind;
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(stack.name)}/notices/dismiss`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ kind }),
      });
      if (!r.ok) {
        toast((await r.text()).trim() || `Could not dismiss notice (${r.status})`, { kind: 'error' });
        return;
      }
      if (stack.state?.failure_notices) {
        stack = {
          ...stack,
          state: {
            ...stack.state,
            failure_notices: stack.state.failure_notices.map((n) => (n.kind === kind ? { ...n, dismissed: true } : n)),
          },
        };
      }
      await onLoadStacks();
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Could not dismiss notice', { kind: 'error' });
    } finally {
      dismissingNotice = '';
    }
  }

  let dismissingHint = '';
  async function dismissHint(id: string) {
    if (!stack || dismissingHint) return;
    dismissingHint = id;
    try {
      const r = await fetch(`/api/stacks/${encodeURIComponent(stack.name)}/hints/dismiss`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id }),
      });
      if (!r.ok) {
        toast((await r.text()).trim() || `Could not dismiss hint (${r.status})`, { kind: 'error' });
        return;
      }
      if (id === 'gpu' && stack.gpu) {
        stack = { ...stack, gpu: { ...stack.gpu, hintPending: false } };
      }
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Could not dismiss hint', { kind: 'error' });
    } finally {
      dismissingHint = '';
    }
  }

  // Multi-image stacks (e.g. app+db+redis) have no single version to change --
  // the Change Version modal would retag every service. Hidden for those.
  $: multiImage = isMultiImage(stack?.compose);
  // A director-backed appjail stack: its runtime spec is appjail-director.yml,
  // not compose.yaml (kept only for status/log service discovery). The primary
  // tab edits the director spec; director reconciles changes on the next up.
  $: isDirector = !!stack?.director;
  // The page opens on the list's copy of the stack, whose .env has its
  // secrets blanked. Nothing is editable until the stack's own files arrive:
  // an edit made on the copy would be lost when they do, or save the blanks.
  $: filesLoading = !!stack?.listOnly;
  const LOADING_MSG = "This stack's files are still loading. Try again in a moment.";
  function refuseWhileLoading(): boolean {
    if (filesLoading) toast(LOADING_MSG, { kind: 'error' });
    return filesLoading;
  }
  $: existingGroups = existingGroupsOf(stacks);

  // Derive a clickable URL for a webapp stack: its own IP when it has one,
  // else the host you're browsing fjord on, plus its primary published web
  // port. Empty when the stack publishes nothing web-ish.
  $: openUrl = nameOrAddress(stack, $names, $openBy, $deviceTrust, $directHostStore);
  // Beside Open, for an app on its own address: why the port is the app's and
  // not the compose's web_port. Not when Open goes by name.
  $: openHowNote = openByName ? '' : openHow(stack);
  $: openByName = opensByName(stack, $names, $openBy);
  // A stack of several apps opens each at its own address: Open is the main
  // one, the menu beside it the rest.
  // Each by its name when it has one and this browser opens by name.
  $: links = stack
    ? serviceLinks(stack.compose ?? '', parseEnv(stack.env ?? ''), stack.services ?? [], $directHostStore || location.hostname).map(
        (l) => ({ ...l, url: linkUrl($names, `${stack.name}/${l.service}`, l.url, $openBy, $deviceTrust) }),
      )
    : [];
  let linksOpen = false;
  // The app's other web pages, listed at the top of Open's menu.
  $: otherLinks =
    links.length > 1
      ? links.filter((l, i) => (links.some((x) => x.url === openUrl) ? l.url !== openUrl : i > 0)).map((l) => ({ ...l, icon: linkIcon(l.service) }))
      : [];
  $: linkIcon = (service: string) =>
    serviceIcon($imageIcons, (stack?.services ?? []).find((s: any) => s.name === service)?.image);

  // The .env as the editors resolve ${VAR} against it, and what the compose
  // (or director file) uses that it never sets -- shown on the .env tab.
  // A director file's ${PWD} is the stack's folder: fjord sets it on every run.
  let stackVars: Record<string, string> = {};
  $: stackVars = {
    ...parseEnv(stack?.env ?? ''),
    ...(stack?.director ? { PWD: stack.dir } : {}),
  };
  $: unsetVars = missingVars((stack?.director || stack?.compose) ?? '', stackVars);
  // .env lines nothing the engine runs uses: WEB_PORT once a stack has its
  // own address, where no port is published. Edited, they changed nothing.
  $: unusedEnv = unusedVars((stack?.director || stack?.compose) ?? '', parseEnv(stack?.env ?? ''));
  // Variables on the compose tab. Each ${VAR} carries its value in the
  // editor (Values), and clicking one sets it in a small box right there.
  // The Variables panel lists them all, missing first; with it open, a
  // click jumps to the field instead. Both toggles are remembered.
  const remembered = (key: string, dflt: boolean) => {
    try {
      const v = localStorage.getItem(key);
      return v === null ? dflt : v === 'on';
    } catch {
      return dflt;
    }
  };
  const remember = (key: string, on: boolean) => {
    try {
      localStorage.setItem(key, on ? 'on' : 'off');
    } catch {}
  };
  let varLabels = remembered('fjord.varLabels', true);
  let varsPanelOpen = remembered('fjord.varsPanel', false);
  $: remember('fjord.varLabels', varLabels);
  $: remember('fjord.varsPanel', varsPanelOpen);
  let varsFocus = '';
  let varPop: { name: string; x: number; y: number; value: string } | null = null;
  $: varsFile = (isDirector ? stack?.director : stack?.compose) ?? '';
  $: fileVars = usedVars(varsFile, stackVars);
  $: fileMissing = fileVars.filter((v) => v.state === 'unset').length;
  function setStackVar(name: string, value: string) {
    if (refuseWhileLoading()) return;
    if (stack) stack.env = setEnvVar(stack.env ?? '', name, value);
  }
  function varClicked(name: string, rect: DOMRect) {
    if (varsPanelOpen) varsFocus = name;
    else varPop = { name, x: rect.left, y: rect.bottom + 4, value: stackVars[name] ?? '' };
  }
  // .env values the compose never names reach no container: hand them to
  // the app's (first) service, an edit held until Save.
  async function passUnusedEnv() {
    if (!stack || refuseWhileLoading()) return;
    try {
      const res = await fetch('/api/compose/pass-env', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ compose: stack.compose ?? '', env: stack.env ?? '', names: unusedEnv }),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      adopt(await res.json());
    } catch (e: any) {
      toast(e.message || 'Could not change the compose', { kind: 'error' });
    }
  }
  function addUnsetVars() {
    if (!stack || refuseWhileLoading()) return;
    const env = (stack.env ?? '').replace(/\s*$/, '');
    stack.env = (env ? env + '\n' : '') + unsetVars.map((n) => `${n}=`).join('\n') + '\n';
  }
  // Attached to a network but holding no address: the reason the Open button
  // is missing, taken from whichever container reported it.
  $: noAddress =
    stack && (stack as any).ownAddress && !openUrl && !noWebUI(stack)
      ? (stack.status?.containers || []).find((c: any) => c.detail?.includes('no address'))?.detail ||
        `no address on ${(stack as any).network} yet`
      : '';

  // Inline confirmation for destructive stack actions (Stop / Delete): a
  // banner under the stack header, not a modal, so the rest of the app stays
  // usable and the question stays visible. Cleared when the selection changes.
  let pendingAction: { kind: 'stop' | 'delete' | 'recreate' | 'pkg-upgrade'; stack: string } | null = null;
  let pendingConfirmBtn: HTMLButtonElement | null = null;
  // What a delete removes and leaves, from the daemon (delete-preview): its
  // containers and stack files always; its own app-data folders only when
  // ticked; anything else it uses is listed as untouched.
  type DeletePlan = {
    containers?: string[];
    stackDir: string;
    appData: { path: string; dataset?: string; bytes: number; more?: boolean }[];
    keeps: { path: string; why: string }[];
  };
  let deletePlan: DeletePlan | 'loading' | 'error' | null = null;
  let deleteData = false;
  $: if (pendingAction?.kind === 'delete' && deletePlan === null) loadDeletePlan(pendingAction.stack);
  $: if (pendingAction?.kind !== 'delete') {
    deletePlan = null;
    deleteData = false;
  }
  async function loadDeletePlan(name: string) {
    deletePlan = 'loading';
    try {
      const r = await fetch(`/api/stacks/${name}/delete-preview`);
      deletePlan = r.ok ? await r.json() : 'error';
    } catch {
      deletePlan = 'error';
    }
  }
  const fmtBytes = (n: number) =>
    n < 1024 ? `${n} B` : n < 1024 ** 2 ? `${(n / 1024).toFixed(0)} KB` : n < 1024 ** 3 ? `${(n / 1024 ** 2).toFixed(1)} MB` : `${(n / 1024 ** 3).toFixed(1)} GB`;
  $: if (pendingAction && stack?.name !== pendingAction.stack) pendingAction = null;
  // Focus the confirm button so Enter confirms and Escape cancels from the keyboard.
  $: if (pendingAction) tick().then(() => pendingConfirmBtn?.focus());
  function confirmPending() {
    const a = pendingAction;
    pendingAction = null;
    if (!a) return;
    if (a.kind === 'stop') onDown(a.stack);
    else if (a.kind === 'recreate' || a.kind === 'pkg-upgrade') onUpdate(a.stack);
    else onDeleteStack(a.stack, deleteData);
  }

  // Which built-ins this engine cannot give a service, as the daemon says.
  // The rows are where a mode is chosen now, so this goes to them.
  $: baseUnsupportedModes = ((stack as any)?.unsupportedModes ?? []) as string[];
  $: unsupportedModes =
    stack?.state?.persistent_jail && (stack.state?.engine || stack.engine || defaultEngine) === 'appjail'
      ? Array.from(new Set(['host', 'none', ...baseUnsupportedModes]))
      : baseUnsupportedModes;

  // The Update panel. Update used to act on click -- pull everything and
  // recreate every container whether or not anything had changed, with no
  // word about which part of the stack was behind. Now the button opens this
  // list first, and acting on it is a second, deliberate click.
  $: if (updatePanel && stack?.name !== updatePanel) updatePanel = '';
  // Older than this and the panel asks again before offering to act on it.
  const UPDATE_FRESH_MS = 2 * 60 * 1000;
  function openUpdatePanel(name: string) {
    updatePanel = name;
    unpicked = {};
    if (!updateInfo || Date.now() - updateCheckedAt > UPDATE_FRESH_MS) onCheckForUpdate(name);
  }
  $: updatable = (updateInfo?.services ?? []).filter((s) => s.state === 'available');
  // What the panel can take one service at a time: a new build, or -- where
  // a service can be retagged on its own (pinServices) -- a new version. All
  // ticked by default; the ones unticked are remembered, so a re-check keeps
  // the choice.
  $: offered = updateInfo?.perService
    ? (updateInfo.services ?? []).filter(
        (s) => s.state === 'available' || (s.state === 'upgrade' && !!s.newTag && !!updateInfo?.pinServices),
      )
    : [];
  let unpicked: Record<string, boolean> = {};
  $: picked = offered.filter((s) => !unpicked[s.service]);
  $: svcPinned = Object.fromEntries(
    (updateInfo?.services ?? []).filter((s) => s.state === 'pinned').map((s) => [s.service, true]),
  ) as Record<string, boolean>;
  // Service -> its pending update (new image or new version), for the rows.
  $: svcUpdates = Object.fromEntries(
    (updateInfo?.services ?? []).filter((s) => s.state === 'available' || s.state === 'upgrade').map((s) => [s.service, s]),
  ) as Record<string, ServiceUpdate>;
  // Update applies a moved tag. A new VERSION needs the compose to name a
  // different tag -- Change Version -- and nothing is gained by recreating.
  $: updateButtonReason =
    updateInfo?.state === 'current'
      ? 'Up to date: nothing to pull'
      : updateInfo?.state === 'pinned'
        ? 'Pinned to an exact image: nothing to pull'
        : updateInfo?.state === 'upgrade' && multiImage && !updateInfo.pinServices
          ? `A newer version is published (v${updateInfo.toVersion}); set it in the compose editor`
          : '';
  // A single-image stack behind by a VERSION: Update takes it there. It used
  // to be refused ("use Change Version"), so a downgraded stack showed an
  // update next to a greyed-out Update button. Multi-image stacks cannot be
  // retagged in one go (set-tag refuses them), so there it stays a note.
  $: versionStep =
    updateInfo?.state === 'upgrade' && !multiImage && !updateInfo.pinServices && updateInfo.newTag
      ? { tag: updateInfo.newTag, from: updateInfo.fromVersion, to: updateInfo.toVersion }
      : null;
  const shortDigest = (d?: string) => (d ?? '').replace('sha256:', '').slice(0, 12);

  // What each pending update changes, from what the two images say about
  // themselves in the registry (SBOM, else version labels). Fetched when the
  // panel shows a service as behind; keyed by stack:service:target so a new
  // check result asks again.
  type Changes = {
    class?: string; // rebuild | patch | minor | major | unknown
    versionFrom?: string;
    versionTo?: string;
    createdFrom?: string;
    createdTo?: string;
    packages: boolean;
    changed?: { name: string; from: string; to: string }[];
    added?: { name: string; version: string }[];
    removed?: { name: string; version: string }[];
  };
  let changes: Record<string, Changes | 'loading' | 'none'> = {};
  let changesOpen: Record<string, boolean> = {};
  const changesKey = (stackName: string, s: ServiceUpdate) => `${stackName}:${s.service}:${s.latest ?? s.newTag ?? ''}`;
  $: if (updatePanel && updateInfo && !checkingUpdate) {
    for (const s of updateInfo.services ?? []) {
      if (s.state !== 'available' && s.state !== 'upgrade') continue;
      const k = changesKey(updatePanel, s);
      if (changes[k]) continue;
      changes[k] = 'loading';
      fetch(`/api/stacks/${updatePanel}/changes?service=${encodeURIComponent(s.service)}`)
        .then((r) => (r.ok ? r.json() : 'none'))
        .catch(() => 'none')
        .then((d) => (changes = { ...changes, [k]: d }));
    }
  }

  // ---- Resources → Storage: mounts table over the compose (source of truth) ----
  // The backend (/api/compose/mounts) is stateless: it parses / transforms the
  // editor's in-memory compose text and hands it back, so adds/removes just edit
  // stack.compose (marking it dirty) and Save persists + recreates.
  // The add form lives on the service row and owns its own fields. What stays
  // here is the host path the DirPicker fills in (it is a page-level modal) and
  // which service's form is open.
  let addSource = '';
  let addingTo = '';
  let pickingMount = false; // host-path DirPicker open
  let lastStackName = '';
  $: if (stack?.name && stack.name !== lastStackName) {
    lastStackName = stack.name;
    addSource = '';
    addingTo = '';
    pickingMount = false;
    varPop = null;
    changeVersion = null;
  }
  // Folder sets (Settings) for "Add folder set…": N folders become N binds under
  // the container path. Placeholders resolve against THIS stack's folder name and
  // the default App data location (an installed stack has no recorded pick).
  let folderSets: { id: string; name: string; folders: string[] }[] = [];
  let appDataDefault = '';
  const slugOfName = (name: string) =>
    name.trim().toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
  function expandSetPath(p: string): string {
    const slug = stack?.name || 'app'; // its folder is named by its id
    return p.replace(/\{\{\s*stack\s*\}\}/g, slug).replace(/\{\{\s*(appdata|base)\s*\}\}/g, appDataDefault || '/containers');
  }
  async function loadFolderSets() {
    try {
      const [sr, fr] = await Promise.all([fetch('/api/folder-sets'), fetch('/api/settings/storage')]);
      if (sr.ok) folderSets = (await sr.json()).sets || [];
      if (fr.ok) appDataDefault = (await fr.json()).base || '';
    } catch {
      folderSets = [];
    }
  }
  onMount(loadFolderSets);
  async function addFolderSet(service: string, setId: string, at: string, readOnly: boolean, options: string[] = []) {
    const set = folderSets.find((s) => s.id === setId);
    if (!stack || !set) return;
    // No container path typed: mount the set at /<set-name> ("Movies" ->
    // /movies), which is what the set is for; type a path first to override.
    let dest = at.trim().replace(/\/+$/, '');
    if (!dest) {
      dest = '/' + (slugOfName(set.name) || set.id);
      toast(`Mounting "${set.name}" at ${dest} (type a container path first to choose another)`, { kind: 'info' });
    }
    const folders = set.folders.map(expandSetPath).filter(Boolean);
    // Sub-folder names: basename, else parent-basename, else a numeric suffix,
    // so two folders ending in "alice" can't claim the same destination.
    const safe = (x: string) => x.toLowerCase().replace(/[^a-z0-9._-]+/g, '-');
    const used = new Set<string>();
    const subs = folders.map((f) => {
      const parts = f.replace(/^[a-z]+:\/\//i, '').replace(/\/+$/, '').split('/').filter(Boolean);
      const base = safe(parts[parts.length - 1] || 'folder');
      const cands = [base, parts.length > 1 ? `${safe(parts[parts.length - 2])}-${base}` : ''].filter(Boolean);
      let pick = cands.find((c) => !used.has(c));
      for (let n = 2; !pick; n++) if (!used.has(`${base}-${n}`)) pick = `${base}-${n}`;
      used.add(pick);
      return pick;
    });
    try {
      for (const [idx, f] of folders.entries()) {
        // One folder mounts at the path; several become sub-folders of it.
        const at = folders.length === 1 ? dest : `${dest}/${subs[idx]}`;
        let kind = 'bind';
        let source = f;
        if (remoteKind(f)) {
          // Remote folder: resolve (and create on first use) its named volume.
          source = await ensureRemoteVolume(f, { stack: stack.name });
          kind = 'volume';
        }
        adopt(await mountsAPI({ op: 'add', kind, service, source, dest: at, readOnly, options }));
      }
      addSource = '';
      addingTo = '';
    } catch (e: any) {
      toast(e.message || 'Add failed', { kind: 'error' });
    }
  }
  // appjail binds host paths via fstab and has no podman named volumes.
  $: canUseVolumes = !stack?.state?.engine || stack.state.engine === 'podman';

  async function mountsAPI(body: Record<string, unknown>) {
    if (filesLoading) throw new Error(LOADING_MSG);
    const res = await fetch('/api/compose/mounts', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      // A director stack's mounts live in its director file, not the compose
      // appjail never reads: that file is what gets edited and handed back.
      body: JSON.stringify({
        compose: stack?.compose ?? '',
        env: stack?.env ?? '',
        ...(isDirector ? { director: stack?.director ?? '', name: stack?.name ?? '' } : {}),
        ...body,
      }),
    });
    if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
    return res.json();
  }
  async function addMount(d: { service: string; kind: string; source: string; dest: string; readOnly: boolean; options?: string[] }) {
    if (!stack || !d.source.trim() || !d.dest.trim()) return;
    try {
      adopt(await mountsAPI({ op: 'add', ...d }));
      addSource = '';
      addingTo = '';
    } catch (e: any) {
      toast(e.message || 'Add failed', { kind: 'error' });
    }
  }
  // A mount's options changed (or "Add :z" on an SELinux warning): an edit
  // like adding one, held until Save.
  async function setMountOptions(d: { service: string; dest: string; options: string[] }) {
    if (!stack) return;
    try {
      adopt(await mountsAPI({ op: 'options', ...d }));
    } catch (e: any) {
      toast(e.message || 'Could not set the options', { kind: 'error' });
    }
  }
  // NFS/SMB from the Resources tab: same row format + credential store as the
  // folder-set editor (remote.ts), then mounted as its named volume.
  async function addRemoteMount(d: { service: string; row: string; dest: string; readOnly: boolean; options?: string[] }) {
    if (!stack) return;
    if (!d.dest) {
      toast('Enter the container path to mount it at', { kind: 'error' });
      return;
    }
    try {
      const source = await ensureRemoteVolume(d.row, { stack: stack.name });
      adopt(await mountsAPI({ op: 'add', kind: 'volume', service: d.service, source, dest: d.dest, readOnly: d.readOnly, options: d.options }));
      addingTo = '';
      onLoadVolumes(stack.name);
    } catch (e: any) {
      toast(e.message || 'Add failed', { kind: 'error' });
    }
  }
  // A mount change is an EDIT, not a save: the daemon transforms the compose
  // text it was sent and hands it back for the editor to hold until Save. It
  // returns the per-service view of that new compose alongside it, because the
  // Storage list under each service is derived on that side.
  //
  // Both are adopted together. Re-reading the stack instead returns what is on
  // disk, which threw the edit away -- adding a bind mount looked like it did
  // nothing at all.
  function adopt(res: { compose?: string; director?: string; services?: unknown[] }) {
    if (!stack) return;
    stack = {
      ...stack,
      ...(res.director !== undefined ? { director: res.director } : { compose: res.compose ?? stack.compose }),
      services: mergeServiceRuntime(stack.services, res.services) ?? stack.services,
    };
  }

  // Removing a mount rewrites the compose straight away -- no Save, no revert --
  // so it asks first (in the row itself). The data is untouched, but putting
  // the source path back is the user's problem.
  async function removeMount(d: { service: string; dest: string }) {
    if (!stack) return;
    try {
      adopt(await mountsAPI({ op: 'remove', service: d.service, dest: d.dest }));
    } catch (e: any) {
      toast(e.message || 'Remove failed', { kind: 'error' });
    }
  }

  function revert() {
    addSource = '';
    addingTo = '';
    onRevert();
  }

  $: if (saveConflict && stack?.name !== saveConflict) saveConflict = '';

  $: busyNow = !!stack && (execStatus[stack.name] === 'running' || !!stack.busy);
  // What the Output pane's badge shows: running while this page streams an action or follows another page's.
  $: termStatus = (
    !stack
      ? 'idle'
      : ['running', 'watching'].includes(execStatus[stack.name]) || following[stack.name]
        ? 'running'
        : execStatus[stack.name] === 'error'
          ? 'error'
          : 'idle'
  ) as 'idle' | 'running' | 'error';
  // Down to the stay-up check: the actions are back, and say what using one does.
  $: watchNote = stack && execStatus[stack.name] === 'watching' ? 'Checking it stays up; any action ends the check' : '';
  // One sentence about the stack, under the actions: what fjord is doing,
  // else what a container reports (named when the stack has several), else
  // the missing address, else the engine's lag. In the header's chip row
  // these stretched it, moved Open about and got cut to "the app keeps crash…".
  $: containerNote = (() => {
    const cs = stack?.status?.containers || [];
    const c = cs.find((x) => x.detail);
    if (!c) return '';
    return cs.length > 1 && (c.service || c.name) ? `${c.service || c.name}: ${c.detail}` : c.detail || '';
  })();
  $: staleText = stack ? staleNote(stack.status, stack.state?.engine || stack.engine) : '';
  $: stackNote = busyReason || watchNote || containerNote || noAddress || staleText;
  // Why the actions are greyed, in words: what fjordd is doing to the stack,
  // or what this page started. Grey alone read as broken.
  // The step itself, when the output names one: the chip up top already
  // says "Installing…", and a pull took minutes with nothing else to go on.
  $: busyStepNow = stack && busyNow ? busyStep(logs[stack.name] || '') : '';
  $: busyReason = !stack
    ? ''
    : busyStepNow
      ? `${busyStepNow}; actions come back when it finishes`
      : stack.busy
        ? `${BUSY_LABEL[stack.busy] ?? 'Busy…'} Actions come back when it finishes`
        : execStatus[stack.name] === 'running'
          ? `${execMessage[stack.name] || 'Working…'} Actions come back when it finishes`
          : '';

  // Why Restart and If unhealthy are disabled on the Settings tab: both
  // rewrite the compose on the server, so they wait for edits and for work.
  // Start while anything is down, Stop while anything is up; a
  // half-up app (or one whose state is not known yet) gets both.
  $: stateNow = statusLabel(stack.status);
  $: canStart = stateNow !== 'running';
  $: canStop =
    stateNow === 'checking' ||
    ['running', 'partial', 'restarting'].includes(stateNow) ||
    (stack.status?.containers ?? []).some((c) => c.state === 'running' || c.state === 'restarting');
  // The raw files sit under Compose (Director on AppJail), as pills; it
  // opens on the last one. Reset makejail when switching to a non-director stack.
  $: isFreeBSD = hostOS === 'freebsd';
  $: isPersistentJail = !!stack.state?.persistent_jail;
  $: inFiles = !isPersistentJail && ['compose', 'env', 'makejail'].includes(activeTab);
  let lastFile: typeof activeTab = 'compose';
  $: if (!isDirector && !filesLoading) {
    if (lastFile === 'makejail') lastFile = 'compose';
    if (activeTab === 'makejail') activeTab = 'compose';
  }
  $: if (isPersistentJail && ['compose', 'env', 'makejail'].includes(activeTab)) {
    activeTab = 'net';
  }
  $: if (!isPersistentJail && ['daemons', 'packages'].includes(activeTab)) {
    activeTab = 'net';
  }
  $: topTabs = (isDraft
    ? [['net', 'Services'], ['files', filesLabel]]
    : isPersistentJail
      ? [['net', 'Resources'], ['daemons', 'Services'], ['packages', 'Packages'], ['history', 'History'], ['settings', 'Settings']]
      : [['net', 'Services'], ['files', filesLabel], ['history', 'History'], ['settings', 'Settings']]) as [string, string][];

  let workspaceEl: HTMLDivElement | null = null;
  let drawerDock: SplitDock = loadSplitDock();
  let drawerMaximized = false;
  let dragPreviewDock: PanelDock | null = null;
  let activeShellCount = 0;

  const SHELL_DOWN_STATES = new Set(['stopped', 'exited', 'created', 'configured', 'dead']);
  $: jailShellContainer = primaryContainer(stack.compose ?? '', stack.status?.containers ?? []);
  $: jailShellUp =
    !!jailShellContainer &&
    !SHELL_DOWN_STATES.has(
      (stack.status?.containers ?? []).find((c) => c.name === jailShellContainer)?.state ?? 'stopped',
    );

  export async function openJailShell() {
    await drawer?.focusShell();
  }

  function updateDragPreview(clientX: number, clientY: number) {
    if (!workspaceEl) return;
    dragPreviewDock = resolveDropDock(workspaceEl.getBoundingClientRect(), clientX, clientY);
  }

  function commitDragDrop(clientX: number, clientY: number) {
    if (!workspaceEl) {
      dragPreviewDock = null;
      return;
    }
    const target = resolveDropDock(workspaceEl.getBoundingClientRect(), clientX, clientY);
    dragPreviewDock = null;
    drawer?.applyDropDock(target);
  }
  // Named for what is in it: compose.yaml and .env, or AppJail's director
  // file and Makejail.
  $: filesLabel = isDirector ? 'Director' : 'Compose';
  $: fileTabs = [
    ['compose', isDirector ? 'appjail-director.yml' : 'compose.yaml', isDirector ? (stack.director ?? '') !== originalDirector : stack.compose !== originalCompose],
    ['env', '.env', stack.env !== originalEnv],
    ...(isDirector ? [['makejail', 'Makejail', (stack.makejail ?? '') !== originalMakejail]] : []),
  ] as [typeof activeTab, string, boolean][];
  // History reads again when the stack goes busy or comes back, starts or
  // stops, or an action on the page ends.
  let historyBump = 0;
  let historyKey = '';
  $: {
    const k = [stack.name, stack.busy ?? '', statusLabel(stack.status), execStatus[stack.name] ?? ''].join('|');
    if (k !== historyKey) {
      historyKey = k;
      historyBump++;
    }
  }
  $: settingsLocked = busyReason || (isDirty ? 'Save or revert your edits first' : '');

  function failedLabel(action: string): string {
    switch (action) {
      case 'install': return 'Install failed';
      case 'up': return 'Start failed';
      case 'update': return 'Update failed';
      case 'restart': return 'Restart failed';
      case 'down': return 'Stop failed';
      case 'health': return 'Health check failed';
      default: return 'Failed';
    }
  }
  function statusWord(s: Stack['status']): string {
    switch (statusLabel(s)) {
      case 'running': return 'Running';
      case 'stopped': return 'Stopped';
      case 'partial': return 'Partial';
      case 'restarting': return 'Restarting';
      case 'checking': return 'Checking';
      default: return statusLabel(s);
    }
  }
  const failedWhen = (at: string) => isoDateTime(at);
  $: hasPendingJailRecreate =
    isPersistentJail &&
    ((stack.state?.pending_services?.length ?? 0) > 0 || !!needsApply[stack.name]);
  $: pendingApply = !!stack && (stack.state?.pending_services?.length ?? 0) > 0 &&
    ['running', 'partial'].includes(statusLabel(stack.status));

  let podmanHasRootfsSnaps = false;
  let checkedPodmanSnapsFor = '';
  $: {
    const isPodmanJail = isPersistentJail && (stack.state?.engine || stack.engine || defaultEngine) === 'podman';
    const key =
      isPodmanJail && (showNeedsApply || showUnsavedBanner || hasPendingJailRecreate || isDirty)
        ? `${stack.name}:${historyBump}`
        : '';
    if (!key) {
      podmanHasRootfsSnaps = false;
      checkedPodmanSnapsFor = '';
    } else if (key !== checkedPodmanSnapsFor) {
      checkedPodmanSnapsFor = key;
      const targetName = stack.name;
      fetch(`/api/stacks/${encodeURIComponent(targetName)}/restore-points`)
        .then((r) => (r.ok ? r.json() : null))
        .then((d) => {
          if (checkedPodmanSnapsFor === key && stack?.name === targetName) {
            podmanHasRootfsSnaps = !!(d?.inPlaceOnly && Array.isArray(d?.snapshots) && d.snapshots.length > 0);
          }
        })
        .catch(() => {});
    }
  }

  let pendingRootfsConfirm: { kind: 'save-and-apply' | 'up'; stack: string } | null = null;
  $: if (pendingRootfsConfirm && stack?.name !== pendingRootfsConfirm.stack) {
    pendingRootfsConfirm = null;
  }

  function requestSaveAndApply() {
    if (podmanHasRootfsSnaps && stack) {
      pendingRootfsConfirm = { kind: 'save-and-apply', stack: stack.name };
      return;
    }
    onSaveAndApply();
  }

  function requestApplyUp() {
    if (podmanHasRootfsSnaps && stack) {
      pendingRootfsConfirm = { kind: 'up', stack: stack.name };
      return;
    }
    onUp(stack.name);
  }

  function requestStartUp() {
    if (podmanHasRootfsSnaps && hasPendingJailRecreate && stack) {
      pendingRootfsConfirm = { kind: 'up', stack: stack.name };
      return;
    }
    onUp(stack.name);
  }

  function confirmRootfsRecreate() {
    const req = pendingRootfsConfirm;
    pendingRootfsConfirm = null;
    if (!req || !stack || stack.name !== req.stack) return;
    if (req.kind === 'save-and-apply') {
      onSaveAndApply();
    } else {
      onUp(req.stack);
    }
  }
</script>

<!-- The app menu beside Open closes on a click anywhere else. -->
<svelte:window
  on:click={(e) => {
    const t = e.target as HTMLElement;
    if (linksOpen && !t?.closest?.('.svc-links')) linksOpen = false;
  }}
/>

<div class="{isDraft ? 'flex-1 min-h-0 w-full overflow-y-auto overflow-x-hidden pb-6' : 'flex flex-col h-full overflow-hidden px-4 py-4 md:p-6'}">
  <div class="{isDraft ? 'px-4 py-4 sm:p-6 max-w-3xl w-full mx-auto' : 'flex flex-col h-full overflow-hidden'}">
  {#if isDraft}
    <div class="flex items-center justify-between gap-4 mb-4 shrink-0">
      <h1 class="text-xl font-bold text-fjord-fg">Create your own</h1>
      <button
        type="button"
        on:click={onCancelDraft}
        class="px-3 py-1.5 rounded-lg text-sm bg-fjord-border hover:bg-fjord-accent hover:text-white text-fjord-fg-secondary"
      >Back</button>
    </div>
    <div class="mb-5 shrink-0">
      <CreateModeSwitch mode="compose" {isFreeBSD} on:change={(e) => e.detail === 'jail' && onSwitchToJail()} />
    </div>
  {/if}
  <!-- Header -->
  {#if !isDraft}
  <header class="flex justify-between items-center mb-4 shrink-0 flex-wrap gap-y-2">
    <div class="flex items-center gap-3 min-w-0 flex-wrap gap-y-1">
      {#if !isDraft}
        <button
          type="button"
          on:click={() => (iconPickerOpen = true)}
          title="Click to change icon"
          aria-label="Change icon"
          class="relative group shrink-0 w-8 h-8 rounded-lg overflow-hidden border border-fjord-border hover:border-fjord-accent focus-visible:border-fjord-accent transition-colors flex items-center justify-center {stackIconUrl && !iconLoadFailed ? 'icon-plate' : ''}"
        >
          {#if stackIconUrl && !iconLoadFailed}
            <img
              src={stackIconUrl}
              alt=""
              draggable="false"
              on:error={() => (iconLoadFailed = true)}
              class="w-6 h-6 object-contain"
            />
          {:else}
            <span
              class="w-full h-full flex items-center justify-center text-sm font-bold text-white"
              style="background:{tile(label(stack))}"
            >{initial(label(stack))}</span>
          {/if}
          <span
            class="absolute inset-0 bg-black/50 opacity-0 group-hover:opacity-100 group-focus-visible:opacity-100 flex items-center justify-center text-white transition-opacity"
            aria-hidden="true"
          >
            <Icon name="pencil" size={12} />
          </span>
        </button>
      {/if}
      {#if editingName}
        <!-- svelte-ignore a11y-autofocus -->
        <input
          autofocus
          bind:value={nameEdit}
          on:keydown={(e) => {
            if (e.key === 'Enter' && nameEditValid) commitRename();
            else if (e.key === 'Escape') editingName = false;
          }}
          on:blur={() => (editingName = false)}
          class="text-2xl font-semibold text-fjord-fg bg-fjord-inset border rounded-md px-2 py-0.5 min-w-0 focus:outline-none {nameEdit && !nameEditValid ? 'border-fjord-danger/60' : 'border-fjord-accent'}"
        />
      {:else}
        <!-- The heading stays a heading; the rename is a button inside it. -->
        <h2 class="shrink-0 max-w-[16rem] text-2xl font-semibold text-fjord-fg truncate">
          <button
            on:click={() => { editingName = true; nameEdit = label(stack); }}
            title="Click to rename (id: {stack.name})"
            class="cursor-text hover:bg-fjord-border/40 focus:outline-none focus:bg-fjord-border/40 rounded px-1 -mx-1 transition-colors"
          >{label(stack)}</button>
        </h2>
      {/if}
      <span
        title={(stack.status?.containers || []).filter((c) => c.detail).map((c) => `${c.name}: ${c.detail}`).join('\n') || ''}
        class="shrink-0 px-2.5 py-0.5 border rounded-full text-[11px] font-semibold {stack.busy
          ? 'bg-fjord-accent/10 text-fjord-accent border-fjord-accent/30'
          : statusStyle(stack.status)}">{stack.busy
          ? BUSY_LABEL[stack.busy] ?? 'Busy…'
          : statusWord(stack.status)}</span
      >
      {#if isPersistentJail}
        <span class="shrink-0 px-2 py-0.5 rounded-full text-[11px] font-medium bg-fjord-accent/15 text-fjord-accent border border-fjord-accent/30">{isFreeBSD ? 'Jail' : 'Container'}</span>
      {/if}
      <!-- Chips only up here. What the engine or a container has to say
           is the status line under the actions (stackNote). -->
      <!-- Only where more than one engine runs: there it tells two kinds of app apart. -->
      {#if stack.state?.engine && engines.filter((e) => e.available && e.enabled).length > 1}
        <span class="shrink-0 flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-fjord-bg border border-fjord-border text-fjord-fg-muted" title="Runtime engine"
          ><EngineMark engine={stack.state.engine} size={12} strokeWidth={2.25} />{stack.state.engine}</span
        >
      {/if}
      {#if stack.linuxCompat}
        <LinuxulatorBadge />
      {/if}
      {#if noAddress}
        <!-- Open stays where it is, greyed: the reason is the status line. -->
        <span
          class="shrink-0 flex items-center gap-1 text-sm font-medium text-fjord-accent opacity-40"
          title="A stack on its own IP publishes nothing on the host, so there is no link to open until the network gives it an address. {noAddress}"
          ><Icon name="external" size={13} /> Open</span
        >
      {/if}
      {#if openUrl}
        <!-- Open is the page's main button, joined with its menu; the address beside it. -->
        <span class="shrink-0 inline-flex items-stretch rounded-lg bg-fjord-accent/15 border border-fjord-accent/30 {statusLabel(stack.status) === 'running' ? '' : 'opacity-40'}">
          <a
            href={openUrl}
            target="_blank"
            rel="noreferrer"
            title="Open {openUrl}"
            class="flex items-center gap-1.5 px-3 py-1.5 {isPersistentJail ? 'rounded-lg' : 'rounded-l-lg'} text-sm font-medium text-fjord-accent hover:bg-fjord-accent/20 {statusLabel(stack.status) === 'running' ? '' : 'pointer-events-none'}"
            ><Icon name="external" size={13} /> Open</a
          >
          {#if !isPersistentJail}
            <OpenMenu
              {stack}
              disabled={statusLabel(stack.status) !== 'running'}
              others={otherLinks}
              triggerClass="h-full flex items-center px-2 rounded-r-lg border-l border-fjord-accent/30 text-sm text-fjord-accent hover:bg-fjord-accent/20"
            />
          {/if}
        </span>
        <span class="min-w-0 max-w-64 truncate font-mono text-sm text-fjord-fg-secondary">{openUrl.replace(/^https?:\/\//, '').replace(/[#?].*$/, '').replace(/\/$/, '')}</span>
        {#if openByName && statusLabel(stack.status) === 'running'}<TrustMark {stacks} size={13} />{/if}
        {#if openHowNote}<span class="shrink-0 text-xs text-fjord-fg-dim" title="An app with its own address answers on its container port; x-fjord web_port is where it would be published at this host's address.">{openHowNote}</span>{/if}
      {:else if isPersistentJail && stack.linkHost}
        <span class="min-w-0 max-w-64 truncate font-mono text-sm text-fjord-fg-secondary">{stack.linkHost}</span>
      {/if}
      {#if isDirty && isDraft}
        <span class="shrink-0 text-fjord-warning text-xs bg-fjord-warning/10 border border-fjord-warning/20 px-2 py-0.5 rounded"
          >Unsaved</span
        >
      {/if}
    </div>
    <div class="flex flex-wrap items-center gap-3 min-w-0 max-w-full">
  <!-- Action bar: primary actions visible, the rest in the overflow menu.
       Hidden until the stack exists on the server -- a draft can only be
       created (the Save button reads "Create"), not started/updated. -->
  {#if !isDraft}
  <div class="flex flex-wrap items-center gap-2">
    {#if isPersistentJail}
      <button
        type="button"
        data-jail-shell-btn
        on:click={openJailShell}
        disabled={!jailShellUp}
        aria-describedby={!jailShellUp ? 'jail-shell-why' : undefined}
        title={jailShellUp
          ? (isFreeBSD ? 'Open interactive shell in this jail' : 'Open interactive shell in this container')
          : (isFreeBSD ? 'Start the jail to open a shell' : 'Start the container to open a shell')}
        class="flex items-center gap-2 px-3.5 py-2 rounded-lg text-sm font-medium transition-colors disabled:opacity-40 {drawerOpen && drawerTab === 'shell'
          ? 'bg-fjord-accent text-white hover:bg-fjord-accent-hover'
          : 'bg-fjord-accent/15 text-fjord-accent border border-fjord-accent/40 hover:bg-fjord-accent hover:text-white'}"
      >
        <Icon name="terminal" size={14} /> Shell
        {#if activeShellCount > 0}
          <span class="inline-flex items-center gap-1 px-1.5 py-0.25 rounded-full text-[11px] font-mono {drawerOpen && drawerTab === 'shell' ? 'bg-white/20 text-white' : 'bg-fjord-success/15 text-fjord-success'}">
            <span class="w-1.5 h-1.5 rounded-full {drawerOpen && drawerTab === 'shell' ? 'bg-white' : 'bg-fjord-success'}"></span>{#if activeShellCount > 1}{activeShellCount}{/if}
          </span>
        {/if}
      </button>
    {/if}
    {#if canStart}
    <button
      on:click={requestStartUp}
      disabled={busyNow}
      title={busyReason || undefined}
      class="flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-success/80 hover:text-white transition-colors disabled:opacity-40"
      ><Icon name="play" size={14} /> Start</button
    >
    {/if}
    {#if canStop}
    <button
      on:click={() => (pendingAction = { kind: 'stop', stack: stack.name })}
      disabled={busyNow}
      title={busyReason || undefined}
      class="flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-danger hover:text-white transition-colors disabled:opacity-40"
      ><Icon name="stop" size={14} /> Stop…</button
    >
    {/if}
    {#if isPersistentJail}
      {#if canStop}
        <button
          on:click={() => (pendingAction = { kind: 'pkg-upgrade', stack: stack.name })}
          disabled={busyNow}
          title={busyReason || (isFreeBSD
            ? 'Upgrade packages in place inside this jail (never replaces /)'
            : 'Upgrade packages in place inside this container (never replaces /)')}
          class="flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors disabled:opacity-40"
          ><Icon name="update" size={14} /> Upgrade packages…</button
        >
      {/if}
    {:else if updateInfo?.state === 'available' || updateInfo?.state === 'upgrade'}
    <button
      on:click={() => (updatePanel === stack.name ? (updatePanel = '') : openUpdatePanel(stack.name))}
      disabled={busyNow || !!updateButtonReason}
      title={busyReason ||
        updateButtonReason ||
        (updateInfo?.state === 'available'
          ? `${updatable.map((s) => s.service).join(', ')} ${updatable.length === 1 ? 'has' : 'have'} an update`
          : 'Check for updates')}
      class="flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium transition-colors disabled:opacity-40 {updateInfo?.state ===
      'available'
        ? 'bg-fjord-warning/15 text-fjord-warning border border-fjord-warning/40 hover:bg-fjord-warning/25'
        : 'bg-fjord-border hover:bg-fjord-accent hover:text-white'}"
      ><Icon name="update" size={14} /> Update</button
    >
    {/if}
    <!-- update-availability badge -->
    {#if isPersistentJail}
      {#if !jailShellUp}
        <span id="jail-shell-why" class="text-xs text-fjord-fg-dim self-center">
          {#if isFreeBSD}Start the jail to open a shell.{:else}Start the container to open a shell.{/if}
        </span>
      {/if}
    {:else if checkingUpdate}
      <span class="text-xs text-fjord-fg-dim self-center">Checking…</span>
    {:else if updateInfo?.state === 'upgrade'}
      <button
        on:click={() => openUpdatePanel(stack.name)}
        class="text-xs text-fjord-warning self-center underline decoration-dotted hover:text-fjord-warning/80"
        title="A newer version is published"
        >{updateInfo!.fromVersion ? `v${updateInfo!.fromVersion} → ` : ''}v{updateInfo!.toVersion} available</button
      >
    {:else if updateInfo?.state === 'current'}
      <!-- The button is off when there is nothing to pull, so asking
           again lives here, on the claim it would refresh. -->
      <button
        on:click={() => onCheckForUpdate(stack.name)}
        title="Check again"
        class="flex items-center gap-1 text-xs text-fjord-success self-center hover:underline decoration-dotted"
        ><Icon name="check" size={12} /> Up to date</button
      >
    {:else if updateInfo?.state === 'pinned'}
      <span class="flex items-center gap-1 text-xs text-fjord-accent self-center"
        ><Icon name="pin" size={12} /> Pinned</span
      >
    {:else if updateInfo?.state === 'held'}
      <button
        on:click={() => onCheckForUpdate(stack.name)}
        title="Check again"
        class="flex items-center gap-1 text-xs text-fjord-fg-muted self-center hover:underline decoration-dotted"
        ><Icon name="pin" size={12} /> Version skipped</button
      >
    {:else if updateInfo?.state !== 'available'}
      <button
        on:click={() => onCheckForUpdate(stack.name)}
        class="text-xs text-fjord-fg-muted self-center hover:underline decoration-dotted"
        >Check for updates</button
      >
    {/if}
    <div class="relative">
      <button
        on:click={() => (actionsMenuOpen = !actionsMenuOpen)}
        disabled={busyNow}
        aria-label="More actions"
        title={busyReason || 'More Actions'}
        class="flex items-center px-2.5 py-2 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-border/70 hover:text-fjord-fg transition-colors disabled:opacity-40"
        ><Icon name="menu" size={16} /></button
      >
      {#if actionsMenuOpen}
        <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
        <div class="fixed inset-0 z-20" on:click={() => (actionsMenuOpen = false)}></div>
        <div
          class="absolute z-30 top-full right-0 mt-1 bg-fjord-card border border-fjord-border rounded-xl shadow-2xl p-1.5 min-w-52"
        >
          <button
            on:click={() => {
              actionsMenuOpen = false;
              onRestart(stack.name);
            }}
            class="w-full flex items-center gap-2.5 px-3 py-2 rounded-lg text-sm text-fjord-fg-body hover:bg-fjord-border transition-colors"
            ><Icon name="restart" size={14} class="text-fjord-fg-muted" /> Restart</button
          >
          {#if !isPersistentJail}
          <button
            on:click={() => {
              actionsMenuOpen = false;
              pendingAction = { kind: 'recreate', stack: stack.name };
            }}
            title="Pull every image and recreate every service, even ones already up to date"
            class="w-full flex items-center gap-2.5 px-3 py-2 rounded-lg text-sm text-fjord-fg-body hover:bg-fjord-border transition-colors"
            ><Icon name="update" size={14} class="text-fjord-fg-muted" /> Pull &amp; recreate all…</button
          >
          {#if !multiImage}
            <button
              on:click={() => {
                actionsMenuOpen = false;
                changeVersion = {
                  name: stack.name,
                  image: currentImage(stack),
                  suggest: updateInfo?.state === 'upgrade' ? updateInfo.newTag : undefined,
                };
              }}
              disabled={!stackImage(stack.compose)}
              class="w-full flex items-center gap-2.5 px-3 py-2 rounded-lg text-sm text-fjord-fg-body hover:bg-fjord-border transition-colors disabled:opacity-40"
              ><Icon name="swap" size={14} class="text-fjord-fg-muted" /> Change Version…{#if /@sha256:/.test(stack.compose)}<Icon
                name="pin"
                size={12}
                class="text-fjord-accent ml-auto"
              />{/if}</button
            >
          {/if}
          {/if}
          <div class="h-px bg-fjord-border my-1.5 mx-1"></div>
          <button
            on:click={() => {
              actionsMenuOpen = false;
              pendingAction = { kind: 'delete', stack: stack.name };
            }}
            class="w-full flex items-center gap-2.5 px-3 py-2 rounded-lg text-sm text-fjord-danger hover:bg-fjord-danger/15 transition-colors"
            ><Icon name="trash" size={14} /> Delete…</button
          >
        </div>
      {/if}
    </div>
  </div>
  {/if}
    </div>
  </header>
  {/if}
  {#if stackNote && !isDraft}
    <p
      data-stack-note
      class="-mt-2 mb-3 text-xs {stackNote === containerNote ? 'text-fjord-warning' : 'text-fjord-fg-dim'}"
      title={stackNote === staleText
        ? 'The engine did not answer in time -- usually a pull writing an image to disk. The state updates as soon as it answers.'
        : stackNote}>{stackNote}</p
    >
  {/if}

  <!-- Inline confirmation for Stop / Delete: visible, but nothing is blocked -->
  {#if engineSwitch && isDraft}
    <div
      role="alertdialog"
      aria-live="polite"
      class="flex items-center gap-3 mb-4 shrink-0 px-4 py-2.5 rounded-lg bg-fjord-danger/10 border border-fjord-danger/30 text-sm text-fjord-fg-body"
    >
      <span class="flex-1">
        <b>Switch to {engineSwitch}?</b> It replaces this {stack.director ? 'director file and Makejail' : 'compose.yaml'}
        with {draftFiles(engineSwitch)}; your edits are lost.
      </span>
      <button
        on:click={() => (engineSwitch = '')}
        class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
        >Keep {stack.engine ?? defaultEngine}</button
      >
      <button
        on:click={() => setDraftEngine(engineSwitch, true)}
        class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium bg-fjord-danger text-white hover:bg-fjord-danger-hover transition-colors"
        >Switch</button
      >
    </div>
  {/if}
  {#if pendingAction && pendingAction.stack === stack.name}
    <div
      role="alertdialog"
      aria-live="polite"
      class="flex {pendingAction.kind === 'delete'
        ? 'items-start'
        : 'items-center'} gap-3 mb-4 shrink-0 px-4 py-2.5 rounded-lg {pendingAction.kind === 'pkg-upgrade'
        ? 'bg-fjord-accent/10 border border-fjord-accent/35'
        : 'bg-fjord-danger/10 border border-fjord-danger/30'} text-sm text-fjord-fg-body"
    >
      <span class="flex-1">
        {#if pendingAction.kind === 'delete'}
          {#if isPersistentJail && isFreeBSD}
            <b>Delete {label(stack)}?</b> Stops it and removes this jail and its settings in fjord.
          {:else if isPersistentJail}
            <b>Delete {label(stack)}?</b> Stops it and removes this container and its settings in fjord.
          {:else}
            <b>Delete {label(stack)}?</b> Stops it and removes its containers and its settings in fjord.
          {/if}
          {#if isPersistentJail}
            {@const rs = stack.services?.[0]?.rootStorage}
            <span class="block mt-1.5 text-xs text-fjord-danger"
              >Permanently deletes its writable root filesystem{#if rs}{' '}({rs.writableMore ? 'more than ' : ''}{fmtBytes(rs.writableBytes)} writable{#if rs.dataset || rs.path}{' '}at <span class="font-mono break-all">{rs.dataset || rs.path}</span>{/if}){/if}.</span
            >
          {/if}
          {#if deletePlan === 'loading'}
            <span class="block mt-1 text-xs text-fjord-fg-dim">Looking at what it uses…</span>
          {:else if deletePlan && deletePlan !== 'error'}
            {#if deletePlan.appData.length}
              <span class="block mt-2 text-xs">
                <span class="font-medium text-fjord-fg-secondary">Its app data</span>
                {deleteData ? '(deleted with it):' : '(kept on disk unless you tick below):'}
                {#each deletePlan.appData as d}
                  <span class="block font-mono {deleteData ? 'text-fjord-danger' : 'text-fjord-success'}"
                    >{d.path} <span class="font-sans text-fjord-fg-dim">({d.more ? 'more than ' : ''}{fmtBytes(d.bytes)}{#if d.dataset}, <span title="The ZFS dataset {d.dataset}: deleting it removes its snapshots too">with its snapshots</span>{/if})</span></span
                  >
                {/each}
              </span>
              <label class="flex items-center gap-2 mt-1.5 text-xs cursor-pointer">
                <input type="checkbox" bind:checked={deleteData} class="accent-fjord-danger" />
                Also delete its app data; this cannot be undone
              </label>
            {/if}
            {#if deletePlan.keeps.length}
              <span class="block mt-2 text-xs text-fjord-fg-dim">
                Not touched:
                {#each deletePlan.keeps as k}
                  <span class="block"><span class="font-mono text-fjord-fg-secondary">{k.path}</span>: {k.why}</span>
                {/each}
              </span>
            {/if}
          {:else}
            Its data stays on disk.
          {/if}
        {:else if pendingAction.kind === 'recreate'}
          <b>Pull &amp; recreate {label(stack)}?</b> Pulls every image and recreates every container, including
          ones already up to date.
        {:else if pendingAction.kind === 'pkg-upgrade'}
          <b>Upgrade packages in {label(stack)}?</b> Upgrades installed packages in place after saving a restore point when enabled. The base image is never pulled again and your root filesystem stays intact.
        {:else if isPersistentJail}
          <b>Stop {label(stack)}?</b> Stops it in place. Installed packages and files in its root filesystem stay intact.
        {:else}
          <b>Stop {label(stack)}?</b> Stops and removes the containers. Your data is preserved.
        {/if}
      </span>
      <button
        on:click={() => (pendingAction = null)}
        class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
        >Cancel</button
      >
      <button
        bind:this={pendingConfirmBtn}
        on:click={confirmPending}
        on:keydown={(e) => e.key === 'Escape' && (pendingAction = null)}
        disabled={busyNow}
        title={busyReason || undefined}
        class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium {pendingAction.kind === 'pkg-upgrade'
          ? 'bg-fjord-accent hover:bg-fjord-accent-hover'
          : 'bg-fjord-danger hover:bg-fjord-danger-hover'} text-white transition-colors disabled:opacity-40"
        >{pendingAction.kind === 'delete'
          ? deleteData
            ? 'Delete stack and data'
            : 'Delete'
          : pendingAction.kind === 'recreate'
            ? 'Recreate'
            : pendingAction.kind === 'pkg-upgrade'
              ? 'Upgrade'
              : 'Stop'}</button
      >
    </div>
  {/if}

  <!-- Update panel: what an update would change, per service, before it runs -->
  {#if updatePanel === stack.name}
    <div class="mb-4 shrink-0 px-4 py-3 rounded-lg bg-fjord-card border border-fjord-border text-sm text-fjord-fg-body">
      {#if checkingUpdate || !updateInfo}
        <div class="flex items-center gap-2 text-fjord-fg-dim"><Spinner size={14} /> Checking the registry…</div>
      {:else}
        <div class="overflow-x-auto">
          <table class="w-full text-xs">
            <thead class="text-fjord-fg-dim">
              <tr>
                {#if offered.length > 1}<th class="w-6 pb-1.5"></th>{/if}
                <th class="text-left font-medium pb-1.5">Service</th>
                <th class="text-left font-medium pb-1.5">Tag</th>
                <th class="text-left font-medium pb-1.5">State</th>
                <th class="text-left font-medium pb-1.5">Change</th>
              </tr>
            </thead>
            <tbody>
              {#each updateInfo.services ?? [] as s}
                <tr class="border-t border-fjord-border/60 align-top">
                  {#if offered.length > 1}
                    <td class="py-1.5 pr-1">
                      {#if offered.includes(s)}
                        <input
                          type="checkbox"
                          checked={!unpicked[s.service]}
                          on:change={(e) => (unpicked = { ...unpicked, [s.service]: !e.currentTarget.checked })}
                          aria-label="Update {s.service}"
                          class="accent-fjord-accent"
                        />
                      {/if}
                    </td>
                  {/if}
                  <td class="py-1.5 pr-3 font-medium text-fjord-fg">{s.service}</td>
                  <td class="py-1.5 pr-3 font-mono text-fjord-fg-secondary">{s.tag ?? ''}</td>
                  <td class="py-1.5 pr-3 whitespace-nowrap">
                    {#if s.state === 'available'}<span class="text-fjord-warning">update</span>
                    {:else if s.state === 'upgrade'}<span class="text-fjord-warning">new version</span>
                    {:else if s.state === 'current'}<span class="text-fjord-success">up to date</span>
                    {:else if s.state === 'pinned'}<span class="text-fjord-accent">pinned</span>
                    {:else if s.state === 'held'}<span class="text-fjord-fg-muted">skipped</span>
                    {:else}<span class="text-fjord-fg-dim">unknown</span>{/if}
                  </td>
                  <td class="py-1.5 font-mono text-fjord-fg-secondary">
                    {#if s.state === 'available'}
                      <!-- Digests identify the builds but say nothing to read; they
                           stay reachable on hover, the sentence below says what changed. -->
                      <span class="font-sans" title="{shortDigest(s.running) || 'local'} → {shortDigest(s.latest)}">new build</span>
                    {:else if s.state === 'upgrade'}
                      v{s.fromVersion} → v{s.toVersion}
                      {#if multiImage && !updateInfo.pinServices}<span class="font-sans text-fjord-fg-dim">(set in the compose)</span>{/if}
                    {:else if s.state === 'unknown'}
                      <span class="font-sans text-fjord-fg-dim">{s.detail ?? ''}</span>
                    {/if}
                  </td>
                </tr>
                {#if s.state === 'available' || s.state === 'upgrade'}
                  {@const k = changesKey(stack.name, s)}
                  {@const c = changes[k]}
                  {#if c === 'loading'}
                    <tr>{#if offered.length > 1}<td></td>{/if}<td></td><td colspan="3" class="pb-1.5 text-fjord-fg-dim">Reading what changed…</td></tr>
                  {:else if c && c !== 'none' && changeSentence(c)}
                    {@const n = (c.changed?.length ?? 0) + (c.added?.length ?? 0) + (c.removed?.length ?? 0)}
                    <tr>
                      {#if offered.length > 1}<td></td>{/if}
                      <td></td>
                      <td colspan="3" class="pb-1.5 text-fjord-fg-secondary">
                        {changeSentence(c)}
                        {#if c.packages && n}
                          <button
                            type="button"
                            aria-expanded={!!changesOpen[k]}
                            on:click={() => (changesOpen = { ...changesOpen, [k]: !changesOpen[k] })}
                            class="ml-1.5 inline-flex items-center gap-0.5 text-fjord-accent hover:underline"
                          >
                            <span>Changes</span>
                            <Icon name={changesOpen[k] ? 'chevron-up' : 'chevron-down'} size={11} />
                          </button>
                        {/if}
                        {#if changesOpen[k]}
                          <div class="mt-1 font-mono text-[11px] leading-5 max-h-48 overflow-y-auto">
                            {#each c.changed ?? [] as p}<div>{p.name} <span class="text-fjord-fg-dim">{p.from} →</span> {p.to}</div>{/each}
                            {#each c.added ?? [] as p}<div class="text-fjord-success">+ {p.name} {p.version}</div>{/each}
                            {#each c.removed ?? [] as p}<div class="text-fjord-danger">− {p.name} {p.version}</div>{/each}
                          </div>
                        {/if}
                      </td>
                    </tr>
                  {/if}
                {/if}
              {/each}
            </tbody>
          </table>
        </div>
        <div class="flex items-center gap-3 mt-3">
          <span class="flex-1 text-xs text-fjord-fg-dim">
            {#if versionStep}
              Switches to {versionStep.tag} and recreates the container.
            {:else if updateInfo.perService && offered.length && !picked.length}
              Tick the services to update.
            {:else if updateInfo.perService && picked.length}
              {@const also = [...new Set(picked.flatMap((s) => updateInfo?.restartsWith?.[s.service] ?? []))].filter(
                (n) => !picked.some((s) => s.service === n),
              )}
              {@const bumps = picked.filter((s) => s.state === 'upgrade')}
              {#if bumps.length}Moves {bumps.map((s) => `${s.service} to v${s.toVersion}`).join(', ')} in the compose, then pulls{:else}Pulls{/if}
              and recreates only {picked.map((s) => s.service).join(', ')}{#if also.length}; {also.join(', ')}
                {also.length === 1 ? 'restarts' : 'restart'} with it (depends on it){/if}. The rest keep running.
            {:else if updatable.length}
              {updatable.length} of {updateInfo.services?.length ?? 0}
              {updateInfo.services?.length === 1 ? 'service has' : 'services have'} an update. This engine updates the
              whole stack: every image is pulled and every container recreated.
            {:else}
              Nothing here is pulled by Update.
            {/if}
          </span>
          <button
            on:click={() => (updatePanel = '')}
            class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
            >Cancel</button
          >
          <button
            on:click={() =>
              versionStep
                ? onUpgradeTo(stack.name, versionStep.tag)
                : updateInfo?.perService
                  ? onUpdatePicked(stack.name, picked)
                  : onUpdate(stack.name)}
            disabled={(versionStep ? false : updateInfo.perService ? !picked.length : !updatable.length) || busyNow}
            title={busyReason || undefined}
            class="shrink-0 px-3 py-1.5 rounded-lg text-sm font-medium bg-fjord-accent text-white hover:bg-fjord-accent-hover transition-colors disabled:opacity-40"
            >{versionStep
              ? `Update to v${versionStep.to}`
              : updateInfo.perService && picked.length
                ? `Update ${picked.length} service${picked.length === 1 ? '' : 's'}`
                : 'Update'}</button
          >
        </div>
      {/if}
    </div>
  {/if}

  {#if updatePanel !== stack.name && activeStackNotice}
    <div class="mb-4 shrink-0">
      {#if activeStackNotice.id === 'save-conflict'}
        <Banner
          tone="danger"
          icon="alert"
          role="alert"
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            <div class="font-semibold text-fjord-fg">Not saved.</div>
            <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose">
              The compose changed on the server after you opened it (a rollback, version change, unpin, or another tab).
              Copy your edits first, then reload.
            </div>
          </svelte:fragment>
          <svelte:fragment slot="actions">
            <button
              type="button"
              on:click={() => onReloadStack(stack.name)}
              class="px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-danger text-white hover:bg-fjord-danger-hover transition-colors"
              >Reload</button
            >
            <button
              type="button"
              on:click={() => (saveConflict = '')}
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
              >Dismiss</button
            >
          </svelte:fragment>
        </Banner>
      {:else if activeStackNotice.id === 'unsaved-edits'}
        <Banner
          tone="warning"
          icon="alert"
          role="status"
          data-unsaved-banner
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            <div class="font-semibold text-fjord-fg">Unsaved changes.</div>
            <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose">
              {#if canStop}
                {#if isPersistentJail && isFreeBSD}
                  Save, then apply your changes for the running jail to use them.
                {:else if isPersistentJail}
                  Save, then apply your changes for the running container to use them.
                {:else}
                  Save, then apply your changes for the running services to use them.
                {/if}
                {#if podmanHasRootfsSnaps} Files inside <code class="font-mono">/</code> stay intact; recreating the container layer replaces earlier rootfs snapshots with a fresh restore point.{/if}
              {:else if isPersistentJail && isFreeBSD}
                Save your changes so they take effect the next time this jail starts.
              {:else if isPersistentJail}
                Save your changes so they take effect the next time this container starts.
              {:else}
                Save your changes so they take effect the next time this stack starts.
              {/if}
            </div>
          </svelte:fragment>
          <svelte:fragment slot="actions">
            {#if canStop}
              <button
                type="button"
                data-save-and-apply
                on:click={requestSaveAndApply}
                disabled={saving || busyNow}
                title={busyReason || undefined}
                class="px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-warning/15 text-fjord-warning border border-fjord-warning/40 hover:bg-fjord-warning/25 transition-colors disabled:opacity-40"
                >{saving ? 'Saving…' : 'Save & Apply'}</button
              >
            {/if}
          </svelte:fragment>
        </Banner>
      {:else if activeStackNotice.id === 'needs-apply'}
        <Banner
          tone={execStatus[stack.name] === 'error' ? 'danger' : 'warning'}
          icon="alert"
          role={execStatus[stack.name] === 'error' ? 'alert' : 'status'}
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            {#if execStatus[stack.name] === 'error' && execMessage[stack.name]}
              <div class="font-semibold text-fjord-danger">Couldn't apply: {execMessage[stack.name]}</div>
              <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose">
                The running services still use the old configuration. Output below has the whole message.
              </div>
            {:else}
              <div class="font-semibold text-fjord-fg">Saved changes are not applied yet.</div>
              <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose">
                {#if isPersistentJail && isFreeBSD}
                  The running jail still uses the old configuration. Apply the saved changes to update it.{#if podmanHasRootfsSnaps} Files inside <code class="font-mono">/</code> stay intact; recreating the container layer replaces earlier rootfs snapshots with a fresh restore point.{/if}
                {:else if isPersistentJail}
                  The running container still uses the old configuration. Apply the saved changes to update it.{#if podmanHasRootfsSnaps} Files inside <code class="font-mono">/</code> stay intact; recreating the container layer replaces earlier rootfs snapshots with a fresh restore point.{/if}
                {:else}
                  The running services still use the old configuration. Apply the saved changes to recreate them.
                {/if}
              </div>
            {/if}
          </svelte:fragment>
          <svelte:fragment slot="actions">
            <button
              type="button"
              on:click={requestApplyUp}
              disabled={busyNow}
              title={busyReason || undefined}
              class="px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-warning/15 text-fjord-warning border border-fjord-warning/40 hover:bg-fjord-warning/25 transition-colors disabled:opacity-40"
              >{execStatus[stack.name] === 'error' ? 'Try again' : 'Apply Changes'}</button
            >
            <button
              type="button"
              on:click={() => { needsApply[stack.name] = false; applyDismissed[stack.name] = true; }}
              title="Keep the running services as they are; the saved changes apply the next time the stack starts"
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
              >Not now</button
            >
          </svelte:fragment>
        </Banner>
      {:else if activeStackNotice.id === 'auto-rollback' && stack.state?.auto_rollback}
        {@const ar = stack.state.auto_rollback}
        <Banner
          tone={ar.back ? 'warning' : 'danger'}
          icon="alert"
          role="alert"
          data-auto-rollback
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            <div class="font-semibold text-fjord-fg">
              The automatic update{ar.to ? ` to ${ar.to}` : ''} failed: {ar.why}.
            </div>
            <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose">
              {#if ar.back}
                {ar.from ? `${ar.from} is back` : 'It is back on what it ran before'}, and that update waits until a newer one comes out.
              {:else}
                Going back failed too: {ar.backWhy}.
              {/if}
            </div>
          </svelte:fragment>
          <svelte:fragment slot="actions">
            <button
              type="button"
              on:click={() => answerAutoRollback('retry')}
              class="px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-accent text-white hover:bg-fjord-accent-hover transition-colors"
              >Try again</button
            >
            <button
              type="button"
              on:click={() => answerAutoRollback('keep')}
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
              >{ar.back ? (ar.from ? `Keep ${ar.from}` : 'Keep it') : 'Dismiss'}</button
            >
          </svelte:fragment>
        </Banner>
      {:else if activeStackNotice.id.startsWith('notice:')}
        {@const notice = visibleNotices.find((n) => `notice:${n.kind}` === activeStackNotice.id)}
        {#if notice}
          <Banner
            tone="danger"
            icon="alert"
            role="alert"
            data-failure-notice={notice.kind}
            queue={stackNoticeQueue}
            activeId={activeStackNotice.id}
            on:selectQueue={(e) => (selectedNoticeId = e.detail)}
          >
            <svelte:fragment slot="body">
              <div class="font-semibold text-fjord-fg">
                {#if notice.kind === 'daily-restore-point'}
                  {#if notice.count > 1}
                    Daily restore point failed {notice.count} nights in a row, since {isoDate(notice.firstAt)}
                  {:else}
                    Daily restore point failed on {isoDate(notice.firstAt)}
                  {/if}
                {:else if notice.kind === 'auto-update-no-snapshot'}
                  {#if notice.count > 1}
                    Automatic update skipped {notice.count} times in a row (could not take a restore point), since {isoDate(notice.firstAt)}
                  {:else}
                    Automatic update skipped on {isoDate(notice.firstAt)}: could not take a restore point
                  {/if}
                {:else if notice.kind === 'health-recovery'}
                  {#if notice.count > 1}
                    Health check failed {notice.count} times in a row, since {isoDateTime(notice.firstAt)}
                  {:else}
                    Health check failed at {isoDateTime(notice.firstAt)}
                  {/if}
                {:else}
                  {#if notice.count > 1}
                    Automatic update failed {notice.count} times in a row, since {isoDate(notice.firstAt)}
                  {:else}
                    Automatic update failed on {isoDate(notice.firstAt)}
                  {/if}
                {/if}
              </div>
              {#if notice.message}
                <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose break-words">{notice.message}</div>
              {/if}
            </svelte:fragment>
            <svelte:fragment slot="actions">
              <button
                type="button"
                disabled={dismissingNotice === notice.kind}
                on:click={() => dismissNotice(notice.kind)}
                title="Hide this while the same failure continues"
                class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors disabled:opacity-40"
                >Dismiss</button
              >
            </svelte:fragment>
          </Banner>
        {/if}
      {:else if activeStackNotice.id === 'last-failure' && stack.state?.last_failure}
        {@const f = stack.state.last_failure}
        <Banner
          tone="danger"
          icon="alert"
          role="alert"
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            <div class="font-semibold text-fjord-fg">{failedLabel(f.action)} at {failedWhen(f.at)}</div>
            {#if f.message}
              <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose break-words">{f.message}</div>
            {/if}
          </svelte:fragment>
          <svelte:fragment slot="actions">
            <button
              type="button"
              on:click={() => onDismissFailure(stack.name)}
              title="Hide this until it happens again"
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors"
              >Dismiss</button
            >
          </svelte:fragment>
        </Banner>
      {:else if activeStackNotice.id === 'first-time-sign-in' && stackLogin}
        <Banner
          tone={stackLogin.default ? 'warning' : 'info'}
          icon="key"
          role="status"
          data-login-banner
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            <div class="font-semibold text-fjord-fg">{stackLogin.default ? 'Default sign-in' : 'First-time sign-in'}</div>
            <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose break-words">
              {#if stackLogin.default}
                The app's default login, the same everywhere it is installed: change it in the app.
              {:else if stackLogin.note}
                {stackLogin.note}
              {:else}
                Still available in Settings after dismissing.
              {/if}
            </div>
            {#if stackLogin.default && stackLogin.note}
              <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose break-words">{stackLogin.note}</div>
            {/if}
          </svelte:fragment>
          <svelte:fragment slot="actions">
            {#if stackLogin.user}
              <button
                type="button"
                data-copy-login-user
                on:click={async () => {
                  if (await copyText(stackLogin?.user ?? '')) {
                    copiedLoginUser = true;
                    clearTimeout(copiedLoginUserTimer);
                    copiedLoginUserTimer = setTimeout(() => (copiedLoginUser = false), 1500);
                    toast('User copied', { kind: 'success', timeout: 1500 });
                  }
                }}
                title="Copy the user name"
                class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-xs text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border bg-fjord-card/80 hover:bg-fjord-border/40 transition-colors"
              >
                <span class="text-fjord-fg-dim">User</span>
                <span class="font-mono text-fjord-fg-body">{stackLogin.user}</span>
                <Icon name={copiedLoginUser ? 'check' : 'copy'} size={12} />
              </button>
            {/if}
            {#if stackLogin.password}
              <div class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-xs border border-fjord-border bg-fjord-card/80">
                <span class="text-fjord-fg-dim">Password</span>
                <span class="font-mono text-fjord-fg-body max-w-44 truncate">{bannerPasswordShown ? stackLogin.password : '••••••••••'}</span>
                <button
                  type="button"
                  on:click={() => (bannerPasswordShown = !bannerPasswordShown)}
                  title={bannerPasswordShown ? 'Hide' : 'Show'}
                  aria-label={bannerPasswordShown ? 'Hide password' : 'Show password'}
                  class="text-fjord-fg-dim hover:text-fjord-fg transition-colors"
                ><Icon name={bannerPasswordShown ? 'eye-off' : 'eye'} size={12} /></button>
                <button
                  type="button"
                  data-copy-login-password
                  on:click={async () => {
                    if (await copyText(stackLogin?.password ?? '')) {
                      copiedLoginPassword = true;
                      clearTimeout(copiedLoginPasswordTimer);
                      copiedLoginPasswordTimer = setTimeout(() => (copiedLoginPassword = false), 1500);
                      toast('Password copied', { kind: 'success', timeout: 1500 });
                    }
                  }}
                  title="Copy the password"
                  aria-label="Copy the password"
                  class="text-fjord-fg-dim hover:text-fjord-fg transition-colors"
                ><Icon name={copiedLoginPassword ? 'check' : 'copy'} size={12} /></button>
              </div>
            {/if}
            <button
              type="button"
              disabled={stackLoginBusy}
              on:click={dismissLoginBanner}
              title="Hide this banner; credentials stay in Settings"
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors disabled:opacity-40"
              >Dismiss</button
            >
          </svelte:fragment>
        </Banner>
      {:else if activeStackNotice.id === 'gpu-setup-hint' && stack.gpu?.hint}
        <Banner
          tone="info"
          icon="info"
          role="status"
          data-gpu-setup-hint
          queue={stackNoticeQueue}
          activeId={activeStackNotice.id}
          on:selectQueue={(e) => (selectedNoticeId = e.detail)}
        >
          <svelte:fragment slot="body">
            <div class="font-semibold text-fjord-fg">Finish GPU setup</div>
            <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose break-words">{stack.gpu.hint}</div>
          </svelte:fragment>
          <svelte:fragment slot="actions">
            {#if gpuRenderDevice}
              <button
                type="button"
                data-copy-gpu-device
                on:click={async () => {
                  if (await copyText(gpuRenderDevice)) {
                    copiedGPUDevice = true;
                    setTimeout(() => (copiedGPUDevice = false), 1500);
                    toast(`Copied ${gpuRenderDevice}`, { kind: 'success' });
                  }
                }}
                title="Copy render device path"
                class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-xs font-mono text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border bg-fjord-card/80 hover:bg-fjord-border/40 transition-colors"
              >
                <Icon name={copiedGPUDevice ? 'check' : 'copy'} size={12} />
                <span>{gpuRenderDevice}</span>
              </button>
            {/if}
            <button
              type="button"
              disabled={dismissingHint === 'gpu'}
              on:click={() => dismissHint('gpu')}
              title="Hide this banner; you can still see it in Settings under Host GPU"
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors disabled:opacity-40"
              >Dismiss</button
            >
          </svelte:fragment>
        </Banner>
      {/if}
    </div>
  {:else if updatePanel !== stack.name}
    <NamesPrompt {stack} {stacks} />
  {/if}

  <!-- Workspace: tabs/editor + dockable panel (Bottom default, Left, Right, or Full) -->
  <div
    bind:this={workspaceEl}
    class="relative {isDraft
      ? 'bg-fjord-card border border-fjord-border rounded-xl p-5 space-y-4'
      : `flex-1 min-h-0 flex overflow-hidden ${
          drawerOpen && !drawerMaximized && drawerDock === 'right'
            ? 'flex-col lg:flex-row'
            : drawerOpen && !drawerMaximized && drawerDock === 'left'
              ? 'flex-col lg:flex-row-reverse'
              : 'flex-col'
        }`}"
  >
    {#if isDraft}
      <div class="grid grid-cols-1 sm:grid-cols-12 gap-4 items-start">
        <div class={enabledEngines.length > 1 ? 'sm:col-span-6' : 'sm:col-span-12'}>
          <label for="draft-stack-name" class="block text-sm font-medium text-fjord-fg-strong mb-1">Name</label>
          <div class="flex items-center gap-2">
            <button
              type="button"
              on:click={() => (iconPickerOpen = true)}
              title={pendingDraftIcon ? `Icon: ${pendingDraftIcon.label} (click to change)` : 'Choose icon'}
              aria-label="Choose icon"
              class="relative group w-9 h-9 rounded-lg border border-fjord-border bg-fjord-inset hover:border-fjord-accent flex items-center justify-center shrink-0 overflow-hidden transition-colors cursor-pointer"
            >
              {#if pendingDraftIcon && !pendingDraftIconBroken}
                <img
                  src={pendingDraftIcon.previewUrl}
                  alt=""
                  class="w-6 h-6 object-contain"
                  on:error={() => (pendingDraftIconBroken = true)}
                />
              {:else}
                <span
                  class="w-full h-full flex items-center justify-center text-sm font-bold text-white"
                  style="background:{tile(draftName.trim() || stack.name)}"
                >{initial(draftName.trim() || stack.name)}</span>
              {/if}
              <span
                class="absolute inset-0 bg-black/50 opacity-0 group-hover:opacity-100 group-focus-visible:opacity-100 flex items-center justify-center text-white transition-opacity"
                aria-hidden="true"
              >
                <Icon name="pencil" size={12} />
              </span>
            </button>
            <input
              id="draft-stack-name"
              type="text"
              bind:value={draftName}
              placeholder="e.g. my-app"
              class="flex-1 min-w-0 bg-fjord-inset border rounded-lg px-3 py-2 text-sm text-fjord-fg focus:outline-none focus:border-fjord-accent {(!draftNameValid || draftNameTaken) && draftName.trim() ? 'border-fjord-danger/60' : 'border-fjord-border'}"
            />
            <button
              type="button"
              on:click={() => (draftName = randomStackName([...stacks.map((s) => s.name), draftName]))}
              title="Roll another name"
              aria-label="Roll another name"
              class="w-9 h-9 rounded-lg border border-fjord-border bg-fjord-inset hover:border-fjord-accent text-fjord-fg-muted hover:text-fjord-fg flex items-center justify-center shrink-0 transition-colors cursor-pointer"
            >
              <Icon name="refresh" size={14} />
            </button>
          </div>
          {#if draftName.trim() && !draftNameValid}
            <p class="mt-1 text-xs text-fjord-danger">Use letters, digits, dashes, or underscores.</p>
          {:else if draftNameTaken}
            <p class="mt-1 text-xs text-fjord-danger">A stack named {cleanDraftName} already exists.</p>
          {/if}
        </div>
        {#if enabledEngines.length > 1}
          <div class="sm:col-span-6">
            <label for="draft-stack-engine" class="block text-sm font-medium text-fjord-fg-strong mb-1">Engine</label>
            <select
              id="draft-stack-engine"
              value={stack.engine ?? defaultEngine}
              on:change={(e) => {
                setDraftEngine(e.currentTarget.value);
                e.currentTarget.value = stack?.engine ?? defaultEngine;
              }}
              class="w-full bg-fjord-inset border border-fjord-border rounded-lg px-3 py-2 text-sm text-fjord-fg focus:border-fjord-accent outline-none"
            >
              {#each enabledEngines as e}
                <option value={e.name}>{e.name}</option>
              {/each}
            </select>
          </div>
        {/if}
      </div>
    {/if}
    {#if dragPreviewDock}
      <div
        data-dock-drop-preview={dragPreviewDock}
        class="absolute z-40 pointer-events-none rounded-xl border-2 border-dashed border-fjord-accent bg-fjord-accent/15 backdrop-blur-[1px] flex items-center justify-center transition-all duration-75 {dragPreviewDock === 'bottom'
          ? 'inset-x-1 bottom-1 h-[42%]'
          : dragPreviewDock === 'left'
            ? 'inset-y-1 left-1 w-[46%]'
            : dragPreviewDock === 'right'
              ? 'inset-y-1 right-1 w-[46%]'
              : 'inset-1'}"
      >
        <span class="px-3 py-1.5 rounded-lg bg-fjord-card/95 border border-fjord-accent/50 shadow-lg text-xs font-semibold text-fjord-fg">
          {dockZoneLabel(dragPreviewDock)}
        </span>
      </div>
    {/if}

  <div class="{drawerOpen && drawerMaximized ? 'shrink-0' : 'flex-1 min-w-0'} flex flex-col overflow-hidden min-h-0">
    <!-- Services | Compose | History | Settings. Compose holds the raw
         files as pills. Revert and Save sit at the end of the tab row
         whenever there is an edit, on every tab. -->
    {#if !isDraft}
    <div class="flex flex-wrap items-end gap-x-6 gap-y-2 border-b border-fjord-border text-sm font-medium px-1">
      <div role="tablist" aria-label="Stack sections" class="flex flex-wrap items-end gap-x-6 gap-y-2">
        {#each topTabs as [k, l]}
          {@const on = !(drawerOpen && drawerMaximized) && (k === 'files' ? inFiles : activeTab === k)}
          <button
            type="button"
            role="tab"
            aria-selected={on}
            data-tab={k === 'net' ? (isPersistentJail ? 'resources' : 'services') : k}
            on:click={() => {
              if (drawerMaximized) drawerMaximized = false;
              activeTab =
                k === 'files'
                  ? inFiles
                    ? activeTab
                    : !isDirector && lastFile === 'makejail'
                      ? 'compose'
                      : lastFile
                  : (k as typeof activeTab);
            }}
            class="pb-2.5 pt-1 -mb-px border-b-2 {on ? 'text-fjord-fg border-fjord-accent' : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}"
            >{l}</button
          >
        {/each}
      </div>
      <div class="flex-1"></div>
      {#if (isDirty || saving) && !isDraft}
        <div class="flex items-center gap-2 pb-1.5">
          {#if isDirty}
            <button
              on:click={revert}
              title="Discard unsaved changes and restore the last saved version"
              class="text-fjord-fg-muted hover:text-fjord-fg text-sm font-medium py-1 px-3 rounded-lg border border-fjord-border hover:border-fjord-accent/40 transition-colors"
              >Revert</button
            >
          {/if}
          <button
            on:click={() => onSave()}
            disabled={saving}
            class="bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-1 px-4 rounded-lg disabled:opacity-40"
            >{saving ? 'Saving…' : 'Save'}</button
          >
          {#if canStop && inFiles}
            <button
              type="button"
              data-save-and-apply
              on:click={requestSaveAndApply}
              disabled={saving || busyNow}
              title={busyReason || 'Save changes and apply them to the running services'}
              class="bg-fjord-warning/15 text-fjord-warning border border-fjord-warning/40 hover:bg-fjord-warning/25 text-sm font-medium py-1 px-3.5 rounded-lg transition-colors disabled:opacity-40"
              >{saving ? 'Saving…' : 'Save & Apply'}</button
            >
          {/if}
        </div>
      {/if}
    </div>
    {/if}
    {#if inFiles}
      <div class="flex flex-wrap items-center gap-1 {isDraft ? 'mb-2' : 'pt-3'} text-sm">
        {#each fileTabs as [k, l, dirty]}
          <button
            data-tab={k}
            on:click={() => (activeTab = lastFile = k)}
            class="px-3 py-1 rounded-full font-medium transition-colors {activeTab === k
              ? 'bg-fjord-accent/15 text-fjord-fg'
              : 'text-fjord-fg-muted hover:text-fjord-fg-body hover:bg-fjord-border/40'}"
            >{l}{#if dirty}<span class="text-fjord-warning font-bold">*</span>{/if}</button
          >
        {/each}
      </div>
    {/if}

    {#if filesLoading && (activeTab === 'compose' || activeTab === 'env' || activeTab === 'makejail')}
      <div class="shrink-0 flex items-center gap-2 px-4 py-2 text-xs bg-fjord-card border-b border-fjord-border text-fjord-fg-secondary">
        <span class="w-3 h-3 rounded-full border-2 border-fjord-fg-muted border-t-transparent animate-spin shrink-0"></span>
        Read-only until this stack's own files load. If this stays, open the stack again.
      </div>
    {/if}
    <div class="{isDraft ? 'h-64 sm:h-96 w-full max-w-full min-w-0 rounded-lg border border-fjord-border overflow-hidden' : `flex-1 relative min-h-0 ${drawerOpen && drawerMaximized ? 'hidden' : ''}`}">
      {#if activeTab === 'compose'}
        <div class="h-full flex flex-col">
          {#if fileVars.length}
            <div class="shrink-0 flex items-center justify-end gap-1.5 px-3 py-1 border-b border-fjord-border text-[11px]">
              <button
                on:click={() => (varLabels = !varLabels)}
                aria-pressed={varLabels}
                title={varLabels ? 'Hide the values shown after each ${VAR}' : 'Show each ${VAR}’s value in the file'}
                class="px-2 py-0.5 rounded {varLabels ? 'bg-fjord-border text-fjord-fg' : 'text-fjord-fg-muted hover:text-fjord-fg'}"
                >Values</button
              >
              <button
                on:click={() => (varsPanelOpen = !varsPanelOpen)}
                aria-pressed={varsPanelOpen}
                title="Every variable this file uses, and a field to set each"
                class="px-2 py-0.5 rounded {varsPanelOpen
                  ? 'bg-fjord-border text-fjord-fg'
                  : fileMissing
                    ? 'text-fjord-warning hover:bg-fjord-warning/10'
                    : 'text-fjord-fg-muted hover:text-fjord-fg'}"
                >Variables{#if fileMissing} · {fileMissing} missing{/if}</button
              >
            </div>
          {/if}
          <div class="flex-1 min-h-0 flex">
            <div class="flex-1 min-w-0">
              {#key varLabels}
                {#if isDirector}
                  <Editor
                    bind:content={stack.director}
                    language="yaml"
                    readonly={filesLoading}
                    vars={varLabels ? stackVars : null}
                    varsClickable
                    on:varclick={(e) => varClicked(e.detail.name, e.detail.rect)}
                    on:change={(e) => (stack.director = e.detail)}
                    on:save={saveCurrent}
                  />
                {:else}
                  <Editor
                    bind:content={stack.compose}
                    language="yaml"
                    readonly={filesLoading}
                    vars={varLabels ? stackVars : null}
                    varsClickable
                    on:varclick={(e) => varClicked(e.detail.name, e.detail.rect)}
                    on:change={(e) => (stack.compose = e.detail)}
                    on:save={saveCurrent}
                  />
                {/if}
              {/key}
            </div>
            {#if varsPanelOpen && fileVars.length}
              <VarsPanel
                text={varsFile}
                env={stack.env ?? ''}
                builtins={stack.director ? { PWD: stack.dir } : {}}
                bind:focus={varsFocus}
                on:set={(e) => setStackVar(e.detail.name, e.detail.value)}
                on:close={() => (varsPanelOpen = false)}
              />
            {/if}
          </div>
        </div>
      {:else if activeTab === 'makejail'}
        <Editor
          bind:content={stack.makejail}
          language="env"
          readonly={filesLoading}
          on:change={(e) => (stack.makejail = e.detail)}
          on:save={saveCurrent}
        />
      {:else if activeTab === 'env'}
        <div class="h-full flex flex-col">
          {#if unusedEnv.length}
            {@const portsOnly = (stack as any).ownAddress && unusedEnv.every((n) => /PORT$/.test(n))}
            <div class="shrink-0 flex items-center gap-3 px-4 py-2 text-xs bg-fjord-card border-b border-fjord-border text-fjord-fg-secondary">
              <span class="flex-1">
                <span class="font-mono text-fjord-fg-body">{unusedEnv.join(', ')}</span>
                {unusedEnv.length === 1 ? 'is' : 'are'} not used by this stack{#if portsOnly}:
                  it has its own address on {(stack as any).network}, so nothing is published on this host's
                  ports, and the app answers on its own port there{:else}, so changing {unusedEnv.length === 1 ? 'it' : 'them'} has no effect{/if}.
              </span>
              {#if !portsOnly && !stack.director}
                <button
                  on:click={passUnusedEnv}
                  title="Add {unusedEnv.map((n) => `${n}=\${${n}}`).join(', ')} to the app's environment in the compose"
                  class="shrink-0 px-2.5 py-1 rounded-lg font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors"
                  >Pass {unusedEnv.length === 1 ? 'it' : 'them'} to the app</button
                >
              {/if}
            </div>
          {/if}
          {#if unsetVars.length}
            <div class="shrink-0 flex items-center gap-3 px-4 py-2 text-xs bg-fjord-warning/10 border-b border-fjord-warning/30 text-fjord-fg-body">
              <span class="flex-1">
                The {stack.director ? 'director file' : 'compose'} uses
                <span class="font-mono text-fjord-warning">{unsetVars.join(', ')}</span>, which
                {unsetVars.length === 1 ? 'is' : 'are'} not set here and {unsetVars.length === 1 ? 'has' : 'have'} no default.
              </span>
              <button
                on:click={addUnsetVars}
                class="shrink-0 px-2.5 py-1 rounded-lg font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors"
                >Add {unsetVars.length === 1 ? 'it' : 'them'}</button
              >
            </div>
          {/if}
          <div class="flex-1 min-h-0">
            <Editor
              bind:content={stack.env}
              language="env"
              readonly={filesLoading}
              on:change={(e) => (stack.env = e.detail)}
              on:save={saveCurrent}
            />
          </div>
        </div>
      {:else if activeTab === 'daemons' && isPersistentJail}
        {#key stack.name}
          <JailDaemons stackName={stack.name} running={canStop} {hostOS} stackBusy={busyNow} />
        {/key}
      {:else if activeTab === 'packages' && isPersistentJail}
        {#key stack.name}
          <JailPackages
            stackName={stack.name}
            running={canStop}
            {hostOS}
            stackBusy={busyNow}
            on:upgrade={() => onUpdate(stack.name)}
            on:changed={async () => {
              const name = stack.name;
              const r = await fetch(`/api/stacks/${encodeURIComponent(name)}`).catch(() => null);
              if (r?.ok && stack?.name === name) {
                const fresh = await r.json();
                stack = { ...stack, services: fresh.services };
              }
            }}
          />
        {/key}
      {:else if activeTab === 'history' && !isDraft}
        <!-- Read each time the tab opens; key on stack name so switching stacks resets modal/fetch state. -->
        <div class="pt-4 overflow-y-auto h-full">
          {#key stack.name}
            <HistoryList stack={stack.name} reload={historyBump} />
          {/key}
        </div>
      {:else if activeTab === 'settings' && !isDraft}
        <!-- Each one applies when it changes, as before; no Save. Key on stack name so keep-tab resets controls. -->
        <div class="pt-4 overflow-y-auto h-full">
          {#key stack.name}
          {#if settingsLocked}
            <p id="settings-locked" data-settings-locked class="flex items-center gap-2 mb-4 max-w-prose text-sm text-fjord-fg-muted">
              <Icon name="alert" size={14} />{settingsLocked}
            </p>
          {/if}
          <div class="grid grid-cols-1 sm:grid-cols-[8rem_minmax(0,1fr)] gap-x-6 gap-y-2 sm:gap-y-4 items-center max-w-xl text-sm">
            <span class="text-fjord-fg-muted">Restart</span>
            <div>
              <!-- The restart policy rewrites the compose on the server: with
                   unsaved edits open it would replace them, so it waits. -->
              <RestartPolicy
                name={stack.name}
                restart={stack.restart}
                disabled={busyNow || isDirty}
                describedBy={settingsLocked ? 'settings-locked' : ''}
                on:changed={async () => {
                  const name = stack.name;
                  applyDismissed[name] = false;
                  await onSelectStack({ name } as Stack);
                  await onLoadStacks();
                }}
              />
            </div>
            <span class="text-fjord-fg-muted">If unhealthy</span>
            <div>
              <RecoveryPolicy
                name={stack.name}
                recovery={stack.recovery}
                disabled={busyNow || isDirty}
                describedBy={settingsLocked ? 'settings-locked' : ''}
                on:changed={async () => {
                  const name = stack.name;
                  if (!isDirty) {
                    await onSelectStack({ name } as Stack);
                  } else {
                    const r = await fetch(`/api/stacks/${encodeURIComponent(name)}`).catch(() => null);
                    if (r?.ok && stack?.name === name) {
                      const fresh = await r.json();
                      stack = { ...stack, recovery: fresh.recovery, state: fresh.state };
                    }
                  }
                  await onLoadStacks();
                }}
              />
            </div>
            <span class="text-fjord-fg-muted self-start pt-0.5">Keep up to date</span>
            <KeepUpToDate
              name={stack.name}
              policy={stack.state?.update_policy || (isPersistentJail ? 'off' : undefined)}
              persistentJail={isPersistentJail}
              {hostOS}
              disabled={busyNow}
              on:changed={async () => {
                await onSelectStack({ name: stack.name } as Stack);
              }}
            />
            <RestorePointPolicy
              name={stack.name}
              disabled={busyNow}
              on:changed={async () => {
                await onSelectStack({ name: stack.name } as Stack);
              }}
            />
            {#if stack.gpu && (stack.gpu.available || stack.gpu.enabled)}
              <span class="text-fjord-fg-muted">Host GPU</span>
              <div class="flex items-start justify-between gap-3" data-stack-gpu>
                <div class="flex flex-col gap-0.5">
                  <span class="text-sm text-fjord-fg-body">
                    {stack.gpu.available ? (stack.gpu.vendor ? `${stack.gpu.vendor} GPU detected` : 'GPU detected') : 'No GPU currently available'}
                  </span>
                  {#if stack.gpu.reason}
                    <span class="text-xs text-fjord-fg-dim">{stack.gpu.reason}</span>
                  {/if}
                  {#if stack.gpu.enabled && stack.gpu.hint}
                    <span class="text-xs text-fjord-fg-dim">{stack.gpu.hint}</span>
                  {/if}
                </div>
                <Switch
                  checked={stack.gpu.enabled}
                  disabled={busyNow || isDirty || gpuBusy || (!stack.gpu.enabled && !stack.gpu.available) || (stack.gpu.enabled && stack.gpu.mode === 'required')}
                  describedBy={settingsLocked ? 'settings-locked' : ''}
                  label="Use host GPU"
                  on:change={(ev) => toggleStackGPU(ev.detail)}
                />
              </div>
            {/if}
            {#if stackLogin}
              <span class="text-fjord-fg-muted self-start pt-0.5">Sign-in</span>
              <div class="flex items-start justify-between gap-3" data-stack-login-settings>
                <div class="flex flex-col gap-1 min-w-0">
                  {#if stackLogin.user}
                    <div class="flex items-center gap-2 text-sm">
                      <span class="text-fjord-fg-dim w-16 shrink-0">User</span>
                      <span class="font-mono text-fjord-fg-body truncate">{stackLogin.user}</span>
                      <button
                        type="button"
                        on:click={async () => {
                          if (await copyText(stackLogin?.user ?? '')) toast('User copied', { kind: 'success', timeout: 1500 });
                        }}
                        title="Copy"
                        aria-label="Copy the user name"
                        class="text-fjord-fg-dim hover:text-fjord-fg shrink-0"><Icon name="copy" size={13} /></button
                      >
                    </div>
                  {/if}
                  {#if stackLogin.password}
                    <div class="flex items-center gap-2 text-sm">
                      <span class="text-fjord-fg-dim w-16 shrink-0">Password</span>
                      <span class="font-mono text-fjord-fg-body truncate">{stackLoginPasswordShown ? stackLogin.password : '••••••••••'}</span>
                      <button
                        type="button"
                        on:click={() => (stackLoginPasswordShown = !stackLoginPasswordShown)}
                        title={stackLoginPasswordShown ? 'Hide' : 'Show'}
                        aria-label={stackLoginPasswordShown ? 'Hide password' : 'Show password'}
                        class="text-fjord-fg-dim hover:text-fjord-fg shrink-0"><Icon name={stackLoginPasswordShown ? 'eye-off' : 'eye'} size={13} /></button
                      >
                      <button
                        type="button"
                        on:click={async () => {
                          if (await copyText(stackLogin?.password ?? '')) toast('Password copied', { kind: 'success', timeout: 1500 });
                        }}
                        title="Copy"
                        aria-label="Copy the password"
                        class="text-fjord-fg-dim hover:text-fjord-fg shrink-0"><Icon name="copy" size={13} /></button
                      >
                    </div>
                  {/if}
                  {#if stackLogin.default}
                    <span class="text-xs text-fjord-warning">The app's default login, the same everywhere it is installed: change it in the app.</span>
                  {/if}
                  {#if stackLogin.note}
                    <span class="text-xs text-fjord-fg-dim">{stackLogin.note}</span>
                  {/if}
                </div>
                <button
                  type="button"
                  disabled={stackLoginBusy}
                  on:click={() => void setStackLoginDismissed(!stackLogin?.dismissed).catch(() => {})}
                  class="shrink-0 text-xs px-2.5 py-1 rounded-lg border border-fjord-border text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-border-hover transition-colors disabled:opacity-40"
                >{stackLogin.dismissed ? 'Show banner' : 'Hide banner'}</button>
              </div>
            {/if}
            <label for="stack-group" class="text-fjord-fg-muted">Group</label>
            <div>
              <input
                id="stack-group"
                list="fjord-groups"
                value={stack.state?.group ?? ''}
                on:change={(e) => onSetStackGroup(stack.name, e.currentTarget.value)}
                placeholder="None"
                class="w-full sm:w-56 bg-fjord-inset border border-fjord-border rounded-lg px-2.5 py-1 text-sm text-fjord-fg-body placeholder:text-fjord-fg-faint focus:outline-none focus:border-fjord-accent"
              />
              <datalist id="fjord-groups">
                {#each existingGroups as g}<option value={g}></option>{/each}
              </datalist>
            </div>
            <span class="text-fjord-fg-muted">Icon</span>
            <div class="flex items-center gap-3">
              <div class="w-8 h-8 rounded-lg overflow-hidden border border-fjord-border flex items-center justify-center shrink-0 {stackIconUrl && !iconLoadFailed ? 'icon-plate' : ''}">
                {#if stackIconUrl && !iconLoadFailed}
                  <img
                    src={stackIconUrl}
                    alt=""
                    draggable="false"
                    on:error={() => (iconLoadFailed = true)}
                    class="w-6 h-6 object-contain"
                  />
                {:else}
                  <span
                    class="w-full h-full flex items-center justify-center text-sm font-bold text-white"
                    style="background:{tile(label(stack))}"
                  >{initial(label(stack))}</span>
                {/if}
              </div>
              <button
                type="button"
                on:click={() => (iconPickerOpen = true)}
                class="px-3 py-1 rounded-lg text-sm font-medium bg-fjord-border hover:bg-fjord-accent hover:text-white transition-colors"
              >Change…</button>
              {#if stack.icon}
                <button
                  type="button"
                  on:click={resetStackIcon}
                  disabled={resettingIcon}
                  class="px-2.5 py-1 rounded-lg text-sm text-fjord-fg-muted hover:text-fjord-fg transition-colors disabled:opacity-40"
                >Reset</button>
              {/if}
            </div>
          </div>
          {/key}
        </div>
      {:else}
        <div class="pt-4 overflow-y-auto h-full">
          {#if !stack.compose && !stack.director && !stack.dir}
            <!-- The optimistic placeholder the install flow puts up: no
                 compose yet, so every answer here would be a guess. -->
            <div class="flex items-center gap-2 text-sm text-fjord-fg-muted">
              <Spinner size={14} />
              Still installing; this fills in as soon as the stack is written.
            </div>
          {:else}
          <!-- Answers given at install, not status: here with the
               services they decided, not as chips in the header. -->
          {#if Object.keys(stack.state?.choices ?? {}).length}
            <p class="text-xs text-fjord-fg-dim mb-3">
              Chosen at install: {Object.entries(stack.state?.choices ?? {})
                .map(([c, o]) => `${c.replace(/_/g, ' ')} ${o}`)
                .join(' · ')}
            </p>
          {/if}
          {#key stack.name}
            <ServiceResources
              services={stack.services ?? []}
              {hostOS}
              persistentJail={isPersistentJail}
              iconOf={(image) => serviceIcon($imageIcons, image)}
              oneBridgePerService={(stack.state?.engine || stack.engine || defaultEngine) === 'appjail'}
              bridgeAlone={(stack.state?.engine || stack.engine || defaultEngine) === 'appjail'}
              updates={svcUpdates}
              rollbacks={updateInfo?.rollback ?? {}}
              pinned={svcPinned}
              held={stack.state?.auto_hold ?? {}}
              on:openUpdate={() => openUpdatePanel(stack.name)}
              on:rollback={(e) => onRollback(stack.name, e.detail)}
              on:unpin={(e) => onUnpin(stack.name, e.detail)}
              versionable={!isPersistentJail && (!stack.director || (!!updateInfo?.pinServices && !!stack.compose?.trim()))}
              on:version={(e) =>
                (changeVersion = {
                  name: stack.name,
                  service: e.detail.service,
                  image: e.detail.image,
                  suggest: svcUpdates[e.detail.service]?.newTag,
                })}
              {networks}
              {unsupportedModes}
              stackName={stack.name}
              bind:edits={svcNets}
              {canUseVolumes}
              {namedVolumes}
              {folderSets}
              bind:addSource
              {addingTo}
              on:change={() => (svcNets = svcNets)}
              on:unmount={(e) => removeMount(e.detail)}
              on:add={(e) => addMount(e.detail)}
              on:remote={(e) => addRemoteMount(e.detail)}
              on:folderset={(e) => addFolderSet(e.detail.service, e.detail.id, e.detail.dest, e.detail.readOnly, e.detail.options)}
              on:mountoptions={(e) => setMountOptions(e.detail)}
              on:browse={() => (pickingMount = true)}
              on:openAdd={(e) => { addingTo = e.detail; addSource = ''; }}
              on:closeAdd={() => { addingTo = ''; addSource = ''; }}
            />
          {/key}
          {/if}
        </div>
      {/if}
    </div>
  </div>

  {#if isDraft}
    <div class="pt-3 border-t border-fjord-border flex flex-wrap items-center justify-between gap-3">
      <div class="flex items-center gap-2.5" data-draft-start-after-create>
        <Switch bind:checked={draftStartAfterCreate} label="Start after creating" />
        <span class="text-sm text-fjord-fg-body">Start after creating</span>
      </div>
      <div class="flex items-center gap-2 ml-auto">
        {#if isDirty}
          <button
            type="button"
            on:click={revert}
            title="Discard unsaved changes and restore the starter file"
            class="text-fjord-fg-muted hover:text-fjord-fg text-sm font-medium py-2 px-3 rounded-lg border border-fjord-border hover:border-fjord-accent/40 transition-colors"
            >Revert</button
          >
        {/if}
        <button
          type="button"
          on:click={onCancelDraft}
          class="px-4 py-2 rounded-lg text-sm font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors"
        >Cancel</button>
        <button
          type="button"
          on:click={saveCurrent}
          disabled={saving || !draftNameValid || draftNameTaken}
          class="px-5 py-2 rounded-lg text-sm font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50"
        >{saving ? 'Creating…' : (draftStartAfterCreate ? 'Create stack' : 'Create stopped')}</button>
      </div>
    </div>
  {:else}
  <BottomDrawer
    bind:this={drawer}
    {stack}
    {hostOS}
    bind:open={drawerOpen}
    bind:tab={drawerTab}
    bind:dock={drawerDock}
    bind:maximized={drawerMaximized}
    bind:activeShellCount
    bind:outputLogs={logs[stack.name]}
    {termStatus}
    statusMessage={execMessage[stack.name] || ''}
    on:dragmove={(e) => updateDragPreview(e.detail.clientX, e.detail.clientY)}
    on:dragend={(e) => commitDragDrop(e.detail.clientX, e.detail.clientY)}
    on:dragcancel={() => (dragPreviewDock = null)}
  />
  {/if}
  </div>
  </div>
</div>

{#if varPop}
  <!-- Set one variable right where its label is -->
  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
  <div class="fixed inset-0 z-40" on:click={() => (varPop = null)}></div>
  <div
    class="fixed z-50 w-72 p-3 rounded-lg bg-fjord-card border border-fjord-border shadow-xl text-sm"
    style="left: {Math.min(varPop.x, window.innerWidth - 300)}px; top: {varPop.y}px"
  >
    <label class="block text-xs text-fjord-fg-secondary mb-1" for="varpop-input"
      ><span class="font-mono">{varPop.name}</span> in .env</label
    >
    <!-- svelte-ignore a11y-autofocus -->
    <input
      id="varpop-input"
      autofocus
      type={isSecret(varPop.name) ? 'password' : 'text'}
      bind:value={varPop.value}
      on:keydown={(e) => {
        if (e.key === 'Enter' && varPop) {
          setStackVar(varPop.name, varPop.value);
          varPop = null;
        } else if (e.key === 'Escape') varPop = null;
      }}
      class="w-full bg-fjord-inset border border-fjord-border rounded-md px-2 py-1.5 font-mono text-xs text-fjord-fg-body"
    />
    <div class="flex justify-end gap-2 mt-2">
      <button on:click={() => (varPop = null)} class="px-2.5 py-1 rounded-lg text-xs text-fjord-fg-muted hover:text-fjord-fg">Cancel</button>
      <button
        on:click={() => {
          if (varPop) setStackVar(varPop.name, varPop.value);
          varPop = null;
        }}
        class="px-2.5 py-1 rounded-lg text-xs font-medium bg-fjord-accent text-white hover:bg-fjord-accent-hover">Set</button
      >
    </div>
  </div>
{/if}
{#if changeVersion}
  <ChangeVersionModal
    name={changeVersion.service ? `${changeVersion.name} · ${changeVersion.service}` : changeVersion.name}
    image={changeVersion.image}
    suggestTag={changeVersion.suggest ?? ''}
    appId={stack.state?.origin?.app_id ?? ''}
    engine={stack.state?.engine || stack.engine || ''}
    on:apply={(e) => {
      if (changeVersion) onApplyVersion(changeVersion, e.detail.tag, e.detail.pin);
      changeVersion = null;
    }}
    on:close={() => (changeVersion = null)}
  />
{/if}

{#if iconPickerOpen}
  {#if isDraft}
    <IconPickerModal
      stackName={cleanDraftName || stack.name}
      stackDisplayName={draftName.trim() || stack.name}
      hasCustomIcon={!!pendingDraftIcon}
      deferSave={true}
      on:picked={(e) => {
        pendingDraftIcon = e.detail;
        iconPickerOpen = false;
      }}
      on:close={() => (iconPickerOpen = false)}
    />
  {:else}
    <IconPickerModal
      stackName={stack.name}
      stackDisplayName={label(stack)}
      hasCustomIcon={!!stack.icon}
      catalogAppId={stack.state?.origin?.app_id ?? ''}
      catalogOrigin={stack.state?.origin?.catalog ?? ''}
      on:saved={handleIconSaved}
      on:close={() => (iconPickerOpen = false)}
    />
  {/if}
{/if}

{#if pickingMount}
  <DirPicker
    start={addSource || '/containers'}
    on:select={(e) => { addSource = e.detail; pickingMount = false; }}
    on:close={() => (pickingMount = false)}
  />
{/if}

{#if pendingRootfsConfirm}
  <ConfirmDialog
    title="Replace rootfs snapshots?"
    message="Applying these changes recreates the container layer. Files inside / stay intact, but earlier rootfs snapshots (including pinned ones) will be replaced by a fresh restore point."
    confirmLabel={pendingRootfsConfirm.kind === 'save-and-apply' ? 'Save & Apply' : 'Apply Changes'}
    danger={true}
    on:confirm={confirmRootfsRecreate}
    on:cancel={() => (pendingRootfsConfirm = null)}
  />
{/if}
