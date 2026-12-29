type Output = { at: number; type: 'o'; text: string };
type Resize = { at: number; type: 'r'; cols: number; rows: number };
type Gap = { at: number; type: 'gap'; bytes: number; ms: number };
export type Cast = {
  cols: number;
  rows: number;
  frames: (Output | Resize | Gap)[];
  duration: number;
  truncated: boolean;
};

// Use the recorded terminal geometry, with a ceiling on allocations from
// untrusted open / resize frames. Only playback output, never input events.
function dimension(n: unknown, max: number) {
  if (typeof n !== 'number' || !Number.isInteger(n) || n <= 0) throw new Error('Invalid terminal size');
  return Math.min(n, max);
}

export function parseCast(raw: string): Cast {
  const lines = raw.trimEnd().split('\n');
  if (lines.length < 2 || lines.length > 100002) throw new Error('Invalid recording length');
  const header = JSON.parse(lines[0]);
  if (header.version !== 2) throw new Error('Unsupported asciicast version');
  const frames: Cast['frames'] = [];
  let duration = 0;
  let truncated = false;
  for (let i = 1; i < lines.length; i++) {
    const event = JSON.parse(lines[i]);
    if (!Array.isArray(event) || event.length !== 3) throw new Error('Invalid event');
    const [at, type, data] = event;
    if (!Number.isFinite(at) || at < duration || typeof data !== 'string') throw new Error('Invalid event');
    duration = at;
    if (type === 'o') frames.push({ at, type, text: data });
    if (type === 'r') {
      const size = /^(\d+)x(\d+)$/.exec(data);
      if (!size) throw new Error('Invalid resize');
      frames.push({ at, type, cols: dimension(Number(size[1]), 500), rows: dimension(Number(size[2]), 200) });
    }
    if (type === 'm' && data.startsWith('ongrid:skip:')) {
      const gap = /^ongrid:skip:(\d{1,16}):(\d{1,15})$/.exec(data);
      if (!gap) throw new Error('Invalid gap');
      frames.push({ at, type: 'gap', bytes: Number(gap[1]), ms: Number(gap[2]) });
    }
    if (type === 'm' && data === 'ongrid:truncated') truncated = true;
  }
  return { cols: dimension(header.width, 500), rows: dimension(header.height, 200), frames, duration, truncated };
}
