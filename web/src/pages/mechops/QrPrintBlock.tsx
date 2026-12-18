import { useEffect, useState } from 'react';
import QRCode from 'qrcode';
import { Button } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { printQrWindow } from '@/lib/qrPrint';
import { isPendingCodeDraft, printResourceQr, type MeResource } from '@/api/mechops';
import { errorText } from './_shared';

/**
 * QrPrintBlock 是 T-28 的二维码打印块。
 *
 * 预览用列表行里已有的 resource_code（不调接口，预览不该留痕）；点打印才
 * 调 POST /resources/{id}/qrcode-print：那一次调用既取回服务端认可的码值，
 * 也记下一条审计。先留痕再开窗口，顺序不能反——窗口被拦截时至少要能说清
 * "这次没打成"，而不是记了一条从未发生的打印。
 *
 * canPrint=false（只读角色）时只保留预览：打印接口守卫是
 * mechops:resources:write，给只读账号摆一个点了必然 403 的按钮没有意义。
 */
export function QrPrintBlock({ resource, canPrint = true }: { resource: MeResource; canPrint?: boolean }) {
  const { tr } = useI18n();
  const [preview, setPreview] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [printed, setPrinted] = useState(false);
  // FR-109 R-109-4：未审批赋码的草稿不得贴标打印。
  //
  // 判在**预览之前**：不生成二维码载荷、不调打印接口 —— 那张标签贴上去之后扫出来
  // 是个 PENDING-… 占位码，而占位码不会自己变成正式码，已经贴出去的标签只能重打
  // 或误导现场。后端同样会 409 code_not_approved，这里是前端提前说清原因。
  const pendingCode = isPendingCodeDraft(resource);

  useEffect(() => {
    if (pendingCode) {
      setPreview('');
      setError('');
      return;
    }
    let alive = true;
    void QRCode.toDataURL(resource.resource_code, { margin: 1, width: 240, errorCorrectionLevel: 'M' })
      .then((url) => { if (alive) { setPreview(url); setError(''); } })
      .catch(() => { if (alive) setError(tr('二维码生成失败', 'Failed to render the QR code')); });
    return () => { alive = false; };
  }, [resource.resource_code, pendingCode, tr]);

  async function onPrint() {
    setBusy(true);
    setError('');
    try {
      const res = await printResourceQr(resource.id);
      const url = await QRCode.toDataURL(res.content, { margin: 1, width: 480, errorCorrectionLevel: 'M' });
      if (!printQrWindow(url, res.resource_code || res.content, resource.name)) {
        setError(tr('浏览器拦截了新窗口，请允许弹窗后重试。',
          'The browser blocked the print window — allow pop-ups for this site and retry.'));
        return;
      }
      setPrinted(true);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  if (pendingCode) {
    return (
      <div className="mt-4 rounded border border-amber-500/30 bg-amber-500/5 p-3 text-xs" data-testid="qr-pending-blocked">
        <div className="mb-1 font-medium text-amber-200">{tr('二维码标签（暂不可用）', 'QR label (unavailable)')}</div>
        <p className="text-[11px] text-amber-200/90">
          {tr('未审批赋码的草稿资源：不得进入在役（in_service）、不可启用采集、不可贴标打印。请先完成编码申请审批。',
            'A draft pending code approval cannot enter service, collect, or print a label. Finish the code request approval first.')}
        </p>
      </div>
    );
  }

  return (
    <div className="mt-4 rounded border border-zinc-800/70 p-3">
      <div className="grid gap-4 sm:grid-cols-[160px_minmax(0,1fr)]">
        <div className="flex flex-col items-center gap-1">
          {preview ? (
            <img src={preview} alt={tr(`设备 ${resource.resource_code} 的二维码`, `QR code for ${resource.resource_code}`)}
              className="h-36 w-36 rounded bg-white p-1" />
          ) : (
            <div className="h-36 w-36 rounded border border-dashed border-zinc-700" />
          )}
          <div className="font-mono text-[11px] text-zinc-400">{resource.resource_code}</div>
        </div>
        <div className="min-w-0 text-[11px] text-zinc-500">
          <div className="text-xs text-zinc-400">{tr('二维码标签', 'QR label')}</div>
          <p className="mt-1">
            {tr('内容恒为资产编号，不随站点或名称改变；现场用企微扫码即可打开设备卡。',
              'The payload is always the asset code — it does not follow the site or name; scanning it in WeCom opens the device card.')}
          </p>
          <p className="mt-1">{tr('每次打印记一条审计（谁、何时、哪台设备）。',
            'Every print writes one audit event: who, when, which asset.')}</p>
          <div className="mt-2 flex items-center gap-2">
            {canPrint ? (
              <Button size="sm" disabled={busy} onClick={() => void onPrint()}>
                {busy ? tr('生成中…', 'Preparing…') : tr('打印', 'Print')}
              </Button>
            ) : (
              <span className="text-zinc-500">
                {tr('当前账号没有打印权限（mechops:resources:write）', 'This account lacks the mechops:resources:write grant to print')}
              </span>
            )}
            {printed ? <span className="text-emerald-300">{tr('已发送到打印机', 'Sent to the printer')}</span> : null}
          </div>
          {error ? <p className="mt-1 text-red-300">{error}</p> : null}
        </div>
      </div>
    </div>
  );
}
