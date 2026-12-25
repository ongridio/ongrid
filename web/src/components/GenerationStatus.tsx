import { useCallback, useEffect, useState } from 'react';
import type { GenerationProgress } from '@/api/chat';
import { useI18n } from '@/i18n/locale';

type GenerationPhase = Pick<GenerationProgress, 'phase' | 'tool'> & { startedAt: number };

export function useGenerationPhase() {
  const [phase, setPhase] = useState<GenerationPhase>();
  const updatePhase = useCallback((progress?: GenerationProgress) => {
    if (!progress) {
      setPhase(undefined);
      return;
    }
    const { phase, tool } = progress;
    const startedAt = performance.now();
    setPhase(previous => previous?.phase === phase && previous.tool === tool
      ? previous
      : { phase, tool, startedAt });
  }, []);
  return [phase, updatePhase] as const;
}

function ElapsedTime({ startedAt }: { startedAt: number }) {
  const [seconds, setSeconds] = useState(() => Math.floor((performance.now() - startedAt) / 1000));
  useEffect(() => {
    const interval = window.setInterval(() => setSeconds(Math.floor((performance.now() - startedAt) / 1000)), 1000);
    return () => window.clearInterval(interval);
  }, [startedAt]);

  const duration = seconds < 60
    ? `${seconds}s`
    : `${Math.floor(seconds / 60)}m ${String(seconds % 60).padStart(2, '0')}s`;
  return <span className="whitespace-nowrap tabular-nums" role="timer">{duration}</span>;
}

export function GenerationStatus({ progress }: { progress: GenerationPhase }) {
  const { tr } = useI18n();
  if (progress.phase === 'text') return <span>{tr('正在回复…', 'Writing reply…')}</span>;
  const label = progress.phase === 'reasoning'
    ? tr('正在推理', 'Reasoning')
    : progress.tool === 'serve_page'
      ? tr('正在生成 HTML', 'Generating HTML')
      : tr('正在准备工具调用', 'Preparing tool call');
  return <span>{label} · <ElapsedTime key={progress.startedAt} startedAt={progress.startedAt} /></span>;
}
