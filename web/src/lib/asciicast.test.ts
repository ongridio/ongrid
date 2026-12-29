import { describe, expect, it } from 'vitest';
import { parseCast } from './asciicast';

const header = JSON.stringify({ version: 2, width: 90, height: 24 }) + '\n';

describe('WebSSH replay', () => {
  it('keeps output, timing and geometry without processing input', () => {
    const cast = parseCast(header + [
      [0.1, 'o', '\x1b[32m中文\r\n'], [0.2, 'i', 'hidden'],
      [0.5, 'r', '120x32'], [0.7, 'o', 'done'], [2, 'm', 'ongrid:truncated'],
    ].map(event => JSON.stringify(event)).join('\n') + '\n');
    expect(cast).toEqual({
      cols: 90, rows: 24, duration: 2, truncated: true,
      frames: [
        { type: 'o', at: 0.1, text: '\x1b[32m中文\r\n' },
        { type: 'r', at: 0.5, cols: 120, rows: 32 },
        { type: 'o', at: 0.7, text: 'done' },
      ],
    });
  });

  it('keeps the gap and subsequent output on the original timeline', () => {
    const cast = parseCast(header + '[5,"m","ongrid:skip:123456:4220"]\n[6,"o","after"]');
    expect(cast.frames).toEqual([{ type: 'gap', at: 5, bytes: 123456, ms: 4220 }, { type: 'o', at: 6, text: 'after' }]);
    expect(cast.duration).toBe(6);
    expect(cast.truncated).toBe(false);
  });

  it('bounds allocations for large terminal sizes', () => {
    expect(parseCast(header + '[0,"r","65535x65535"]').frames[0]).toMatchObject({ cols: 500, rows: 200 });
  });

  it.each(['', 'malformed', '[0,"r","0x1"]', '[2,"o","x"]\n[1,"o","y"]', '[-1,"o","x"]', '[0,"o",{}]'])(
    'rejects broken or non-monotonic data %j', data => expect(() => parseCast(header + data)).toThrow(),
  );
});
