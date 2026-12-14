import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { BookOpen, Search, ShieldAlert } from 'lucide-react';
import { Button, Input, PageHeader } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  getKnowledgeEntry,
  incKnowledgeHit,
  searchKnowledge,
  type KnowledgeEntryView,
  type KnowledgeSearchResult,
} from '@/api/mechops';

/**
 * 知识检索的最小页（T-45 / FR-601-602）。
 *
 * ⚠️ **这不是知识库的最终形态**：T-54 会整体替换它（CRUD + 审核队列 + 段落
 * 编辑）。本页只做三件事，而每一件都对着一条验收项：
 *
 *   ① 检索框 → 调 `GET /knowledge/search`（验收：能查）
 *   ② 答案段落 + 可点击引用（验收：引用可点击 → 落地到条目详情的那一段）
 *   ③ 拒答态 + `retrieval_mode` 角标（验收：无证据拒答 / 降级要标出来）
 *
 * 三个渲染细节都是有意为之：
 *
 *   · **拒答用中性提示，不用红色报错**：没有匹配的知识是正常结果（后端回 200），
 *     红色会让人以为系统坏了，而拒答的 message 里已经写了下一步。
 *   · **`degraded` 的四种原因分开写文案**："没配密钥"（找运维配
 *     ONGRID_EMBEDDING_API_KEY）与"向量库挂了"（查 Qdrant）是两个不同的动作，
 *     合成一句会让排查方向反。
 *   · **`weak` 引用显式标注**：below_threshold 时后端仍给线索，但它绝不能
 *     被当成处置依据 —— 那就是"拒答但不隐瞒线索"的边界。
 */
