<script lang="ts">
  import { createEventDispatcher } from 'svelte';
  import Banner from './Banner.svelte';
  import FixSnippet from './FixSnippet.svelte';
  import Spinner from './Spinner.svelte';
  import { toast } from './toast';
  import { browserZone } from './setupPlan';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';
  import { browserOnHost, loadSnoozed, SNOOZE_KEY, SNOOZE_MS, visibleConditions, type Condition } from './conditions';
  import { cancelJob, dismissJob, jobPercent, jobStepLine, jobsStore, type BgJob } from './jobs';
  import { buildGlobalBannerQueue, isCleanDoneJob, pickActiveBanner, type QueueEntry } from './bannerQueue';

  export let conditions: Condition[] = [];
  export let currentView = 'stacks';
  export let systemTab = 'checks';
  export let selectedStack: string | null = null;
  export let stackNames: string[] = [];
  export let onOpenStack: (name: string, pane?: 'output' | 'logs') => void = () => {};
  export let onOpenHistory: () => void = () => {};

  const dispatch = createEventDispatcher<{ changed: void }>();

  let snoozed: Record<string, number> =
    typeof localStorage !== 'undefined' ? loadSnoozed(localStorage.getItem(SNOOZE_KEY), Date.now()) : {};
  let selectedId: string | null = null;
  let openSteps: Record<string, boolean> = {};
  let openJobs: Record<string, boolean> = {};
  let overflowOpen = false;
  let fixing: Record<string, boolean> = {};
  let fixOutput: Record<string, string> = {};
  let fixError: Record<string, string> = {};
  let stoppingIds: Record<string, boolean> = {};

  // Track jobs observed while running so a clean finish emits a single toast
  // and clears instead of camping across every page.
  const seenRunning = new Set<string>();
  const toastedDone = new Set<string>();

  $: {
    for (const j of $jobsStore) {
      if (j.status === 'running') {
        seenRunning.add(j.id);
      } else if (seenRunning.has(j.id) && isCleanDoneJob(j) && !toastedDone.has(j.id)) {
        seenRunning.delete(j.id);
        toastedDone.add(j.id);
        const msg = j.summary ? `${j.title}: ${j.summary}` : `${j.title} finished.`;
        toast(msg, {
          kind: 'success',
          actionLabel: 'History',
          timeout: 8000,
          onAction: onOpenHistory,
        });
        dismissJob(j.id);
      }
    }
  }

  $: knownStacks = new Set(stackNames);
  $: activeConditions = visibleConditions(conditions, snoozed, Date.now(), browserOnHost(location.hostname));
  $: queue = buildGlobalBannerQueue({
    conditions: activeConditions,
    jobs: $jobsStore,
    currentView,
    systemTab,
    selectedStack,
  });
  $: if (selectedId && !queue.some((q) => q.id === selectedId)) {
    selectedId = null;
  }
  $: active = pickActiveBanner(queue, selectedId);
  $: queueEntries = queue.map((q): QueueEntry => ({
    id: q.id,
    title: q.title,
    tone: q.tone,
    subtitle: q.kind === 'job' ? jobStepLine(q.job) : q.condition.detail || '',
  }));

  function snooze(id: string) {
    overflowOpen = false;
    snoozed = { ...snoozed, [id]: Date.now() + SNOOZE_MS };
    try {
      localStorage.setItem(SNOOZE_KEY, JSON.stringify(snoozed));
    } catch {}
  }

  async function mute(c: Condition) {
    overflowOpen = false;
    try {
      const res = await fetch('/api/conditions/mute', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id: c.id, muted: true }),
      });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      toast('Turned off. System can turn it back on.', { kind: 'success' });
      dispatch('changed');
    } catch (e: any) {
      toast(`Could not turn it off: ${e?.message || 'fjordd did not answer'}`, { kind: 'error' });
    }
  }

  async function runFix(c: Condition) {
    fixing = { ...fixing, [c.id]: true };
    fixError = { ...fixError, [c.id]: '' };
    try {
      const res = await fetchWithStepUp(
        '/api/conditions/fix',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ id: c.id, timezone: browserZone() }),
        },
        'Confirm your password to apply this host fix.',
      );
      if (!res.ok) {
        const raw = (await res.text()).trim();
        if (isStepUpCancelled(res.status, raw)) return;
        let data: any = {};
        try { data = JSON.parse(raw); } catch {}
        if (data.output) fixOutput = { ...fixOutput, [c.id]: data.output };
        const why = data.error || data.detail || raw || `HTTP ${res.status}`;
        fixError = { ...fixError, [c.id]: why };
        openSteps = { ...openSteps, [c.id]: true };
        toast(`Could not fix: ${why}`, { kind: 'error' });
        dispatch('changed');
        return;
      }
      const data = await res.json().catch(() => ({}));
      if (data.output) fixOutput = { ...fixOutput, [c.id]: data.output };
      if (data.fixed) {
        toast(`Fixed: ${c.title}`, { kind: 'success' });
        dispatch('changed');
      } else {
        const why = data.error || data.detail || `HTTP ${res.status}`;
        fixError = { ...fixError, [c.id]: why };
        openSteps = { ...openSteps, [c.id]: true };
        toast(`Could not fix: ${why}`, { kind: 'error' });
        dispatch('changed');
      }
    } catch (e: any) {
      const why = e?.message || 'fjordd did not answer';
      fixError = { ...fixError, [c.id]: why };
      openSteps = { ...openSteps, [c.id]: true };
      toast(`Could not fix: ${why}`, { kind: 'error' });
    } finally {
      fixing = { ...fixing, [c.id]: false };
    }
  }

  async function onStop(id: string) {
    stoppingIds = { ...stoppingIds, [id]: true };
    await cancelJob(id);
    stoppingIds = { ...stoppingIds, [id]: false };
  }

  function jobMeta(job: BgJob): string {
    const parts: string[] = [];
    if (job.total > 0 && job.status !== 'stopped') {
      const n = job.status === 'running' ? Math.min(job.done + 1, job.total) : job.done;
      parts.push(`${n} of ${job.total}`);
    }
    const pct = jobPercent(job);
    if (pct !== null && job.status === 'running') parts.push(`${pct}%`);
    return parts.join(' · ');
  }

  function itemBadge(status: string): { label: string; cls: string } {
    switch (status) {
      case 'done':
        return { label: 'Done', cls: 'text-fjord-success' };
      case 'running':
        return { label: 'Running', cls: 'text-fjord-accent font-medium' };
      case 'failed':
        return { label: 'Failed', cls: 'text-fjord-danger font-medium' };
      case 'skipped':
        return { label: 'Skipped', cls: 'text-fjord-fg-muted' };
      default:
        return { label: 'Queued', cls: 'text-fjord-fg-dim' };
    }
  }
