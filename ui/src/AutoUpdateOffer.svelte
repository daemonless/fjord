<script lang="ts">
  // The one-time offer to existing stacks, installed before Keep up to date
  // existed: on for all of them, or not, and not asked again either way.
  // Each stack's Settings tab can still change it.
  import { onMount } from 'svelte';
  import Banner from './Banner.svelte';
  import { toast } from './toast';

  export let visible = false;

  let unasked: string[] = [];
  let start = '03:00';
  let end = '05:00';
  let busy = false;

  $: visible = unasked.length > 0;

  async function load() {
    try {
      const r = await fetch('/api/autoupdate');
      if (!r.ok) return;
      const d = await r.json();
      unasked = d.offer || [];
      start = d.start;
      end = d.end;
    } catch {
      // no offer shown
    }
  }
  onMount(load);

  async function answer(a: 'all' | 'no') {
    busy = true;
    try {
      const r = await fetch('/api/autoupdate/offer', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ answer: a }),
      });
      if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
      const n = unasked.length;
      unasked = [];
      toast(
        a === 'all'
          ? n === 1
            ? 'Your app keeps itself up to date from tonight.'
            : `All ${n} apps keep themselves up to date from tonight.`
          : "Not turned on. Each app's Settings tab can turn it on.",
        { kind: 'success' },
      );
    } catch (e: any) {
      toast(`Keep up to date: ${e.message}`, { kind: 'error' });
    } finally {
      busy = false;
    }
  }
</script>

{#if unasked.length}
  <div class="mb-3">
    <Banner tone="info" icon="update" data-autoupdate-offer>
      <div slot="body">
        <div class="font-semibold text-fjord-fg">fjord can keep your apps up to date by itself.</div>
        <div class="text-xs text-fjord-fg-secondary mt-0.5 max-w-prose">
          Each night between {start} and {end} it installs rebuilds and new minor versions, one app at a time, and rolls
          back any that fails. New major versions still wait for you.
          <a href="#/settings/maintenance" class="text-fjord-accent hover:underline">Change the time</a>
        </div>
      </div>
      <div slot="actions" class="flex items-center gap-1.5 flex-wrap">
        <button
          type="button"
          on:click={() => answer('all')}
          disabled={busy}
          class="px-2.5 py-1 rounded-md text-xs font-medium bg-fjord-card text-fjord-accent border border-fjord-accent/50 hover:bg-fjord-accent/15 transition-colors disabled:opacity-50"
          >{#if unasked.length === 1}Turn on for your app{:else}Turn on for all {unasked.length} apps{/if}</button
        >
        <button
          type="button"
          on:click={() => answer('no')}
          disabled={busy}
          class="px-2.5 py-1 rounded-md text-xs font-medium text-fjord-fg-muted hover:text-fjord-fg transition-colors disabled:opacity-50"
          >Not now</button
        >
      </div>
    </Banner>
  </div>
{/if}
