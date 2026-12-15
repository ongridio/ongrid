// 现场端（H5）外壳 —— T-24。
//
// 三件事、都不含业务：
//   1. 全屏：H5 不进 Layout（没有侧栏），路由层已保证。
//   2. 水印：PRD 要求「水印可见」，用于截图外泄时追溯。水印必须是**覆盖层**
//      而不是背景字符，否则内容块会把字压住；pointer-events-none 保证它不吃点击。
//      刻意不用 canvas：现场端机型杂，canvas 的 devicePixelRatio 处理反而容易糊。
//   3. 主题：固定深色，不跟随 PC 端的 light/dark 切换。现场端是户外/夜间巡检用，
//      一套主题少一个「为什么我的页面和办公室不一样」的解释成本。

import type { ReactNode } from 'react';
import { createContext, useContext, useEffect, useState } from 'react';
import { tr } from '@/i18n/locale';

type FieldSession = { workerNo: string };

const FieldSessionContext = createContext<FieldSession>({ workerNo: '' });

export const useFieldSession = () => useContext(FieldSessionContext);

export function FieldSessionProvider({ workerNo, children }: { workerNo: string; children: ReactNode }) {
  return <FieldSessionContext.Provider value={{ workerNo }}>{children}</FieldSessionContext.Provider>;
}

/** WATERMARK_TICK_MS 是水印时间的刷新间隔（1 分钟：分钟位变了才需要重画）。 */
const WATERMARK_TICK_MS = 60_000;

/** hhmm renders the local time as HH:mm with 2-digit zero padding. */
function hhmm(d: Date): string {
  const h = String(d.getHours()).padStart(2, '0');
  const m = String(d.getMinutes()).padStart(2, '0');
  return `${h}:${m}`;
}

/**
 * watermarkText 是覆盖层水印的文本：`${workerNo} ${HH:mm}`（说明书 §3.11 的
 * 「水印（工号+时间）」/ FR-805）。
 *
 * 为什么要有时间：只有工号的截图在"谁拍的"之外还缺"什么时候拍的"—— 现场纠纷
 * 与回放对不上时，时间就是唯一能把截图钉在某一刻的信息。时间取**本地时钟**，
 * 与工号一样是审计痕迹，不是业务数据。空工号返回空串 → 不渲染水印（既有行为）。
 */
export function watermarkText(workerNo: string, at: Date): string {
  const no = (workerNo ?? '').trim();
  if (!no) return '';
  return `${no} ${hhmm(at)}`;
}

/** 斜向平铺的工号+时间水印。aria-hidden 因为它是审计痕迹，不是内容。 */
function Watermark({ text }: { text: string }) {
  if (!text) return null;
  return (
    <div
      aria-hidden
      data-testid="h5-watermark"
      className="pointer-events-none fixed inset-0 z-0 select-none overflow-hidden"
    >
      <div className="grid h-full w-full grid-cols-3 gap-y-20 opacity-[0.07]">
        {Array.from({ length: 72 }).map((_, i) => (
          <span
            key={i}
            className="-rotate-[24deg] whitespace-nowrap text-[11px] font-medium tracking-wider text-zinc-100"
          >
            {text}
          </span>
        ))}
      </div>
    </div>
  );
}

export function H5Shell({ children }: { children: ReactNode }) {
  const { workerNo } = useFieldSession();
  const [now, setNow] = useState(() => new Date());

  // 每 60s 刷新一次水印时间。不引新依赖（日期库在这里毫无必要），卸载即清理
  // —— 现场端会长时间挂着页面，泄漏一个 interval 就是一台手机上一份持续耗电。
  useEffect(() => {
    const timer = setInterval(() => setNow(new Date()), WATERMARK_TICK_MS);
    return () => clearInterval(timer);
  }, []);

  const text = watermarkText(workerNo, now);

  return (
    <div className="relative min-h-screen bg-zinc-950 text-zinc-100">
      <Watermark text={text} />
      <header className="relative z-10 flex items-center justify-between border-b border-zinc-800 px-4 py-3">
        <span className="text-sm font-medium text-zinc-200">
          {tr('机电运维 · 现场端', 'Mech Ops · Field')}
        </span>
        {/* 页头只显示工号：「水印（工号+时间）」说的是水印，页头加时间只会让
            一条 30px 宽的标题栏塞满数字（时间已经在水印上）。 */}
        {workerNo ? (
          <span className="text-xs text-zinc-400" data-testid="h5-worker-no">
            {workerNo}
          </span>
        ) : null}
      </header>
      <main className="relative z-10 mx-auto w-full max-w-md px-4 pb-24 pt-4">{children}</main>
    </div>
  );
}
