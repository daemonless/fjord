<script lang="ts">
  // "Install" next to a doctor check fjord can fix itself (the check says
  // installable): runs its installer on the host, then asks the page to check
  // again. The copyable fix stays below it for anyone who would rather.
  import { createEventDispatcher } from 'svelte';
  import { toast } from './toast';
  import Spinner from './Spinner.svelte';
  import { browserZone } from './setupPlan';
  import { fetchWithStepUp, isStepUpCancelled } from './auth';

  export let id: string;
  export let name: string;
  export let label = 'Install';
  export let busyLabel = 'Installing…';

  const dispatch = createEventDispatcher<{ installed: void }>();
  let busy = false;

  async function install() {
    busy = true;
    try {
      const res = await fetchWithStepUp(
        '/api/conditions/fix',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ id, timezone: browserZone() }),
        },
        'Confirm your password to apply this host fix.',
      );
      if (!res.ok) {
        const raw = (await res.text()).trim();
        if (isStepUpCancelled(res.status, raw)) return;
        let data: any = {};
        try { data = JSON.parse(raw); } catch {}
        throw new Error(data.error || data.detail || raw || `HTTP ${res.status}`);
      }
      const data = await res.json().catch(() => ({}));
      if (!data.fixed) {
        throw new Error(data.error || data.detail || `HTTP ${res.status}`);
      }
      toast(`${label === 'Install' ? 'Installed' : 'Done'}: ${name}`, { kind: 'success' });
      dispatch('installed');
    } catch (e: any) {
      toast(`${label === 'Install' ? 'Could not install' : 'Could not fix'} ${name}: ${e.message}`, { kind: 'error' });
      dispatch('installed');
    } finally {
      busy = false;
    }
  }
</script>

<button
  on:click={install}
  disabled={busy}
  class="shrink-0 flex items-center gap-1.5 px-2.5 py-1 rounded-lg text-xs font-medium bg-fjord-accent text-white hover:bg-fjord-accent-hover transition-colors disabled:opacity-60"
  >{#if busy}<Spinner size={12} /> {busyLabel}{:else}{label}{/if}</button
>
