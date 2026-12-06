// RuleTemplatePreview — the compiled-rule panel.
//
// This is the page's whole point: a template is unreadable until you see what
// it compiles to. POST /rule-templates/{id}/preview returns `CompiledRuleJSON`
// (biz/mechops/rule_compile.go), which is the exact same struct /instantiate
// writes into alert_rules, so what this panel shows is what the evaluator will
// run — not an approximation.
//
// Two failure shapes are rendered differently on purpose:
//   * a deterministic refusal (400 mechops.invalid_argument — a stray
//     placeholder, a 30-second window) shows the server's own sentence and no
//     retry button, because retrying the identical compile cannot succeed;
//   * a transient failure keeps the retry button.
import { useState, type ReactNode } from 'react';
import { Check, Copy, TriangleAlert, X } from 'lucide-react';
import { Button, Card } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import type { CompiledRule } from '@/api/mechops';
import { errorText, isInvalidArgument } from './_shared';

/** jsonBlock renders a decoded JSON value as an indented, wrapping block. */
function jsonBlock(value: unknown): string {
  if (value === undefined || value === null) return '—';
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

/** Row renders one label/value pair of the compiled rule. */
function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="text-[11px] text-zinc-500">{label}</div>
      <div className="mt-0.5 min-w-0 break-words text-xs text-zinc-200">{children}</div>
    </div>
  );
}

export type RuleTemplatePreviewProps = {
  /** compiled is the last successful compile; kept while a retry fails. */
  compiled: CompiledRule | null;
  /** error is the last compile failure, or null after a success. */
  error: unknown;
  busy: boolean;
  onRetry: () => void;
  onClose: () => void;
};

/** RuleTemplatePreview renders the compiled rule or the refusal that stopped it. */
export function RuleTemplatePreview({ compiled, error, busy, onRetry, onClose }: RuleTemplatePreviewProps) {
  const { tr } = useI18n();
  const [copied, setCopied] = useState(false);
  const refused = Boolean(error) && isInvalidArgument(error);

  /**
   * copyExpr puts the final PromQL on the clipboard. navigator.clipboard is
   * absent in some embeddings and jsdom, so a failure falls back to leaving the
   * block selectable rather than throwing inside the handler.
   */
  async function copyExpr() {
    if (!compiled) return;
    try {
      await navigator.clipboard.writeText(compiled.expr);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      setCopied(false);
    }
  }

  return (
    <Card className="p-4">
      <div className="flex items-start justify-between gap-2">
        <h2 className="text-sm font-medium text-zinc-300">{tr('编译预览', 'Compiled rule')}</h2>
        <Button variant="ghost" size="sm" aria-label={tr('关闭预览', 'Close the preview')} onClick={onClose}>
          <X size={14} />
        </Button>
      </div>

      {error ? (
        <div
          role="alert"
          className="mt-3 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200"
        >
          <div className="flex items-center gap-2 font-medium">
            <TriangleAlert size={14} className="shrink-0" aria-hidden="true" />
            {refused
              ? tr('编译被拒绝', 'Compilation refused')
              : tr('编译失败', 'Compilation failed')}
          </div>
          {/* The server already said what is wrong. Quote it verbatim, in a
              <code> block so it reads as the back end's own sentence. */}
          <code className="mt-1 block break-words font-mono text-[11px]">{errorText(error)}</code>
          {refused ? null : (
            <Button className="mt-2" size="sm" disabled={busy} onClick={onRetry}>
              {tr('重试', 'Retry')}
            </Button>
          )}
        </div>
      ) : null}

      {compiled ? (
        <div className="mt-3 space-y-3">
          <div>
            <div className="mb-1 flex items-center justify-between gap-2">
              <span className="text-[11px] text-zinc-500">{tr('最终表达式（PromQL）', 'Final expression (PromQL)')}</span>
              <Button size="sm" variant="ghost" disabled={!compiled.expr} onClick={() => void copyExpr()}>
                {copied
                  ? <Check size={12} className="mr-1" aria-hidden="true" />
                  : <Copy size={12} className="mr-1" aria-hidden="true" />}
                {copied ? tr('已复制', 'Copied') : tr('复制', 'Copy')}
              </Button>
            </div>
            {/* whitespace-pre-wrap + break-all: a 400-character PromQL line must
                wrap inside the panel instead of widening the page at 390px. */}
            <pre className="max-h-64 overflow-auto whitespace-pre-wrap break-all rounded border border-zinc-800/60 bg-zinc-950/60 px-3 py-2 font-mono text-[12px] text-zinc-100">
              {compiled.expr}
            </pre>
          </div>

          <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
            <Row label={tr('规则键', 'rule_key')}>
              <code className="font-mono text-[11px]">{compiled.rule_key}</code>
            </Row>
            <Row label={tr('严重度', 'severity')}>{compiled.severity || '—'}</Row>
            <Row label={tr('规则名称', 'name')}>{compiled.name || '—'}</Row>
            <Row label={tr('通知窗口（秒）', 'notify_window_seconds')}>{compiled.notify_window_seconds}</Row>
            <Row label={tr('最少触发次数', 'notify_min_fires')}>{compiled.notify_min_fires}</Row>
            <Row label={tr('通知渠道', 'notify_channel_ids_json')}>
              <code className="font-mono text-[11px] break-all">{compiled.notify_channel_ids_json || '[]'}</code>
            </Row>
            <Row label={tr('类型 / 来源', 'kind / source_type')}>
              {compiled.kind} · {compiled.source_type}
            </Row>
            <Row label={tr('关联模式 / 作用域', 'join_mode / scope_type')}>
              {compiled.join_mode} · {compiled.scope_type}
            </Row>
            <Row label={tr('评测启用', 'enabled')}>
              {compiled.enabled ? tr('是', 'Yes') : tr('否（影子规则，由本域评测器求值）', 'No (shadow rule, evaluated by this domain)')}
            </Row>
            <Row label={tr('Runbook', 'runbook_url')}>
              <span className="break-all font-mono text-[11px]">{compiled.runbook_url || '—'}</span>
            </Row>
          </div>

          <div className="grid gap-3 lg:grid-cols-2">
            <div className="min-w-0">
              <div className="mb-1 text-[11px] text-zinc-500">{tr('条件', 'conditions_json')}</div>
              <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded border border-zinc-800/60 bg-zinc-950/60 px-3 py-2 font-mono text-[11px] text-zinc-300">
                {jsonBlock(compiled.conditions_json)}
              </pre>
            </div>
            <div className="min-w-0">
              <div className="mb-1 text-[11px] text-zinc-500">{tr('标签', 'labels_json')}</div>
              <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded border border-zinc-800/60 bg-zinc-950/60 px-3 py-2 font-mono text-[11px] text-zinc-300">
                {jsonBlock(compiled.labels_json)}
              </pre>
            </div>
          </div>
          <p className="text-[11px] text-zinc-500">
            {tr(
              '预览与实际下发调用同一个编译函数，结果逐字节一致。',
              'Preview and dispatch call the same compile function, so the output is byte-identical.',
            )}
          </p>
        </div>
      ) : null}

      {!compiled && !error ? (
        <p className="mt-3 text-xs text-zinc-500">{tr('尚未编译。', 'Nothing compiled yet.')}</p>
      ) : null}
    </Card>
  );
}
