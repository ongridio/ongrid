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
import { createContext, useContext } from 'react';
import { tr } from '@/i18n/locale';

type FieldSession = { workerNo: string };

const FieldSessionContext = createContext<FieldSession>({ workerNo: '' });

export const useFieldSession = () => useContext(FieldSessionContext);

export function FieldSessionProvider({ workerNo, children }: { workerNo: string; children: ReactNode }) {
  return <FieldSessionContext.Provider value={{ workerNo }}>{children}</FieldSessionContext.Provider>;
}

/** 斜向平铺的工号水印。aria-hidden 因为它是审计痕迹，不是内容。 */
function Watermark({ text }: { text: string }) {
  if (!text) return null;
  return (
    <div aria-hidden className="pointer-events-none fixed inset-0 z-0 select-none overflow-hidden">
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
  return (
    <div className="relative min-h-screen bg-zinc-950 text-zinc-100">
      <Watermark text={workerNo} />
      <header className="relative z-10 flex items-center justify-between border-b border-zinc-800 px-4 py-3">
        <span className="text-sm font-medium text-zinc-200">
          {tr('机电运维 · 现场端', 'Mech Ops · Field')}
        </span>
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
