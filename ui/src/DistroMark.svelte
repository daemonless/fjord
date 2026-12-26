<script lang="ts">
  import { DISTRO_PATHS } from './distroPaths';
  import type { JailDistro } from './jailDistro';

  export let distro: JailDistro;
  export let size = 44;
  export let tile = true;
  export let rounded = 'rounded-lg';

  $: glyphSize = tile ? Math.max(11, Math.round(size * 0.58)) : size;
</script>

{#if tile}
  <span
    class="distro-mark inline-flex items-center justify-center shrink-0 {rounded}"
    title={distro.subtitle}
    style="width:{size}px;height:{size}px;background:{distro.color}1c;border:1px solid {distro.color}47;--dm-dark:{distro.darkFg};--dm-light:{distro.color};"
  >
    <svg
      viewBox="0 0 24 24"
      width={glyphSize}
      height={glyphSize}
      fill="currentColor"
      aria-hidden="true"
      class="shrink-0"
    >
      <path d={DISTRO_PATHS[distro.id]} />
    </svg>
  </span>
{:else}
  <span
    class="distro-mark inline-flex items-center justify-center shrink-0"
    title={distro.label}
    style="width:{size}px;height:{size}px;--dm-dark:{distro.darkFg};--dm-light:{distro.color};"
  >
    <svg
      viewBox="0 0 24 24"
      width={size}
      height={size}
      fill="currentColor"
      aria-hidden="true"
      class="shrink-0"
    >
      <path d={DISTRO_PATHS[distro.id]} />
    </svg>
  </span>
{/if}

<style>
  .distro-mark {
    color: var(--dm-dark);
  }
  :global(:root[data-theme='light']) .distro-mark {
    color: var(--dm-light);
  }
</style>
