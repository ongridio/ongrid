// 现场端登录闸门 —— T-24。
//
// 流程：企微内嵌浏览器打开 → 302 到企微 OAuth（snsapi_base，静默授权）→
// 回调 `?code=xxx` → POST /h5/session → 服务端种 HttpOnly cookie → 放行。
//
// 三个必须写死的细节（都是现场会真踩的）：
//
//   1. **code 只能换一次**。React 18 StrictMode 下 effect 会跑两遍，第二遍必然
//      拿到 40029（code 已使用），页面就卡在「登录失败」。用 ref 守；顺带把
//      刷新页面重复提交也挡住（那种情况浏览器会带旧 code）。
//   2. **成功后要 replaceState 去掉 code**。留着它，用户按刷新就会用一个失效
//      code 再换一次 → 401，看起来像"刚登录就被踢"。
//   3. **脱离 Layout 也不走 RequireAuth**：H5 的凭据是 cookie，localStorage 里
//      没有 token，RequireAuth 会立刻把它踢去 /login（那是 PC 的登录页）。

import { Suspense, useEffect, useRef, useState } from 'react';
import { Outlet } from 'react-router-dom';
import { H5ApiError, exchangeH5Session, fetchH5Me } from '@/api/h5';
import { tr } from '@/i18n/locale';
import { FieldSessionProvider, H5Shell } from './H5Shell';

/**
 * 企微 OAuth 授权地址。
 *
 * snsapi_base 是静默授权：用户在企微里点开链接不会看到同意页，直接带 code 回来。
 * 只需要 corp_id（appid），agentid 不参与 OAuth2 这一跳 —— 它只在 JS-SDK 的
 * jsapi_ticket 签名里用，而 JS-SDK 注入不在 T-24 范围（T-25 扫码才需要）。
 */
function buildAuthorizeURL(corpID: string): string {
  const redirect = `${window.location.origin}/mechops/h5`;
  const q = new URLSearchParams({
    appid: corpID,
    redirect_uri: redirect,
    response_type: 'code',
    scope: 'snsapi_base',
    // state 在这里不承担 CSRF 防护（凭据是服务端 HttpOnly 种下的 cookie，脚本
    // 拿不到；且 code 一次性），只用于在企微侧日志里区分入口来源。
    state: 'mechops',
  });
  return `https://open.weixin.qq.com/connect/oauth2/authorize?${q.toString()}#wechat_redirect`;
}

const CORP_ID = (import.meta.env.VITE_WECOM_CORP_ID ?? '').trim();

/**
 * 离线身份缓存（FR-801「离线可看最近 7 天缓存」的整页刷新场景）：
 * 有 Service Worker 兜底页面壳后，断网刷新/冷启动时 GET /h5/me 必然网络失败。
 * 此时若本机有上次成功进入 H5 时留下的工号（仅用于水印与问候语，不是凭据），
 * 允许直接进入现场端壳并展示 7 天缓存；真正的鉴权仍由服务端 HttpOnly cookie
 * 在联网时校验。仅在网络不可达（status=0 / navigator.onLine=false）时启用，
 * 401/403 等鉴权失败不会进入此分支。
 */
const IDENTITY_KEY = 'ongrid.h5.identity';
function saveH5Identity(workerNo: string): void {
  try {
    if (workerNo) localStorage.setItem(IDENTITY_KEY, JSON.stringify({ workerNo, savedAt: Date.now() }));
  } catch {
    /* localStorage 不可用时忽略：只影响离线刷新恢复 */
  }
}
function loadH5Identity(): string {
  try {
    const raw = localStorage.getItem(IDENTITY_KEY);
    if (!raw) return '';
    const parsed = JSON.parse(raw) as { workerNo?: string };
    return typeof parsed.workerNo === 'string' ? parsed.workerNo : '';
  } catch {
    return '';
  }
}

type Phase = 'idle' | 'exchanging' | 'ready' | 'error';

/**
 * H5RouteLoading 是 H5 子路由懒加载时（<Suspense fallback>）的兜底。
 *
 * 深色居中文案，与 phase=exchanging 同一套写法：现场端固定深色主题，换成
 * 白底 fallback 会在跳转瞬间闪一下白。role=status 让读屏知道这是"在加载"
 * 而不是"页面空了"。
 */
function H5RouteLoading() {
  return (
    <div
      role="status"
      data-testid="h5-route-loading"
      className="flex min-h-[50vh] items-center justify-center px-6 text-sm text-zinc-400"
    >
      {tr('加载中…', 'Loading…')}
    </div>
  );
}

