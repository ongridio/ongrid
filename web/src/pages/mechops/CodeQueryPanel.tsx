import { useState } from 'react';
import { Button, Card, EmptyState, Input } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  CODE_STATE_LABELS, LIFECYCLE_LABELS, STD_STATUS_LABELS, exportCodeQueryCsv, queryCodes,
  validateProvinceCode, type CodeQueryRow,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import { errorText } from './_shared';
import { codeRequestErrorText } from './codeRequestText';

// ---------------------------------------------------------------------------
// CodeQueryPanel — 编码查询与导出（FR-109 / R-109-7）
//
// 查询是**纯读**（不写审计）；导出**每一次都留痕**（审计 mechops_code_export）——
// 这也是为什么导出按钮天生受 `mechops:resources:export` 管：V/F 没有这个键，
// 按钮直接禁用并把原因写出来（不是点了才 403）。
//
// 未命中不是错误：后端返回**单行 exists=false**，这里把它渲染成"不存在"的一行，
// 而空输入返回空列表 —— 两种空要能分辨（"没敲字"与"没这个码"）。
// ---------------------------------------------------------------------------

export function CodeQueryPanel() {
  const { tr } = useI18n();
  const { view: perms } = useMechopsPermissions();
  const canExport = hasObjAct(perms, 'mechops:resources:export');
  const canRead = hasObjAct(perms, 'mechops:resources:list');

  const [keyword, setKeyword] = useState('');
  const [includeLegacy, setIncludeLegacy] = useState(false);
  const [rows, setRows] = useState<CodeQueryRow[] | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [receipt, setReceipt] = useState('');

  const formatOk = validateProvinceCode(keyword);

  async function run() {
    const kw = keyword.trim();
    if (kw === '') {
      setRows([]);
      setError('');
      setReceipt('');
      return;
    }
    setLoading(true);
    setError('');
    setReceipt('');
    try {
      const res = await queryCodes({ keyword: kw, include_legacy: includeLegacy ? 1 : undefined });
      setRows(res.items ?? []);
    } catch (err) {
      setError(codeRequestErrorText(err, tr) || errorText(err));
    } finally {
      setLoading(false);
    }
  }

  async function doExport() {
    setLoading(true);
    setError('');
    try {
      await exportCodeQueryCsv({
        keyword: keyword.trim() || undefined,
        include_legacy: includeLegacy ? 1 : undefined,
      });
      setReceipt(tr('已下载编码清单 CSV；本次导出已写入审计。', 'Code list CSV downloaded; this export was audited.'));
    } catch (err) {
      setError(codeRequestErrorText(err, tr) || errorText(err));
    } finally {
      setLoading(false);
    }
  }

  return (
    <Card className="p-4">
      <div className="mb-3">
        <h2 className="text-sm font-medium text-zinc-200">{tr('编码查询与导出', 'Code query and export')}</h2>
        <p className="mt-0.5 text-[11px] text-zinc-500">
          {tr('按省标主码、设备名称或位置码检索；展示格式校验、存在性与资源摘要。查询只读，导出留痕。',
            'Search by province code, asset name or position code; the result shows format, existence and the asset summary. Querying is read-only; exporting is audited.')}
        </p>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        {/* 这里不用 SearchInput：它是 300ms 防抖的搜索框，而"输完点查询"是个即时
            表单 —— 防抖会让"刚敲完就点查询"用到旧关键字（一次查空）。 */}
        <Input
          type="search"
          className="w-72 max-w-full"
          value={keyword}
          onChange={(e) => setKeyword(e.target.value)}
          onKeyDown={(e) => { if (e.key === 'Enter') void run(); }}
          aria-label={tr('编码查询关键字', 'Code query keyword')}
          placeholder={tr('输入编码 / 名称 / 位置码…', 'Code, name or position code…')}
          data-testid="code-query-input"
        />
        <Button disabled={!canRead || loading} onClick={() => void run()} data-testid="code-query-run">
          {loading ? tr('查询中…', 'Searching…') : tr('查询', 'Query')}
        </Button>
        <Button
          variant="ghost"
          disabled={!canExport || loading}
          onClick={() => void doExport()}
          data-testid="code-query-export"
          title={canExport
            ? tr('下载编码清单 CSV（写入审计）', 'Download the code list as CSV (audited)')
            : tr('当前账号没有导出权（mechops:resources:export）', 'This account lacks mechops:resources:export')}
        >
          {tr('导出编码清单', 'Export code list')}
        </Button>
        <span className="text-[11px] text-zinc-500" data-testid="code-query-validation">
          {keyword.trim() === ''
            ? tr('格式校验：待输入', 'Format: waiting for input')
            : formatOk
              ? tr('格式校验：合法（{system}-{equ}-{position}-{seq4}）', 'Format: valid ({system}-{equ}-{position}-{seq4})')
              : tr('格式校验：不合法', 'Format: invalid')}
        </span>
      </div>

      <label className="mt-2 inline-flex items-center gap-2 text-[11px] text-zinc-400">
        <input
          type="checkbox"
          className="h-3.5 w-3.5"
          checked={includeLegacy}
          onChange={(e) => setIncludeLegacy(e.target.checked)}
          data-testid="code-query-include-legacy"
        />
        {tr('同时按旧码（legacy_code）匹配', 'Also match legacy_code')}
      </label>

      {receipt ? (
        <p role="status" className="mt-2 text-[11px] text-emerald-300">{receipt}</p>
      ) : null}
      {error ? <p role="alert" className="mt-2 text-xs text-red-300">{error}</p> : null}
      {!canExport ? (
        <p className="mt-2 text-[11px] text-zinc-600">
          {tr('当前账号不含导出权限（mechops:resources:export），导出按钮已禁用。',
            'This account has no export grant (mechops:resources:export); the export button is disabled.')}
        </p>
      ) : null}

      <div className="mt-3 max-w-full min-w-0 overflow-x-auto" data-testid="code-query-result">
        {rows === null ? (
          <p className="text-[11px] text-zinc-600">
            {tr('尚未查询。未命中会显示一行「不存在」，不视为错误。', 'Nothing queried yet; a miss renders one "not found" row rather than an error.')}
          </p>
        ) : rows.length === 0 ? (
          <EmptyState
            title={tr('请输入关键字', 'Enter a keyword')}
            hint={tr('空关键字不返回整张台账', 'An empty keyword never returns the whole ledger')}
          />
        ) : (
          <table className="w-full min-w-[820px] border-collapse text-sm">
            <thead>
              <tr className="border-b border-zinc-800/60 text-left text-xs text-zinc-500">
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('编码 / 关键字', 'Code / keyword')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('格式', 'Format')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('存在性', 'Existence')}</th>
                <th className="px-3 py-2 font-medium">{tr('名称', 'Name')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('类型', 'Type')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('站点', 'Site')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('生命周期', 'Lifecycle')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('编码态', 'Code state')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('省标状态', 'Std status')}</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r, i) => {
                const life = LIFECYCLE_LABELS[r.lifecycle_state];
                const std = STD_STATUS_LABELS[r.std_status];
                return (
                  <tr key={`${r.code}-${i}`} className="border-b border-zinc-800/60 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">
                      {r.code}
                      {r.legacy_matched ? (
                        <span className="ml-2 text-[11px] text-amber-300">{tr('旧码命中', 'matched by legacy code')}</span>
                      ) : null}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs">
                      {r.format_ok ? tr('合法', 'Valid') : tr('不合法', 'Invalid')}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs">
                      {r.exists ? tr('存在', 'Exists') : tr('不存在', 'Not found')}
                    </td>
                    <td className="px-3 py-2 text-xs text-zinc-300">
                      <span className="block max-w-[200px] truncate" title={r.name}>{r.name}</span>
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">{r.type_code}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">{r.site_name}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">
                      {life ? tr(life[0], life[1]) : (r.lifecycle_state || '—')}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">
                      {r.code_state ? tr(CODE_STATE_LABELS[r.code_state]?.[0] ?? r.code_state, CODE_STATE_LABELS[r.code_state]?.[1] ?? r.code_state) : '—'}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">
                      {std ? tr(std[0], std[1]) : (r.std_status || '—')}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
    </Card>
  );
}
