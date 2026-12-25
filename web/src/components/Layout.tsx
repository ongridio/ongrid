import { Suspense, useEffect } from 'react';
import { Outlet } from 'react-router-dom';
import { Sidebar } from './Sidebar';
import { CommandPalette } from './CommandPalette';
import { useUi } from '@/store/ui';
import { useIncidentBadge } from '@/store/incidentBadge';
import { tr as trInline } from '@/i18n/locale';

export function Layout() {
  // Start polling the unack'd incident counter on first authenticated mount;
  // useAuth gates RequireAuth before Layout, so we can assume there is a
  // token here. Stops on unmount (logout flips back to /login).
  useEffect(() => {
    const start = useIncidentBadge.getState().start;
    const stop = useIncidentBadge.getState().stop;
    start();
    return () => stop();
  }, []);

  const paletteOpen = useUi((s) => s.paletteOpen);
  const setPaletteOpen = useUi((s) => s.setPaletteOpen);
  useEffect(() => {
    const handler = (e: KeyboardEvent) => {
      const ctrl = e.ctrlKey || e.metaKey;
      if (!ctrl) return;
      if (e.key === 'p' || e.key === 'P') {
        e.preventDefault();
        setPaletteOpen(!useUi.getState().paletteOpen);
      }
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, [setPaletteOpen]);

  return (
    <div className="flex h-screen min-h-0 w-screen min-w-0 overflow-hidden bg-zinc-950 text-zinc-100">
      {/* r44 / UI-08（修复轮 D-3）：**跳过导航**链接。
          Tab 序列里侧栏有十几个导航项，键盘用户/读屏要按十几次才能进到页面内容。
          这颗链接常态 sr-only（不可见但**在 Tab 序列里**），拿到焦点才显形 ——
          于是"按 1 次 Tab 出现跳过链接、Enter 后焦点进入主内容"成立。
          实现是原生 <a href="#…"> + 目标容器 tabIndex={-1}：不新造组件，最坏情况（JS 关掉）
          也还是浏览器的 hash 导航。onClick 只做两件原生行为在各浏览器上**并不一致**的事：
          把焦点真的放上去（部分浏览器只滚动不聚焦）—— 少了这一下，"跳过导航"对读屏
          等于没发生（读屏跟着焦点走）。 */}
      <a
        href="#og-main-content"
        onClick={(e) => {
          const main = document.getElementById('og-main-content');
          if (!main) return;
          e.preventDefault();
          main.focus();
          main.scrollIntoView?.({ block: 'start' });
        }}
        className="sr-only focus:not-sr-only focus:fixed focus:left-3 focus:top-3 focus:z-50 focus:rounded focus:bg-zinc-800 focus:px-3 focus:py-1.5 focus:text-xs focus:text-zinc-100 focus:outline"
      >
        {trInline('跳到主内容', 'Skip to main content')}
      </a>
      <Sidebar />
      <div
        id="og-main-content"
        tabIndex={-1}
        className="flex min-h-0 min-w-0 flex-1 overflow-hidden focus:outline-none"
      >
        <Suspense fallback={<MainLoading />}>
          <Outlet />
        </Suspense>
      </div>
      <CommandPalette open={paletteOpen} onClose={() => setPaletteOpen(false)} />
    </div>
  );
}

function MainLoading() {
  // No hook here — useI18n requires a render-time subscription and
  // this Suspense fallback flashes for a sub-second on first paint
  // for each lazy-loaded route. Inline tr() (the standalone, locale-
  // reading-from-localStorage version) keeps the fallback cheap.
  const text = trInline('加载中…', 'Loading…');
  return (
    <main className="flex flex-1 items-center justify-center text-sm text-zinc-500">
      {text}
    </main>
  );
}
