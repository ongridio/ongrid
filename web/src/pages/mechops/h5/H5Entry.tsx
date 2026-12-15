// 现场端入口 —— T-24。
//
// 扫码能力现状（不藏）：企微 JS-SDK 的 wx.scanQRCode 需要后端签发 jsapi_ticket
// 并注入 wx.config，这一步不在 T-24 范围（方案里归 T-25 扫码留痕时一并做）。
// 所以这里检测全局 wx，有就用、没有就**明说**退化为手输，而不是放一个点了没
// 反应的扫码图标 —— 现场技师遇到哑按钮会以为是自己手机的问题。

import { useEffect, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { ClipboardList, Package, ScanLine } from 'lucide-react';
import { tr } from '@/i18n/locale';
import { fetchH5Me, type H5MeTodos } from '@/api/h5';

type WeComJSBridge = {
  scanQRCode?: (opts: {
    needResult?: 0 | 1;
    scanType?: string[];
    success?: (res: { resultStr: string }) => void;
    fail?: (err: unknown) => void;
  }) => void;
};

declare global {
  interface Window {
    wx?: WeComJSBridge;
  }
}

/**
 * 从扫码结果里取出设备编码。
 *
 * 二维码里放的是 resource_code 原文（T-28 的约定：内容恒为 resource_code），
 * 但现场若扫到的是平台网页链接，就取 query 的 code 或路径最后一段 —— 两种都能进。
 */
export function extractScannedCode(raw: string): string {
  const s = (raw ?? '').trim();
  if (!s) return '';
  try {
    const u = new URL(s);
    const fromQuery = u.searchParams.get('code');
    if (fromQuery) return fromQuery.trim();
    const seg = u.pathname.split('/').filter(Boolean).pop();
    return seg ? decodeURIComponent(seg) : '';
  } catch {
    return s;
  }
}

/**
 * todoCount 把 /h5/me 的三个待办字段合成一个可显示的数字。
 *
 * 三个字段都可能是 `null`（服务端给 *int）：`null` 是"不知道/那个数据源没装配"，
 * `0` 是"没有"。所以 null 必须**被跳过**而不是当 0 加进去 —— 否则"查不到在办
 * 工单"会显示成「待办 0 件」，那是在说"你没活干"。三个全是 null 时返回 null，
 * 整行不渲染（宁可不显示，也不给一个可能是假话的数字）。
 */
export function todoCount(todos?: H5MeTodos | null): number | null {
  if (!todos) return null;
  const values = [todos.open_orders, todos.runnable_plans, todos.running_runs]
    .filter((v): v is number => typeof v === 'number' && Number.isFinite(v));
  if (values.length === 0) return null;
  return values.reduce((acc, v) => acc + v, 0);
}

export default function H5Entry() {
  const navigate = useNavigate();
  const [code, setCode] = useState('');
  const [scanHint, setScanHint] = useState('');
  const canScan = typeof window !== 'undefined' && typeof window.wx?.scanQRCode === 'function';
  const [todos, setTodos] = useState<H5MeTodos | null>(null);

  // /h5/me 是入口页的"我有几件事要办"（§2.4.2）。它是**装饰性**的：取不到就
  // 不显示那一行 —— 首页的扫码与手输设备码不能因为一次身份端点抖动而不可用。
  useEffect(() => {
    let alive = true;
    fetchH5Me()
      .then((me) => { if (alive) setTodos(me?.todos ?? null); })
      .catch(() => { if (alive) setTodos(null); });
    return () => { alive = false; };
  }, []);

  const pending = todoCount(todos);

  const open = (raw: string) => {
    const next = raw.trim();
    if (!next) return;
    navigate(`/mechops/h5/devices/${encodeURIComponent(next)}`);
  };

  const onScan = () => {
    const bridge = window.wx;
    if (!bridge?.scanQRCode) return;
    setScanHint('');
    bridge.scanQRCode({
      needResult: 1,
      scanType: ['qrCode', 'barCode'],
      success: (res) => {
        const scanned = extractScannedCode(res.resultStr);
        if (scanned) open(scanned);
        else setScanHint(tr('没识别出设备编码，请手动输入。', 'No device code recognised. Enter it manually.'));
      },
      fail: () => setScanHint(tr('扫码未完成，可手动输入设备编码。', 'Scan cancelled. You can type the device code.')),
    });
  };

  return (
    <div className="space-y-5">
      <div className="space-y-1">
        <h2 className="text-base font-medium">{tr('扫描设备二维码', 'Scan a device QR code')}</h2>
        <p className="text-xs text-zinc-400">
          {tr('也可以直接输入设备编码（如 HF-RSU-001）。', 'Or type the device code (e.g. HF-RSU-001).')}
        </p>
        {/* 待办合计（§2.4.2 的 todos）。数据来自 GET /h5/me，取不到就不画这一行。 */}
        {pending !== null ? (
          <p className="text-xs text-emerald-300" data-testid="h5-todos">
            {tr(`待办 ${pending} 件`, `${pending} to-do item(s)`)}
          </p>
        ) : null}
      </div>

      <div className="space-y-3">
        <input
          aria-label={tr('设备编码', 'Device code')}
          className="w-full rounded border border-zinc-700 bg-zinc-900 px-3 py-3 text-base text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500 focus:outline-none"
          autoCapitalize="characters"
          autoCorrect="off"
          spellCheck={false}
          inputMode="text"
          placeholder={tr('设备编码', 'Device code')}
          value={code}
          onChange={(e) => setCode(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') open(code);
          }}
        />
        <button
          type="button"
          className="w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white disabled:opacity-40"
          disabled={!code.trim()}
          onClick={() => open(code)}
        >
          {tr('查看设备', 'Open device')}
        </button>
      </div>

      {/* 巡检与领件（T-39）。两条都不依赖扫码：巡检从「今日任务」进（调度已经
          建好的 run 就在里面），领件从「我的工单」进（没有无单领件这条路）。 */}
      <div className="grid grid-cols-2 gap-2 border-t border-zinc-800 pt-4">
        <Link
          to="/mechops/h5/inspection"
          className="flex items-center justify-center gap-2 rounded border border-zinc-700 px-3 py-3 text-sm text-zinc-200"
        >
          <ClipboardList className="h-4 w-4" aria-hidden />
          {tr('今日巡检', 'Inspection')}
        </Link>
        <Link
          to="/mechops/h5/spare"
          className="flex items-center justify-center gap-2 rounded border border-zinc-700 px-3 py-3 text-sm text-zinc-200"
        >
          <Package className="h-4 w-4" aria-hidden />
          {tr('领件', 'Issue parts')}
        </Link>
      </div>

      <div className="space-y-2 border-t border-zinc-800 pt-4">
        <button
          type="button"
          className="flex w-full items-center justify-center gap-2 rounded border border-zinc-700 px-4 py-3 text-sm text-zinc-200 disabled:opacity-40"
          disabled={!canScan}
          onClick={onScan}
        >
          <ScanLine className="h-4 w-4" aria-hidden />
          {tr('扫码', 'Scan')}
        </button>
        {!canScan ? (
          <p className="text-[11px] leading-relaxed text-zinc-500">
            {tr(
              '当前环境未注入企业微信 JS-SDK，扫码不可用；请手动输入设备编码。',
              'WeCom JS-SDK is not injected here, so scanning is unavailable. Type the device code instead.',
            )}
          </p>
        ) : null}
        {scanHint ? <p className="text-[11px] text-amber-300">{scanHint}</p> : null}
      </div>
    </div>
  );
}
