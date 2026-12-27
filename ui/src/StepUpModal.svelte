<script lang="ts">
  import { onMount, tick } from 'svelte';
  import Icon from './Icon.svelte';
  import { auth, postJSON, stepUpPrompt, type StepUpPrompt } from './auth';

  let password = '';
  let busy = false;
  let error = '';
  let inputEl: HTMLInputElement | null = null;
  let activePrompt: StepUpPrompt | null = null;
  let prevFocus: HTMLElement | null = null;

  function restoreFocus() {
    const target = prevFocus;
    prevFocus = null;
    if (target && typeof target.focus === 'function') {
      tick().then(() => {
        if (target.isConnected) target.focus();
      });
    }
  }

  $: if ($stepUpPrompt !== activePrompt) {
    const wasOpen = activePrompt !== null;
    activePrompt = $stepUpPrompt;
    if (activePrompt) {
      if (!wasOpen && typeof document !== 'undefined') {
        prevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      }
      password = '';
      error = '';
      busy = false;
      tick().then(() => inputEl?.focus());
    } else if (wasOpen) {
      restoreFocus();
    }
  }

  function cancel() {
    if (busy || !$stepUpPrompt) return;
    const p = $stepUpPrompt;
    stepUpPrompt.set(null);
    p.resolve(false);
  }

  async function submit() {
    if (busy || !$stepUpPrompt) return;
    error = '';
    busy = true;
    const r = await postJSON('/api/auth/step-up', { password });
    busy = false;
    if (r.status === 401) {
      prevFocus = null;
      const p = $stepUpPrompt;
      stepUpPrompt.set(null);
      auth.update((s) => (s && s !== 'unreachable' ? { ...s, signedIn: false } : s));
      p?.resolve(false);
      return;
    }
    if (!r.ok) {
      error = r.error || `fjord answered ${r.status}`;
      password = '';
      await tick();
      inputEl?.focus();
      return;
    }
    const p = $stepUpPrompt;
    stepUpPrompt.set(null);
    p?.resolve(true);
  }

  onMount(() => {
    const onKeydown = (e: KeyboardEvent) => {
      if ($stepUpPrompt && e.key === 'Escape') {
        e.preventDefault();
        e.stopImmediatePropagation();
        cancel();
      }
    };
    window.addEventListener('keydown', onKeydown, true);
    return () => window.removeEventListener('keydown', onKeydown, true);
  });
</script>

{#if $stepUpPrompt}
  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
  <div
    class="fixed inset-0 z-[60] bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto p-4"
    on:click|self={cancel}
    role="dialog"
    aria-modal="true"
    aria-labelledby="stepup-title"
    tabindex="-1"
  >
    <form
      on:submit|preventDefault={submit}
      class="w-full max-w-sm bg-fjord-card border border-fjord-border rounded-xl p-6 shadow-2xl"
    >
      <div class="flex items-center gap-3 mb-4">
        <div class="w-9 h-9 rounded-xl bg-fjord-accent/15 border border-fjord-accent/30 flex items-center justify-center text-fjord-accent shrink-0">
          <Icon name="shield" size={18} />
        </div>
        <div class="min-w-0">
          <h3 id="stepup-title" class="text-base font-bold text-fjord-fg">Confirm your password</h3>
          <p class="text-xs text-fjord-fg-dim max-w-prose">
            {$stepUpPrompt.reason || 'Confirm your password to continue.'}
          </p>
        </div>
      </div>

      <label class="block text-sm text-fjord-fg-secondary mb-1" for="stepup-password">Password</label>
      <!-- svelte-ignore a11y-autofocus -->
      <input
        id="stepup-password"
        bind:this={inputEl}
        bind:value={password}
        type="password"
        autocomplete="current-password"
        autofocus
        required
        class="w-full mb-4 bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-sm text-fjord-fg-body focus:outline-none focus:border-fjord-accent"
      />

      {#if error}
        <p class="text-sm text-fjord-danger mb-4" role="alert">{error}</p>
      {/if}

      <div class="flex flex-wrap items-center justify-between gap-3">
        <a
          href="#/settings/account"
          on:click={(e) => {
            if (busy) {
              e.preventDefault();
              return;
            }
            cancel();
          }}
          class="min-w-0 text-xs text-fjord-fg-dim hover:text-fjord-accent transition-colors"
        >Turn off in Settings → Account</a>
        <div class="flex items-center gap-3 ml-auto shrink-0">
          <button
            type="button"
            on:click={cancel}
            disabled={busy}
            class="px-4 py-2 rounded-md text-sm font-medium text-fjord-fg-secondary hover:bg-fjord-border transition-colors disabled:opacity-50"
          >Cancel</button>
          <button
            type="submit"
            disabled={busy || !password}
            class="bg-fjord-accent hover:bg-fjord-accent-hover text-white text-sm font-medium py-2 px-4 rounded-lg disabled:opacity-50"
          >{busy ? 'Confirming…' : 'Confirm'}</button>
        </div>
      </div>
    </form>
  </div>
{/if}
