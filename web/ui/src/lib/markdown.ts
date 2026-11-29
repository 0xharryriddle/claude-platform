// Block-level markdown only: fenced code blocks and the text between them.
// Rendered as Svelte components, never as HTML, so nothing needs sanitizing.
export type Block = { kind: 'text'; text: string } | { kind: 'code'; lang: string; text: string; open: boolean };

const FENCE = /^(```|~~~)\s*([\w+#.-]*)\s*$/;

export function blocks(text: string): Block[] {
  const out: Block[] = [];
  let lines: string[] = [];
  let fence: { marker: string; lang: string } | null = null;

  const flush = (open = false) => {
    const t = lines.join('\n');
    if (fence) out.push({ kind: 'code', lang: fence.lang, text: t, open });
    else if (t.trim()) out.push({ kind: 'text', text: t.replace(/^\n+|\n+$/g, '') });
    lines = [];
  };

  for (const line of text.split('\n')) {
    const m = FENCE.exec(line);
    if (!fence && m) {
      flush();
      fence = { marker: m[1], lang: m[2] };
    } else if (fence && line.trim() === fence.marker) {
      flush();
      fence = null;
    } else lines.push(line);
  }
  flush(true);
  return out;
}
