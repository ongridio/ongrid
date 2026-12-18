import { useEffect, useMemo, useRef, useState } from 'react';
import { Download, Loader2, Pause, Play, RotateCcw } from 'lucide-react';
import { Terminal } from 'xterm';
import 'xterm/css/xterm.css';
import { ApiError } from '@/api/client';
import { fetchShellRecording, type ShellSession } from '@/api/webshell';
import { Modal } from '@/components/Modal';
import { Button, Select, Slider } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { parseCast, type Cast } from '@/lib/asciicast';

type Props = { session: ShellSession; onClose(): void };

export default function WebshellReplay({ session, onClose }: Props) {
  const { tr, locale } = useI18n();
  const [attempt, setAttempt] = useState(0);
  const [result, setResult] = useState<{ cast: Cast; raw: string } | 'missing' | 'corrupt' | 'failed'>();
  useEffect(() => {
    const controller = new AbortController();
    setResult(undefined);
    fetchShellRecording(session.id, controller.signal).then(raw => {
      if (!controller.signal.aborted) setResult({ cast: parseCast(raw), raw });
    }).catch(error => {
      if (controller.signal.aborted) return;
      if (error instanceof ApiError) {
        setResult(error.status === 404 ? 'missing' : error.status === 422 ? 'corrupt' : 'failed');
      } else {
        setResult('failed');
      }
    });
    return () => controller.abort();
  }, [session.id, attempt]);

  function download(raw: string) {
    const url = URL.createObjectURL(new Blob([raw], { type: 'application/x-asciicast' }));
    const a = document.createElement('a');
    a.href = url;
    a.download = session.id + '.cast';
    a.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  }

  return (
    <Modal open size="xl" resizable onClose={onClose} title={tr('WebSSH 会话回放', 'WebSSH session replay')}>
      <div className="mb-3 flex flex-wrap items-center gap-2 text-xs text-text-muted">
        <span className="break-all font-mono text-text">{session.ssh_user} · {tr('设备', 'Device')} #{session.device_id}</span>
        <span>{new Date(session.started_at).toLocaleString(locale)}</span>
        {result && typeof result !== 'string' && (
          <Button className="ml-auto" size="sm" variant="outline" onClick={() => download(result.raw)}>
            <Download size={13} /> {tr('下载 .cast', 'Download .cast')}
          </Button>
        )}
      </div>
      {!result ? (
        <div role="status" className="flex items-center justify-center gap-2 py-14 text-xs text-text-muted">
          <Loader2 size={14} className="animate-spin" />{tr('正在加载录像…', 'Loading recording…')}
        </div>
      ) : typeof result === 'string' ? (
        <div role="alert" className="space-y-3 py-10 text-center text-sm text-text-muted">
          <p>{result === 'missing' ? tr('录像已过期或不存在', 'Recording expired or unavailable')
            : result === 'corrupt' ? tr('录像文件损坏或不完整，无法回放', 'This recording is damaged or incomplete.')
              : tr('无法载入录像', 'Could not load recording')}</p>
          <Button size="sm" onClick={() => setAttempt(n => n + 1)}>{tr('重试', 'Retry')}</Button>
        </div>
      ) : <Player cast={result.cast} />}
    </Modal>
  );
}

function clock(seconds: number) {
  const n = Math.floor(seconds);
  return Math.floor(n / 60) + ':' + String(n % 60).padStart(2, '0');
}

