// Safe, dependency-free parser for catalog x-fjord.info.notes Markdown.
// Produces structured blocks and inline spans so Svelte renders them via
// normal DOM nodes without {@html}.

export type NoteSpan =
  | { kind: 'text'; text: string }
  | { kind: 'code'; text: string }
  | { kind: 'strong'; text: string }
  | { kind: 'link'; text: string; href: string };

export type NoteBlock =
  | { kind: 'heading'; level: number; spans: NoteSpan[] }
  | { kind: 'paragraph'; spans: NoteSpan[] }
  | { kind: 'list'; items: NoteSpan[][] }
  | { kind: 'code'; lang?: string; text: string };

const SAFE_URL = /^https?:\/\/\S+$/i;

export function parseInline(text: string): NoteSpan[] {
  const spans: NoteSpan[] = [];
  const re = /`([^`]+)`|\*\*([^*]+)\*\*|\[([^\]]+)\]\(([^)\s]+)\)/g;
  let last = 0;
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    if (m.index > last) {
      spans.push({ kind: 'text', text: text.slice(last, m.index) });
    }
    if (m[1] !== undefined) {
      spans.push({ kind: 'code', text: m[1] });
    } else if (m[2] !== undefined) {
      spans.push({ kind: 'strong', text: m[2] });
    } else if (m[3] !== undefined && m[4] !== undefined) {
      if (SAFE_URL.test(m[4])) {
        spans.push({ kind: 'link', text: m[3], href: m[4] });
      } else {
        spans.push({ kind: 'text', text: m[3] });
      }
    }
    last = re.lastIndex;
  }
  if (last < text.length) {
    spans.push({ kind: 'text', text: text.slice(last) });
  }
  return spans;
}

export function parseMarkdownNotes(src: string): NoteBlock[] {
  const blocks: NoteBlock[] = [];
  const lines = src.replace(/\r\n?/g, '\n').split('\n');
  let i = 0;

  while (i < lines.length) {
    const line = lines[i];
    const trimmed = line.trim();
    if (!trimmed) {
      i++;
      continue;
    }

    if (trimmed.startsWith('```')) {
      const lang = trimmed.slice(3).trim() || undefined;
      const codeLines: string[] = [];
      i++;
      while (i < lines.length && !lines[i].trim().startsWith('```')) {
        codeLines.push(lines[i]);
        i++;
      }
      if (i < lines.length) i++;
      blocks.push(lang ? { kind: 'code', lang, text: codeLines.join('\n') } : { kind: 'code', text: codeLines.join('\n') });
      continue;
    }

    const heading = /^(#{1,4})\s+(.*)$/.exec(trimmed);
    if (heading) {
      blocks.push({ kind: 'heading', level: heading[1].length, spans: parseInline(heading[2].trim()) });
      i++;
      continue;
    }

    if (/^[-*]\s+/.test(trimmed)) {
      const items: NoteSpan[][] = [];
      while (i < lines.length && /^[-*]\s+/.test(lines[i].trim())) {
        items.push(parseInline(lines[i].trim().replace(/^[-*]\s+/, '')));
        i++;
      }
      blocks.push({ kind: 'list', items });
      continue;
    }

    const para: string[] = [];
    while (
      i < lines.length &&
      lines[i].trim() !== '' &&
      !lines[i].trim().startsWith('```') &&
      !/^#{1,4}\s+/.test(lines[i].trim()) &&
      !/^[-*]\s+/.test(lines[i].trim())
    ) {
      para.push(lines[i].trim());
      i++;
    }
    blocks.push({ kind: 'paragraph', spans: parseInline(para.join(' ')) });
  }

  return blocks;
}

function spansText(spans: NoteSpan[]): string {
  return spans.map((s) => s.text).join('').trim();
}

// notesTeaser extracts a concise single-line summary for the collapsed banner
// in the Install Wizard from the first heading or first paragraph.
export function notesTeaser(blocks: NoteBlock[]): string {
  for (const b of blocks) {
    let raw = '';
    if (b.kind === 'heading') {
      raw = spansText(b.spans);
    } else if (b.kind === 'paragraph') {
      raw = spansText(b.spans);
    }
    if (!raw) continue;
    // Strip MkDocs admonitions (`!!! warning "Title"`) or blockquote prefixes (`> `).
    const admon = /^!!!\s+\w+(?:\s+"([^"]+)")?/.exec(raw);
    if (admon) {
      raw = admon[1] || raw.replace(/^!!!\s+\w+\s*/, '');
    }
    raw = raw.replace(/^>\s*/, '').trim();
    if (!raw) continue;
    if (b.kind === 'paragraph') {
      const dot = raw.indexOf('. ');
      if (dot > 0 && dot <= 90) raw = raw.slice(0, dot + 1);
    }
    if (raw.length > 96) {
      raw = raw.slice(0, 93).trimEnd() + '…';
    }
    return raw;
  }
  return '';
}