export default function H5Gate() {
  const [phase, setPhase] = useState<Phase>('idle');
  const [workerNo, setWorkerNo] = useState('');
  const [message, setMessage] = useState('');
  // 换过一次就不再换 —— 见文件头注释第 1 条。
  const exchanged = useRef(false);

  // FR-801：注册 H5 应用壳 Service Worker（仅生产构建；开发/测试环境无 SW）。
  // 作用仅限 /mechops/h5 页面壳与 /assets 静态资源的离线兜底，让断网时整页刷新/
  // 冷启动也能打开已缓存的设备卡（数据缓存 7 天 TTL 由页面层负责）；不拦截 API。
  useEffect(() => {
    if (import.meta.env.PROD && typeof navigator !== 'undefined' && 'serviceWorker' in navigator) {
      navigator.serviceWorker.register('/h5-sw.js').catch(() => undefined);
    }
  }, []);

  useEffect(() => {
    const url = new URL(window.location.href);
    const code = url.searchParams.get('code');
    if (!code) {
      // 已有会话（HttpOnly cookie）时恢复登录态：刷新 / 直接打开设备卡深链
      // 时 URL 上不会再带 code，之前这里直接 return → 永远停在 idle，页面
      // 显示“未配置企业微信接入”或登录按钮（2026-12-15 浏览器复测发现）。
      // GET /h5/me 幂等；401（无 cookie/过期）时静默留在 idle，由用户重新进入。
      fetchH5Me()
        .then((me) => {
          if (me) {
            const no = me.worker_no || me.user_name || '';
            saveH5Identity(no);
            setWorkerNo(no);
            setPhase('ready');
          }
        })
        .catch((err: unknown) => {
          // 断网刷新：用本机缓存的工号进入壳，页面数据走 7 天缓存；联网后正常鉴权。
          const offline = !navigator.onLine || (err instanceof H5ApiError && err.status === 0);
          if (offline) {
            const cached = loadH5Identity();
            if (cached) {
              setWorkerNo(cached);
              setPhase('ready');
            }
          }
        });
      return;
    }
    if (exchanged.current) return;
    exchanged.current = true;

    setPhase('exchanging');
    exchangeH5Session(code)
      .then((session) => {
        // 先清 code 再进页面，避免刷新重放。
        url.searchParams.delete('code');
        url.searchParams.delete('state');
        window.history.replaceState({}, '', url.toString());
        const no = session.worker_no || session.user_name || '';
        saveH5Identity(no);
        setWorkerNo(no);
        setPhase('ready');
      })
      .catch((err: unknown) => {
        setPhase('error');
        if (err instanceof H5ApiError) {
          if (err.status === 0) {
            setMessage(tr('连不上服务器，请检查网络后重试。', 'Cannot reach the server. Check your network and retry.'));
          } else if (err.status === 502) {
            // 与「code 无效」分开：这是企微侧故障，该找运维，不是用户重开。
            setMessage(tr('企业微信服务暂时不可用，请联系运维。', 'WeCom is temporarily unavailable. Contact operations.'));
          } else if (err.status === 403) {
            setMessage(tr('你的企业微信账号还没有机电运维平台账号，请联系管理员开通。', 'Your WeCom account has no platform account yet. Ask an administrator to provision it.'));
          } else {
            setMessage(tr('登录失败，请在企业微信中重新打开本页。', 'Sign-in failed. Reopen this page inside WeCom.'));
          }
        } else {
          setMessage(tr('登录失败，请在企业微信中重新打开本页。', 'Sign-in failed. Reopen this page inside WeCom.'));
        }
      });
  }, []);

  if (phase === 'ready') {
    return (
      <FieldSessionProvider workerNo={workerNo}>
        <H5Shell>
          {/* B5-D1：H5 的子路由（入口/设备卡/巡检/领件）全是 lazy()，而这一层
              原来直接渲染 <Outlet /> —— 没有 Suspense 边界。客户端跳转
              （<Link> 点击）会让子路由挂起，React 抛 minified error #426 并把
              整棵树卸载 → URL 变了但整页白屏；而整页刷新是新的根挂载，看起来
              "刷新就好了"，所以只做刷新验证是发现不了的。
              PC 侧的 Layout.tsx 一直有这层边界，H5 这层漏了。 */}
          <Suspense fallback={<H5RouteLoading />}>
            <Outlet />
          </Suspense>
        </H5Shell>
      </FieldSessionProvider>
    );
  }

  return (
    <div className="flex min-h-screen flex-col items-center justify-center bg-zinc-950 px-6 text-zinc-100">
      <div className="w-full max-w-sm space-y-4 text-center">
        <h1 className="text-lg font-medium">{tr('机电运维 · 现场端', 'Mech Ops · Field')}</h1>

        {phase === 'exchanging' ? (
          <p className="text-sm text-zinc-400">{tr('正在验证身份…', 'Verifying identity…')}</p>
        ) : null}

        {phase === 'error' ? (
          <div className="space-y-3">
            <p className="text-sm text-red-300" role="alert">
              {message}
            </p>
            <a
              className="inline-block rounded border border-zinc-700 px-4 py-2 text-sm text-zinc-200"
              href={CORP_ID ? buildAuthorizeURL(CORP_ID) : '/mechops/h5'}
            >
              {tr('重新进入', 'Re-enter')}
            </a>
          </div>
        ) : null}

        {phase === 'idle' && CORP_ID ? (
          <a
            className="inline-block w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white"
            href={buildAuthorizeURL(CORP_ID)}
          >
            {tr('进入现场端', 'Open the field app')}
          </a>
        ) : null}

        {phase === 'idle' && !CORP_ID ? (
          // 不静默失败：没有 corp_id 就说明这个构建没有接企微，直接说清楚缺什么，
          // 而不是渲染一个点了没反应的按钮。
          <div className="space-y-2 rounded border border-amber-500/40 bg-amber-500/10 p-3 text-left text-xs text-amber-200">
            <p className="font-medium">{tr('本环境未配置企业微信接入', 'WeCom is not configured in this build')}</p>
            <p>
              {tr(
                '构建时缺少 VITE_WECOM_CORP_ID，无法发起静默授权。',
                'VITE_WECOM_CORP_ID is missing at build time, so silent authorization cannot start.',
              )}
            </p>
            <p className="text-amber-300/80">
              {tr('联调可先用接口直接换 cookie：', 'For integration testing, exchange a code directly:')}
              <code className="ml-1">POST /api/v1/mechops/h5/session</code>
            </p>
          </div>
        ) : null}
      </div>
    </div>
  );
}