</script>

{#if active}
  <div
    class="shrink-0 border-b border-fjord-border bg-fjord-bg/95 px-4 md:pl-6 md:pr-14 py-2 z-20"
    data-global-banner
    data-jobs-banner={active.kind === 'job' ? '' : undefined}
  >
    {#if active.kind === 'condition'}
      {@const c = active.condition}
      <Banner
        compact
        tone={active.tone}
        icon="alert"
        role={c.severity === 'critical' ? 'alert' : 'status'}
        title={c.title}
        detail={c.detail || ''}
        detailsLabel={c.fix || fixError[c.id] ? 'Steps' : ''}
        detailsOpen={!!openSteps[c.id]}
        hasOverflow={true}
        {overflowOpen}
        queue={queueEntries}
        activeId={active.id}
        data-condition-card={c.id}
        on:toggleDetails={() => (openSteps = { ...openSteps, [c.id]: !openSteps[c.id] })}
        on:toggleOverflow={() => (overflowOpen = !overflowOpen)}
        on:selectQueue={(e) => {
          overflowOpen = false;
          selectedId = e.detail;
        }}
      >
        <svelte:fragment slot="actions">
          {#if c.installable}
            <button
              type="button"
              on:click={() => runFix(c)}
              disabled={!!fixing[c.id]}
              class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-60"
            >
              {#if fixing[c.id]}<Spinner size={12} /> Working…{:else}{c.action || 'Fix'}{/if}
            </button>
          {:else if c.id === 'app-data-zfs'}
            <button
              type="button"
              on:click={() => (location.hash = '#/settings/storage')}
              class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-card hover:bg-fjord-border border border-fjord-border text-fjord-fg-body"
            >Storage settings</button>
          {/if}
        </svelte:fragment>

        <svelte:fragment slot="overflow">
          {#if c.severity !== 'critical'}
            <button
              type="button"
              on:click={() => snooze(c.id)}
              class="w-full text-left px-2.5 py-1.5 rounded-md text-xs text-fjord-fg-body hover:bg-fjord-border/40 transition-colors"
            >
              <span class="block font-medium text-fjord-fg">Remind tomorrow</span>
              <span class="block text-[11px] text-fjord-fg-muted">Hide for 24 hours in this browser</span>
            </button>
          {/if}
          <button
            type="button"
            data-mute={c.id}
            on:click={() => mute(c)}
            class="w-full text-left px-2.5 py-1.5 rounded-md text-xs text-fjord-fg-body hover:bg-fjord-border/40 transition-colors"
          >
            <span class="block font-medium text-fjord-fg">Don't show again</span>
            <span class="block text-[11px] text-fjord-fg-muted">Turn back on anytime in System</span>
          </button>
        </svelte:fragment>

        <svelte:fragment slot="details">
          <div class="space-y-1.5">
            {#if fixError[c.id]}
              <div class="text-xs text-fjord-danger">Still not passing: {fixError[c.id]}</div>
            {/if}
            {#if c.why}
              <p class="text-xs text-fjord-fg-dim max-w-prose">{c.why}</p>
            {/if}
            {#if fixOutput[c.id]}
              <pre class="bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-[11px] font-mono text-fjord-fg-secondary overflow-x-auto whitespace-pre-wrap">{fixOutput[c.id].trim()}</pre>
            {/if}
            {#if c.fix}
              <FixSnippet fix={c.fix} />
            {/if}
          </div>
        </svelte:fragment>
      </Banner>
    {:else}
      {@const job = active.job}
      {@const items = job.items || []}
      <Banner
        compact
        tone={active.tone}
        icon={job.status === 'failed' ? 'alert' : job.status === 'stopped' ? 'alert' : 'check'}
        busy={job.status === 'running'}
        role={job.status === 'failed' ? 'alert' : 'status'}
        title={job.title}
        meta={jobMeta(job)}
        detail={jobStepLine(job)}
        progress={job.status === 'running' ? jobPercent(job) : undefined}
        detailsLabel={items.length > 0 ? 'Details' : ''}
        detailsOpen={!!openJobs[job.id]}
        queue={queueEntries}
        activeId={active.id}
        data-job-card={job.kind}
        on:toggleDetails={() => (openJobs = { ...openJobs, [job.id]: !openJobs[job.id] })}
        on:selectQueue={(e) => {
          overflowOpen = false;
          selectedId = e.detail;
        }}
      >
        <svelte:fragment slot="actions">
          {#if job.status === 'running' && job.cancellable}
            <button
              type="button"
              disabled={!!job.stopping || !!stoppingIds[job.id]}
              on:click={() => onStop(job.id)}
              title="Stop after the current stack finishes"
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border bg-fjord-card hover:bg-fjord-border/40 transition-colors disabled:opacity-50"
            >{job.stopping ? 'Stopping…' : 'Stop'}</button>
          {/if}
          {#if job.status !== 'running'}
            <button
              type="button"
              on:click={() => dismissJob(job.id)}
              class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-secondary hover:text-fjord-fg border border-fjord-border hover:bg-fjord-border/40 transition-colors"
            >Dismiss</button>
          {/if}
        </svelte:fragment>

        <svelte:fragment slot="details">
          {#if items.length > 0}
            <ul class="divide-y divide-fjord-border/40 max-h-48 overflow-y-auto">
              {#each items as item (item.name)}
                {@const badge = itemBadge(item.status)}
                {@const canOpen = knownStacks.has(item.name)}
                <li class="py-1 flex items-center justify-between gap-3 flex-wrap">
                  {#if canOpen}
                    <button
                      type="button"
                      on:click={() => onOpenStack(item.name)}
                      class="font-medium text-fjord-fg hover:text-fjord-accent hover:underline truncate text-left transition-colors"
                    >{item.name}</button>
                  {:else}
                    <span class="font-medium text-fjord-fg-body truncate">{item.name}</span>
                  {/if}
                  <span class="flex items-center gap-2 shrink-0 text-[11px]">
                    {#if item.detail}
                      <span class="text-fjord-fg-muted max-w-[32ch] truncate" title={item.detail}>{item.detail}</span>
                    {/if}
                    <span class={badge.cls}>{badge.label}</span>
                    {#if canOpen && item.status !== 'queued'}
                      <span class="text-fjord-border" aria-hidden="true">·</span>
                      <button
                        type="button"
                        on:click={() => onOpenStack(item.name, 'output')}
                        class="text-fjord-accent hover:underline transition-colors"
                      >Output</button>
                      <button
                        type="button"
                        on:click={() => onOpenStack(item.name, 'logs')}
                        class="text-fjord-accent hover:underline transition-colors"
                      >Logs</button>
                    {/if}
                  </span>
                </li>
              {/each}
            </ul>
          {/if}
        </svelte:fragment>
      </Banner>
    {/if}
  </div>
{/if}
