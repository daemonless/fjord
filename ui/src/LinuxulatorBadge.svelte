<script lang="ts">
  export let compact = false;

  const tooltip =
    'Runs via Linuxulator syscall translation. Userland Linux apps work well; images that require PID 1 (such as s6-overlay or systemd) or Linux-kernel features like io_uring, eBPF, container-internal iptables/nftables, or Docker-in-Docker require a Linux VM.';
</script>

<span
  title={tooltip}
  data-linuxulator-badge
  class={compact
    ? 'shrink-0 inline-block text-[10px] font-medium px-1.5 py-0.5 rounded bg-fjord-bg border border-fjord-border text-fjord-fg-muted'
    : 'shrink-0 inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-medium bg-fjord-bg border border-fjord-border text-fjord-fg-muted'}
>Linuxulator</span>