function Player({ cast }: { cast: Cast }) {
  const { tr, locale } = useI18n();
  const host = useRef<HTMLDivElement>(null);
  const renderAt = useRef<(at: number) => void>(() => {});
  const [time, setTime] = useState(0);
  const [playing, setPlaying] = useState(true);
  const [speed, setSpeed] = useState(1);
  const ended = time >= cast.duration;
  const skipped = useMemo(() => cast.frames.reduce((bytes, f) => bytes + (f.type === 'gap' ? f.bytes : 0), 0), [cast]);

  useEffect(() => {
    const term = new Terminal({
      cols: cast.cols, rows: cast.rows, disableStdin: true, scrollback: 1000,
      fontSize: 12, lineHeight: 1.15, cursorBlink: false,
      theme: { background: '#09090b', foreground: '#f4f4f5' },
      // Recorded escape sequences must never open a URL on an auditor's behalf.
      linkHandler: { activate: () => {} },
    });
    term.open(host.current!);
    // Keep the active line visible when the original terminal is taller than
    // the modal. Only follow new output, so paused playback can scroll freely.
    const follow = term.onWriteParsed(() => {
      const grid = host.current;
      const viewport = grid?.parentElement;
      if (!grid || !viewport || viewport.scrollHeight <= viewport.clientHeight) return;
      const height = grid.clientHeight / term.rows;
      const top = grid.getBoundingClientRect().top - viewport.getBoundingClientRect().top
        + term.buffer.active.cursorY * height;
      if (top < 0) viewport.scrollTop += Math.floor(top) - 8;
      else if (top + height > viewport.clientHeight) {
        viewport.scrollTop += Math.ceil(top + height - viewport.clientHeight) + 8;
      }
    });
    let next = 0;
    let target = 0;
    let disposed = false;
    let writing = false;
    let timer: number | undefined;
    // xterm writes are asynchronous. Finish each batch before resizing or
    // rewinding so output never lands on the wrong terminal grid.
    function drain() {
      if (disposed || writing) return;
      if (next && cast.frames[next - 1].at > target) {
        term.reset();
        term.resize(cast.cols, cast.rows);
        next = 0;
      }
      let batch = '';
      let count = 0;
      while (next < cast.frames.length && cast.frames[next].at <= target) {
        const frame = cast.frames[next];
        if (frame.type === 'r') {
          if (batch) break;
          term.resize(frame.cols, frame.rows);
        } else if (frame.type === 'gap') {
          const kb = Math.ceil(frame.bytes / 1024);
          const seconds = (frame.ms / 1000).toFixed(1);
          const note = frame.ms < 100
            ? tr(`已省略 ${kb} KiB 输出`, `Skipped ${kb} KiB of output`)
            : tr(`已省略 ${kb} KiB 输出 · ${seconds} 秒`, `Skipped ${kb} KiB of output · ${seconds}s`);
          // Cancel an escape sequence interrupted by the gap before writing our notice.
          batch += '\x18\x1b[0m\r\n\x1b[33m[' + note + ']\x1b[0m\r\n';
        } else {
          batch += frame.text;
        }
        next++;
        if (++count >= 256 || batch.length >= 65536) break;
      }
      if (batch) {
        writing = true;
        term.write(batch, () => { writing = false; drain(); });
      } else if (next < cast.frames.length && cast.frames[next].at <= target) {
        timer = window.setTimeout(drain, 0);
      }
    }
    renderAt.current = at => { target = at; drain(); };
    return () => {
      disposed = true;
      window.clearTimeout(timer);
      follow.dispose();
      term.dispose();
    };
  }, [cast, locale, tr]);

  useEffect(() => { renderAt.current(time); }, [time, locale]);
  useEffect(() => {
    if (!playing || ended) return;
    let last = performance.now();
    const id = window.setInterval(() => {
      const now = performance.now();
      const delta = (now - last) * speed / 1000;
      last = now;
      setTime(t => Math.min(cast.duration, t + delta));
    }, 40);
    return () => window.clearInterval(id);
  }, [cast, playing, ended, speed]);

  return (
    <div className="space-y-3">
      {skipped > 0 && <p role="status" className="text-xs text-amber-600 dark:text-amber-400">
        {tr(`部分输出已省略（共 ${Math.ceil(skipped / 1024)} KiB），时间轴保留原始时长。`,
          `Some output was omitted (${Math.ceil(skipped / 1024)} KiB). The timeline keeps the original duration.`)}
      </p>}
      {cast.truncated && <p role="status" className="text-xs text-amber-600 dark:text-amber-400">
        {tr('录像达到容量或写入上限，仅可回放已保存的部分。', 'Recording limit reached. Only the saved portion is available.')}
      </p>}
      <div className="max-h-[55vh] overflow-auto rounded-lg bg-zinc-950 p-2" dir="ltr">
        <div ref={host} className="w-max min-w-full" />
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" onClick={() => {
          if (ended) setTime(0);
          setPlaying(ended || !playing);
        }}>
          {ended ? <RotateCcw size={13} /> : playing ? <Pause size={13} /> : <Play size={13} />}
          {ended ? tr('重播', 'Replay') : playing ? tr('暂停', 'Pause') : tr('播放', 'Play')}
        </Button>
        <Slider aria-label={tr('回放进度', 'Playback position')} min={0} max={cast.duration || 1} step="any"
          value={time} onChange={event => setTime(event.currentTarget.valueAsNumber)}
          className="min-w-24 flex-1" />
        <span className="font-mono text-xs tabular-nums text-text-muted">{clock(time)} / {clock(cast.duration)}</span>
        <Select aria-label={tr('播放速度', 'Playback speed')} className="w-20" value={speed}
          onValueChange={value => setSpeed(Number(value))}
          options={[0.5, 1, 2, 4, 8].map(n => ({ value: String(n), label: n + '×' }))} />
      </div>
    </div>
  );
}
