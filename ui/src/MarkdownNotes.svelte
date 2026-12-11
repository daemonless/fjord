<script lang="ts">
  import Icon from './Icon.svelte';
  import { copyText } from './clipboard';
  import { toast } from './toast';
  import type { NoteBlock } from './markdownNotes';

  export let blocks: NoteBlock[] = [];

  async function copyBlock(text: string) {
    if (await copyText(text.trimEnd() + '\n')) toast('Copied', { kind: 'success', timeout: 1500 });
    else toast('Could not copy — select the text instead', { kind: 'error' });
  }
</script>

<div class="max-w-prose space-y-3.5 text-sm leading-6 text-fjord-fg-secondary">
  {#each blocks as block}
    {#if block.kind === 'heading'}
      <h4
        class="m-0 font-semibold {block.level <= 2
          ? 'text-[15px] text-fjord-fg pt-3 first:pt-0 pb-1.5 border-b border-fjord-border/60'
          : 'text-xs uppercase tracking-wider text-fjord-fg-muted pt-1.5 first:pt-0'}"
      >
        {#each block.spans as span}
          {#if span.kind === 'code'}
            <code class="font-mono text-[12.5px] px-1.5 py-0.5 rounded bg-fjord-inset border border-fjord-border/70 text-fjord-fg-strong">{span.text}</code>
          {:else if span.kind === 'strong'}
            <strong class="font-semibold text-fjord-fg">{span.text}</strong>
          {:else if span.kind === 'link'}
            <a href={span.href} target="_blank" rel="noopener noreferrer" class="text-fjord-accent hover:underline">{span.text}</a>
          {:else}
            {span.text}
          {/if}
        {/each}
      </h4>
    {:else if block.kind === 'paragraph'}
      <p class="m-0">
        {#each block.spans as span}
          {#if span.kind === 'code'}
            <code class="font-mono text-[12.5px] px-1.5 py-0.5 rounded bg-fjord-inset border border-fjord-border/70 text-fjord-fg-strong">{span.text}</code>
          {:else if span.kind === 'strong'}
            <strong class="font-semibold text-fjord-fg">{span.text}</strong>
          {:else if span.kind === 'link'}
            <a href={span.href} target="_blank" rel="noopener noreferrer" class="text-fjord-accent hover:underline">{span.text}</a>
          {:else}
            {span.text}
          {/if}
        {/each}
      </p>
    {:else if block.kind === 'list'}
      <ul class="list-disc pl-5 space-y-1.5 m-0 marker:text-fjord-fg-dim">
        {#each block.items as item}
          <li>
            {#each item as span}
              {#if span.kind === 'code'}
                <code class="font-mono text-[12.5px] px-1.5 py-0.5 rounded bg-fjord-inset border border-fjord-border/70 text-fjord-fg-strong">{span.text}</code>
              {:else if span.kind === 'strong'}
                <strong class="font-semibold text-fjord-fg">{span.text}</strong>
              {:else if span.kind === 'link'}
                <a href={span.href} target="_blank" rel="noopener noreferrer" class="text-fjord-accent hover:underline">{span.text}</a>
              {:else}
                {span.text}
              {/if}
            {/each}
          </li>
        {/each}
      </ul>
    {:else if block.kind === 'code'}
      <div class="rounded-lg bg-fjord-inset border border-fjord-border overflow-hidden">
        <div class="px-3 py-1.5 border-b border-fjord-border/60 bg-fjord-card/40 flex items-center justify-between gap-2 text-[11px] font-mono text-fjord-fg-dim">
          <span>{block.lang || 'snippet'}</span>
          <button
            type="button"
            on:click={() => copyBlock(block.text)}
            title="Copy"
            class="flex items-center gap-1 px-1.5 py-0.5 rounded text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border transition-colors cursor-pointer"
          >
            <Icon name="copy" size={12} />
            Copy
          </button>
        </div>
        <pre class="m-0 p-3 font-mono text-xs leading-5 text-fjord-fg-body overflow-x-auto whitespace-pre">{block.text}</pre>
      </div>
    {/if}
  {/each}
</div>
