import { describe, expect, it } from 'vitest';
import { notesTeaser, parseInline, parseMarkdownNotes } from './markdownNotes';

describe('parseMarkdownNotes', () => {
  it('parses headings, paragraphs, bullet lists, and fenced code blocks with language', () => {
    const md = [
      '## Networking',
      '',
      'Use `network_mode: host` on **localhost**.',
      '',
      '- First item with [docs](https://daemonless.io/docs)',
      '* Second item',
      '',
      '```yaml',
      'network_mode: host',
      '```',
    ].join('\n');

    const blocks = parseMarkdownNotes(md);
    expect(blocks).toEqual([
      { kind: 'heading', level: 2, spans: [{ kind: 'text', text: 'Networking' }] },
      {
        kind: 'paragraph',
        spans: [
          { kind: 'text', text: 'Use ' },
          { kind: 'code', text: 'network_mode: host' },
          { kind: 'text', text: ' on ' },
          { kind: 'strong', text: 'localhost' },
          { kind: 'text', text: '.' },
        ],
      },
      {
        kind: 'list',
        items: [
          [
            { kind: 'text', text: 'First item with ' },
            { kind: 'link', text: 'docs', href: 'https://daemonless.io/docs' },
          ],
          [{ kind: 'text', text: 'Second item' }],
        ],
      },
      { kind: 'code', lang: 'yaml', text: 'network_mode: host' },
    ]);
  });

  it('downgrades non-http(s) links to plain text', () => {
    expect(parseInline('[click](javascript:void0)')).toEqual([{ kind: 'text', text: 'click' }]);
    expect(parseInline('[click](javascript:alert(1))').every((s) => s.kind === 'text')).toBe(true);
  });

  it('extracts a clean teaser from heading, paragraph, or MkDocs admonition', () => {
    expect(notesTeaser(parseMarkdownNotes('## Custom plugins on the fly (`CADDY_PLUGINS`)\n\nDetails.'))).toBe(
      'Custom plugins on the fly (CADDY_PLUGINS)',
    );
    expect(notesTeaser(parseMarkdownNotes('First start runs migrations. Second sentence.'))).toBe(
      'First start runs migrations.',
    );
    expect(notesTeaser(parseMarkdownNotes('!!! warning "Work in Progress"'))).toBe('Work in Progress');
  });
});
