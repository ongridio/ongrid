import { useCallback, useEffect, useState } from 'react';
import { X } from 'lucide-react';
import { Button, Dialog, DialogContent, DialogTitle } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { getResourceCompleteness, type ResourceCompleteness } from '@/api/mechops';
import { errorText } from './_shared';

// ---------------------------------------------------------------------------
// LedgerCompletenessDialog — R-09: per-field completeness roll-up with a
// one-click "show missing" jump that sets the ledger's `missing=` filter.
// ---------------------------------------------------------------------------

const FIELD_LABELS: Record<string, [string, string]> = {
  serial_no: ['序列号', 'Serial no.'],
  owner_team: ['责任班组', 'Owner team'],
  maintenance_vendor: ['维保厂商', 'Maintenance vendor'],
  manufacturer: ['制造商', 'Manufacturer'],
  install_date: ['安装日期', 'Installed'],
  warranty_until: ['质保到期', 'Warranty until'],
  ip: ['IP', 'IP'],
  protocol: ['协议', 'Protocol'],
  vendor: ['厂商', 'Vendor'],
  model: ['型号', 'Model'],
  stake_number: ['桩号', 'Stake'],
  labels_json: ['标签', 'Labels'],
};

export function LedgerCompletenessDialog({
  onClose,
  onPickMissing,
}: {
  onClose: () => void;
  onPickMissing: (field: string) => void;
}) {
  const { tr } = useI18n();
  const [data, setData] = useState<ResourceCompleteness | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await getResourceCompleteness();
      setData(res);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="p-5">
        <div className="mb-3 flex items-start justify-between gap-3">
          <div>
            <DialogTitle className="text-sm font-semibold text-zinc-100">{tr('台账完整度', 'Ledger completeness')}</DialogTitle>
            <p className="mt-1 text-[11px] text-zinc-500">
              {tr('按字段统计缺失台数；点击「筛选缺失」直接回到台账定位待补录资产。',
                'Missing counts per field; click "Show missing" to filter the ledger for backfill.')}
            </p>
          </div>
          <Button variant="ghost" size="sm" aria-label={tr('关闭完整度', 'Close completeness')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>

        {loading ? (
          <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
        ) : error ? (
          <p role="alert" className="text-xs text-red-300">{errorText(error)}</p>
        ) : data ? (
          <>
            <p className="mb-2 text-xs text-zinc-400">
              {tr(`共 ${data.total} 台资产`, `${data.total} assets in total`)}
            </p>
            <ul className="max-h-[55vh] space-y-1.5 overflow-auto pr-1">
              {data.fields.map((f) => {
                const pair = FIELD_LABELS[f.field] ?? [f.field, f.field];
                const complete = f.missing === 0;
                return (
                  <li key={f.field} className="flex items-center gap-3 rounded border border-zinc-800/60 px-3 py-2 text-xs">
                    <span className="w-24 shrink-0 text-zinc-300">{tr(pair[0], pair[1])}</span>
                    <div className="min-w-0 flex-1">
                      <div className="h-1.5 w-full overflow-hidden rounded bg-zinc-800">
                        <div
                          className={complete ? 'h-full bg-emerald-500/70' : 'h-full bg-amber-500/70'}
                          style={{ width: `${Math.max(2, Math.min(100, f.pct))}%` }}
                        />
                      </div>
                      <div className="mt-1 text-[11px] text-zinc-500">
                        {tr(`完整率 ${f.pct.toFixed(1)}% · 缺 ${f.missing} 台`, `${f.pct.toFixed(1)}% complete · ${f.missing} missing`)}
                      </div>
                    </div>
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={complete}
                      onClick={() => { onPickMissing(f.field); onClose(); }}
                    >
                      {complete ? tr('完整', 'Complete') : tr('筛选缺失', 'Show missing')}
                    </Button>
                  </li>
                );
              })}
            </ul>
          </>
        ) : null}
      </DialogContent>
    </Dialog>
  );
}