export default function MeChopsKnowledge() {
  const { tr } = useI18n();
  const [searchParams, setSearchParams] = useSearchParams();
  const selectedCode = searchParams.get('code') ?? '';

  const [q, setQ] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [result, setResult] = useState<KnowledgeSearchResult | null>(null);

  const [entry, setEntry] = useState<KnowledgeEntryView | null>(null);
  const [entryError, setEntryError] = useState<unknown>(null);

  // 引用 URL 带 ?code=#anchor —— 点开就落到那一段（hash 由浏览器滚）。
  useEffect(() => {
    if (!selectedCode) {
      setEntry(null);
      setEntryError(null);
      return;
    }
    let cancelled = false;
    void getKnowledgeEntry(selectedCode)
      .then((data) => {
        if (!cancelled) {
          setEntry(data);
          setEntryError(null);
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setEntryError(err);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [selectedCode]);

  const runSearch = useCallback(async () => {
    const keyword = q.trim();
    if (!keyword) return;
    setLoading(true);
    try {
      setResult(await searchKnowledge({ q: keyword }));
      setError(null);
    } catch (err) {
      setError(err);
      setResult(null);
    } finally {
      setLoading(false);
    }
  }, [q]);

  /**
   * openCitation 记一次"被点开"，然后跳到条目详情（同一页，带 code + anchor）。
   *
   * `hit_count` 只在**点开**时累加（不是检索时）：一条好知识每分钟被搜到几十次，
   * 在检索路径上 UPDATE 会让热点行变成写放大，而"被点开"也更接近"被采纳"。
   */
  const openCitation = useCallback(
    (code: string, anchor: string) => {
      void incKnowledgeHit(code);
      setSearchParams({ code, _: String(Date.now()) }, { replace: false });
      // 详情面板的内容由上面的 effect 拉取；anchor 用于滚动到具体段落。
      // 两个判断都不是防御性噪音：jsdom 没有 scrollIntoView，而详情面板在
      // 请求回来之前还没有那个 id —— 少任何一个判断都会在测试里抛未捕获异常
      // （它不会让用例变红，只会污染运行结果）。
      window.setTimeout(() => {
        const el = document.getElementById(anchor);
        if (el && typeof el.scrollIntoView === 'function') {
          el.scrollIntoView({ behavior: 'smooth', block: 'center' });
        }
      }, 120);
    },
    [setSearchParams],
  );

  const degradedLabel = useMemo(() => {
    if (!result || !result.degraded) return '';
    switch (result.degraded) {
      case 'embedder_unconfigured':
        return tr('关键词检索（未配置向量模型）', 'Keyword search (no embedding model configured)');
      case 'qdrant_unavailable':
        return tr('关键词检索（向量库不可用）', 'Keyword search (vector store unavailable)');
      case 'index_lagging':
        return tr('关键词检索（索引尚未跟上，刚发布的内容已可用）', 'Keyword search (index catching up)');
      case 'index_stale':
        return tr('关键词检索（索引里有已下架的内容，已排除）', 'Keyword search (stale index entries excluded)');
      default:
        return result.degraded;
    }
  }, [result, tr]);

  const sections = result?.answer?.sections ?? [];

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('知识库', 'Knowledge base')}
        subtitle={tr(
          '按故障现象检索已发布的处置经验；没有匹配内容时系统会明确拒答，不会编造答案',
          'Search published handling experience by symptom. When nothing matches, the system refuses explicitly instead of inventing an answer',
        )}
      />

      <div className="space-y-4 px-6 py-4">
        <div className="flex items-center gap-2">
          <Input
            value={q}
            onChange={(e) => setQ(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') void runSearch();
            }}
            placeholder={tr('例如：栏杆机 不落杆', 'e.g. lane barrier not lowering')}
            aria-label={tr('检索词', 'Search keywords')}
          />
          <Button onClick={() => void runSearch()} disabled={loading}>
            <Search size={14} className="mr-1" />
            {loading ? tr('检索中…', 'Searching…') : tr('检索', 'Search')}
          </Button>
        </div>

        {error ? (
          <p className="text-xs text-red-300">{tr('检索失败，请稍后重试', 'Search failed, please retry')}</p>
        ) : null}

        {result ? (
          <>
            <div className="flex flex-wrap items-center gap-2 text-[11px] text-zinc-400">
              <span className="rounded border border-zinc-700 bg-zinc-800/40 px-1.5 py-0.5">
                {result.retrieval_mode === 'vector'
                  ? tr('语义检索', 'Semantic search')
                  : tr('关键词检索', 'Keyword search')}
              </span>
              {degradedLabel ? (
                <span className="rounded border border-amber-500/30 bg-amber-500/10 px-1.5 py-0.5 text-amber-300">
                  {degradedLabel}
                </span>
              ) : null}
              <span>{tr(`命中 ${result.total} 段`, `${result.total} segments`)}</span>
              <span className="font-mono">{result.took_ms}ms</span>
              <span className="font-mono">min_score {result.min_score}</span>
            </div>

            {result.refusal.refused ? (
              <div className="flex items-start gap-2 rounded border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-xs text-amber-200">
                <ShieldAlert size={16} className="mt-0.5 shrink-0" />
                <div>
                  <div className="font-medium">{tr('本次不作答', 'No answer this time')}</div>
                  <div className="text-amber-200/80">{result.refusal.message}</div>
                </div>
              </div>
            ) : null}

            {sections.length > 0 ? (
              <div className="space-y-3">
                {sections.map((s) => (
                  <div key={`${s.entry_code}-${s.anchor}`} className="rounded border border-zinc-800 bg-zinc-900/40 p-3">
                    <div className="mb-1 text-xs font-medium text-zinc-200">{s.heading}</div>
                    <p className="whitespace-pre-wrap text-sm text-zinc-300">{s.text}</p>
                  </div>
                ))}
              </div>
            ) : null}

            {result.citations.length > 0 ? (
              <div className="space-y-2">
                <div className="text-[11px] uppercase tracking-wide text-zinc-500">
                  {tr('引用', 'Citations')}
                </div>
                {result.citations.map((c, i) => (
                  <button
                    key={`${c.entry_code}-${c.anchor}-${i}`}
                    type="button"
                    onClick={() => openCitation(c.entry_code, c.anchor)}
                    className="block w-full rounded border border-zinc-800 bg-zinc-900/30 px-3 py-2 text-left hover:border-zinc-700"
                  >
                    <div className="flex flex-wrap items-center gap-2 text-xs text-zinc-300">
                      <BookOpen size={13} />
                      <span className="font-medium">{c.title}</span>
                      <span className="font-mono text-[11px] text-zinc-500">
                        {c.entry_code} v{c.version} · {c.heading}
                      </span>
                      {c.weak ? (
                        <span className="rounded border border-amber-500/30 bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-300">
                          {tr('相关度不足，仅供参考', 'Weak match, reference only')}
                        </span>
                      ) : null}
                    </div>
                    <div className="mt-1 text-xs text-zinc-400">{c.snippet}</div>
                  </button>
                ))}
              </div>
            ) : null}
          </>
        ) : null}

        {selectedCode ? (
          <div className="rounded border border-zinc-800 bg-zinc-900/40 p-3">
            <div className="mb-2 flex items-center justify-between">
              <div className="text-xs text-zinc-400">
                {tr('条目详情', 'Entry')} <span className="font-mono">{selectedCode}</span>
              </div>
              <Link
                to="/mechops/knowledge"
                className="text-[11px] text-sky-400 hover:underline"
                onClick={() => setSearchParams({})}
              >
                {tr('返回检索', 'Back to search')}
              </Link>
            </div>
            {entryError ? (
              <p className="text-xs text-red-300">{tr('条目读取失败（可能已删除）', 'Entry unavailable (it may have been deleted)')}</p>
            ) : entry ? (
              <div className="space-y-2">
                <div className="text-sm font-medium text-zinc-200">
                  {entry.title} <span className="font-mono text-[11px] text-zinc-500">v{entry.version}</span>
                </div>
                <Section id="symptom" heading={tr('典型症状', 'Symptom')} text={entry.symptom} />
                <Section id="cause" heading={tr('原因判断', 'Cause')} text={entry.cause} />
                <Section id="actions" heading={tr('处置步骤', 'Actions')} text={entry.actions.map((a, i) => `${i + 1}. ${a}`).join('\n')} />
                <Section id="conditions" heading={tr('适用条件', 'Conditions')} text={entry.conditions.join('\n')} />
              </div>
            ) : (
              <p className="text-xs text-zinc-500">{tr('加载中…', 'Loading…')}</p>
            )}
          </div>
        ) : null}
      </div>
    </div>
  );
}

/**
 * Section 渲染一段正文，`id` 就是后端引用的锚点（`#symptom` / `#cause` / …）。
 *
 * 锚点 id 必须与后端 `KnowledgeAnchor*` 常量逐字相同：引用 URL 就是
 * `/mechops/knowledge?code=...#cause`，id 一旦漂了，点开引用只会停在页首。
 */
function Section({ id, heading, text }: { id: string; heading: string; text: string }) {
  if (!text) return null;
  return (
    <div id={id}>
      <div className="text-[11px] uppercase tracking-wide text-zinc-500">{heading}</div>
      <p className="whitespace-pre-wrap text-sm text-zinc-300">{text}</p>
    </div>
  );
}
