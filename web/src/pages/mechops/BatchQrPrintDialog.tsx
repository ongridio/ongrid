import { useEffect, useState } from 'react';
import QRCode from 'qrcode';
import { X } from 'lucide-react';
import { Button, Dialog, DialogContent, DialogTitle } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { printQrSheet } from '@/lib/qrPrint';
import { printResourceQr, type MeResource } from '@/api/mechops';
import { errorText } from './_shared';

// ---------------------------------------------------------------------------
// BatchQrPrintDialog — R-10: print labels for several selected assets in one
// sheet. Each print still calls POST /resources/{id}/qrcode-print so the audit
// trail keeps "who printed which asset when"; the payload comes from the
// server response, never built client-side.
// ---------------------------------------------------------------------------

export function BatchQrPrintDialog({
  resources,
  onClose,
}: {
  resources: MeResource[];
  onClose: () => void;
}) {
  const { tr } = useI18n();
  const [previews, setPreviews] = useState<{ id: number; url: string }[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [done, setDone] = useState(false);

  useEffect(() => {
    let alive = true;
    void Promise.all(resources.map(async (r) => ({
      id: r.id,
      url: await QRCode.toDataURL(r.resource_code, { margin: 1, width: 160, errorCorrectionLevel: 'M' }),
    }))).then((rows) => { if (alive) setPreviews(rows); }).catch(() => { /* preview is advisory */ });
    return () => { alive = false; };
  }, [resources]);

  async function onPrint() {
    setBusy(true);
    setError('');
    try {
      const items: { dataUrl: string; code: string; name: string }[] = [];
      for (const r of resources) {
        const res = await printResourceQr(r.id);
        const dataUrl = await QRCode.toDataURL(res.content, { margin: 1, width: 480, errorCorrectionLevel: 'M' });
        items.push({ dataUrl, code: res.resource_code || res.content, name: r.name });
      }
      if (!printQrSheet(items)) {
        setError(tr('浏览器拦截了新窗口，请允许弹窗后重试。', 'The browser blocked the print window — allow pop-ups and retry.'));
        return;
      }
      setDone(true);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="p-5">
        <div className="mb-3 flex items-start justify-between gap-3">
          <div>
            <DialogTitle className="text-sm font-semibold text-zinc-100">
              {tr(`批量打印二维码（${resources.length} 台）`, `Print QR labels (${resources.length})`)}
            </DialogTitle>
            <p className="mt-1 text-[11px] text-zinc-500">
              {tr('每台设备打印一次记一条审计；内容恒为资产编号。', 'Each print writes one audit event; the payload is always the asset code.')}
            </p>
          </div>
          <Button variant="ghost" size="sm" aria-label={tr('关闭批量打印', 'Close batch print')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>
        <ul className="grid max-h-[50vh] grid-cols-2 gap-2 overflow-auto sm:grid-cols-3">
          {resources.map((r) => {
            const p = previews.find((x) => x.id === r.id);
            return (
              <li key={r.id} className="flex flex-col items-center gap-1 rounded border border-zinc-800/60 p-2 text-center">
                {p ? <img src={p.url} alt={r.resource_code} className="h-20 w-20 rounded bg-white p-0.5" /> : <div className="h-20 w-20 rounded border border-dashed border-zinc-700" />}
                <span className="font-mono text-[10px] text-zinc-400">{r.resource_code}</span>
                <span className="max-w-full truncate text-[10px] text-zinc-500">{r.name}</span>
              </li>
            );
          })}
        </ul>
        {error ? <p role="alert" className="mt-2 text-xs text-red-300">{error}</p> : null}
        {done ? <p className="mt-2 text-xs text-emerald-300">{tr('已发送到打印机', 'Sent to the printer')}</p> : null}
        <div className="mt-3 flex justify-end gap-2">
          <Button variant="ghost" onClick={onClose}>{tr('关闭', 'Close')}</Button>
          <Button disabled={busy || resources.length === 0} onClick={() => void onPrint()}>
            {busy ? tr('生成中…', 'Preparing…') : tr('打印所选', 'Print selected')}
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  );
}
