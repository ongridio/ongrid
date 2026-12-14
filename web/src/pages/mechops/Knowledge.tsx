import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import {
  BookOpen,
  CheckCheck,
  Library,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  ShieldAlert,
  Trash2,
} from 'lucide-react';
import {
  Button,
  Card,
  Checkbox,
  Chip,
  Input,
  Label,
  PageHeader,
  PaginationFooter,
  Select,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  Textarea,
} from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useDialogs } from '@/components/ui/useDialogs';
import { useI18n } from '@/i18n/locale';
import {
  archiveKnowledgeEntry,
  createKnowledgeEntry,
  deleteKnowledgeEntry,
  getKnowledgeEntry,
  incKnowledgeHit,
  listKnowledgeCandidates,
  listKnowledgeEntries,
  publishKnowledgeEntry,
  reindexKnowledgeEntry,
  restoreKnowledgeEntry,
  searchKnowledge,
  updateKnowledgeEntry,
  type KnowledgeCandidateGroup,
  type KnowledgeEntryPatch,
  type KnowledgeEntryView,
  type KnowledgeSearchResult,
} from '@/api/mechops';
import { menuCanWrite, useMechopsPermissions } from '@/store/mechopsPermissions';
import { InCardEmpty, MeTable, PageEmpty, blockState, errorText, formatTime } from './_shared';

/**
 * 知识库（T-54：T-45 的最小检索页的完整形态）—— FR-601 / FR-602。
 *
 * 三个 Tab 各自回答一个问题，**不合并**：
 *
 *   检索      "现场遇到一个现象，库里有能用的处置经验吗"
 *             保留 T-45 的四条验收：引用可点击（跳 ?code=#anchor 落到只读详情）、
 *             拒答态（answer=null + refusal{reason,message}）、retrieval_mode 与
 *             degraded 角标。这些**一个字都没改** —— 它们就是验收原文。
 *   条目      "库里现在有哪些条目、哪条还等着审、正文是什么"
 *             草稿 → 审核发布 → 归档 → 恢复，全在 `knowledge:write`（只有 A）下。
 *   候选      "复盘里有人提了知识候选，还没变成条目"
 *             候选**不是行**（工单 review_json 的数组元素），所以能不能采纳由
 *             `promoted_entry_code` / `blocked_reason` 决定，点采纳才建条目。
 *
 * 三处刻意的取舍：
 *
 *   · **审核意见一律要求 ≥5 字**（approve 与 reject 都是）。后端只在"自审"
 *     （created_by == 审核人）时强制，而前端**拿不到调用者 id** —— 与其猜，不如
 *     把要求写在明面上：提交前的门槛比后端更严，永远不会让一次本该成功的审核
 *     被 400 打回，R-2 的"自审留痕"也不可能被漏掉。
 *   · **详情是只读的、且由 URL 驱动**（`?code=`）。它是引用的落点，所以放在
 *     Tab 之外、整页共用：点引用与点"查看"走的是同一条路径，只有一份实现。
 *   · **`hit_count` 只在点开引用时累加**（不是检索时）：一条好知识每分钟被搜到
 *     几十次，在检索路径上 UPDATE 会让热点行变成写放大。
 */

/** SELF_PATH 必须是后端菜单里的精确路径（menuCanWrite 按它取 can_write）。 */
const SELF_PATH = '/mechops/knowledge';
const PAGE_SIZE = 20;
/** 自审留痕（裁决 R-2）要求审核意见至少 5 字。 */
const REVIEW_NOTE_MIN = 5;

type TabKey = 'search' | 'entries' | 'candidates';

/** EntryDraft 是表单里的**文本**形态（多行项一行一条、标签逗号分隔）。 */
type EntryDraft = {
  title: string;
  fault_code: string;
  resource_type: string;
  symptom: string;
  cause: string;
  actions: string;
  conditions: string;
  tags: string;
};

const EMPTY_DRAFT: EntryDraft = {
  title: '',
  fault_code: '',
  resource_type: '',
  symptom: '',
  cause: '',
  actions: '',
  conditions: '',
  tags: '',
};

/** draftOf 把既有条目摊成表单初值（编辑态用）。 */
function draftOf(entry: KnowledgeEntryView): EntryDraft {
  return {
    title: entry.title ?? '',
    fault_code: entry.fault_code ?? '',
    resource_type: entry.resource_type ?? '',
    symptom: entry.symptom ?? '',
    cause: entry.cause ?? '',
    actions: (entry.actions ?? []).join('\n'),
    conditions: (entry.conditions ?? []).join('\n'),
    tags: (entry.tags ?? []).join(', '),
  };
}

/** linesOf 把"一行一条"的文本切成数组（空行丢弃）。 */
function linesOf(raw: string): string[] {
  return raw
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '');
}

/** tagsOf 按中英文逗号切标签，并去重（同一标签重复出现没有意义）。 */
function tagsOf(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(/[,，]/)) {
    const tag = part.trim();
    if (tag !== '' && !seen.has(tag)) {
      seen.add(tag);
      out.push(tag);
    }
  }
  return out;
}

/**
 * patchOf 只把**改动过的字段**放进 PATCH。
 *
 * 全量发送会把"只想改标签"顺手变成"改正文"—— 而改正文会把条目退回 draft 并清空
 * 审核证据（后端 200 + requires_review）。用户没碰过正文却被打回草稿，是这一页最
 * 容易制造出来的假故障。
 */
function patchOf(base: EntryDraft, next: EntryDraft): KnowledgeEntryPatch {
  const patch: KnowledgeEntryPatch = {};
  if (next.title !== base.title) patch.title = next.title.trim();
  if (next.fault_code !== base.fault_code) patch.fault_code = next.fault_code.trim();
  if (next.resource_type !== base.resource_type) patch.resource_type = next.resource_type.trim();
  if (next.symptom !== base.symptom) patch.symptom = next.symptom;
  if (next.cause !== base.cause) patch.cause = next.cause;
  if (next.actions !== base.actions) patch.actions = linesOf(next.actions);
  if (next.conditions !== base.conditions) patch.conditions = linesOf(next.conditions);
  if (next.tags !== base.tags) patch.tags = tagsOf(next.tags);
  return patch;
}

const STATUS_LABELS: Record<string, [string, string]> = {
  draft: ['草稿', 'Draft'],
  published: ['已发布', 'Published'],
  archived: ['已归档', 'Archived'],
};

function statusTone(status: string): 'default' | 'success' | 'warning' {
  if (status === 'published') return 'success';
  if (status === 'draft') return 'warning';
  return 'default';
}

export default function MeChopsKnowledge() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();
  const canWrite = menuCanWrite(perm.view, SELF_PATH);
  const [searchParams, setSearchParams] = useSearchParams();
  const selectedCode = searchParams.get('code') ?? '';
  const { confirmAction, promptAction, dialog } = useDialogs();

  const [tab, setTab] = useState<TabKey>('search');

  // ---- 检索（T-45，逐字保留） -------------------------------------------
  const [q, setQ] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [result, setResult] = useState<KnowledgeSearchResult | null>(null);

  // ---- 只读详情（引用与"查看"的共同落点） -------------------------------
  const [entry, setEntry] = useState<KnowledgeEntryView | null>(null);
  const [entryError, setEntryError] = useState<unknown>(null);
  /**
   * pendingAnchor 是"这次引用点的是哪一段"，等条目渲染出来再滚（O-2）。
   *
   * 以前这里是一个 `setTimeout(…, 120)`：真实网络里条目请求 >120ms 时，
   * `getElementById(anchor)` 拿到的是 null —— 引用能打开详情，但滚不到那一段。
   * 而 jsdom 里 MSW 是瞬时的，所以任何单测都看不见这个坑（"引用可点击"这条
   * 验收只成立了一半）。固定延时不是解法（改成 300ms 只是把概率调小），
   * 正确做法是**等数据到了再滚**：见下面的 anchor effect。
   */
  const [pendingAnchor, setPendingAnchor] = useState('');
  /** anchorHit 是"刚刚落到的那一段"，用于给那一段加一层可辨认的底色。 */
  const [anchorHit, setAnchorHit] = useState('');

  // ---- 条目列表 ---------------------------------------------------------
  const [entries, setEntries] = useState<KnowledgeEntryView[]>([]);
  const [entriesTotal, setEntriesTotal] = useState(0);
  const [entriesPage, setEntriesPage] = useState(0);
  const [entriesLoading, setEntriesLoading] = useState(false);
  const [entriesError, setEntriesError] = useState<unknown>(null);
  const [entriesLoaded, setEntriesLoaded] = useState(false);
  const [statusFilter, setStatusFilter] = useState('');
  const [selfOnly, setSelfOnly] = useState(false);
  const [listQuery, setListQuery] = useState('');
  const [appliedQuery, setAppliedQuery] = useState('');

  // ---- 候选队列 ---------------------------------------------------------
  const [candidates, setCandidates] = useState<KnowledgeCandidateGroup[]>([]);
  const [candidatesTotal, setCandidatesTotal] = useState(0);
  const [candidatesLoading, setCandidatesLoading] = useState(false);
  const [candidatesError, setCandidatesError] = useState<unknown>(null);
  const [candidatesLoaded, setCandidatesLoaded] = useState(false);

  // ---- 写操作 -----------------------------------------------------------
  const [busy, setBusy] = useState(false);
  const [writeError, setWriteError] = useState('');
  const [notice, setNotice] = useState('');
  const [formState, setFormState] = useState<{
    mode: 'create' | 'edit';
    code: string;
    draft: EntryDraft;
    source?: { order_id: number; candidate_index: number };
    sourceLabel?: string;
  } | null>(null);
  const [formError, setFormError] = useState('');
  const [formNonce, setFormNonce] = useState(0);
  const [reviewTarget, setReviewTarget] = useState<KnowledgeEntryView | null>(null);
  const [reviewError, setReviewError] = useState('');

  // 引用 URL 带 ?code=#anchor —— 点开就落到那一段（hash 由浏览器滚）。
  useEffect(() => {
    if (!selectedCode) {
      setEntry(null);
      setEntryError(null);
      setAnchorHit('');
      return;
    }
    // 换条目时先把上一条清掉：不清的话，新的一条还在路上时详情面板里显示的是
    // **上一条的正文**，而下面的 anchor effect 也会把锚点算到错的那一条上。
    setEntry((cur) => (cur && cur.entry_code === selectedCode ? cur : null));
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

  /**
   * 落到引用那一段：**等 entry 真的到齐了再滚**（O-2）。
   *
   * 三个条件逐条都是必要的：
   *   · `pendingAnchor` 为空 = 这次不是引用（是"查看"/"编辑后刷新"），不该滚；
   *   · `entry` 还没到 / 到的不是 `selectedCode` 那一条 = 段落元素还不存在；
   *   · 段落没文本时 `Section` 会 return null（那一段是空的）—— 找不到就放弃，
   *     并把 pendingAnchor 清掉，免得留下一个"以后每次渲染都重试"的悬挂状态。
   *
   * `typeof scrollIntoView === 'function'` 是给 jsdom 的：那里没有这个方法，
   * 少这个判断会在测试里抛未捕获异常（不会红，但污染运行结果）。
   */
  useEffect(() => {
    if (!pendingAnchor) return;
    if (!entry || entry.entry_code !== selectedCode) return;
    const el = document.getElementById(pendingAnchor);
    if (!el) {
      setPendingAnchor('');
      return;
    }
    if (typeof el.scrollIntoView === 'function') {
      el.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }
    setAnchorHit(pendingAnchor);
    setPendingAnchor('');
  }, [pendingAnchor, entry, selectedCode]);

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
   *
   * 滚动**不在这里做**：这里只记下 anchor，等 entry 到齐之后由上面的 anchor
   * effect 滚（旧实现在这里 `setTimeout(…,120)` 等元素出现，慢网络下必然落空）。
   */
  const openCitation = useCallback(
    (code: string, anchor: string) => {
      void incKnowledgeHit(code);
      setAnchorHit('');
      setPendingAnchor(anchor);
      setSearchParams({ code, _: String(Date.now()) }, { replace: false });
    },
    [setSearchParams],
  );

  /** openDetail 只开详情、不滚段落（条目列表的"查看"走这条）。 */
  const openDetail = useCallback(
    (code: string) => {
      setPendingAnchor('');
      setAnchorHit('');
      setSearchParams({ code, _: String(Date.now()) }, { replace: false });
    },
    [setSearchParams],
  );

  const loadEntries = useCallback(
    async (page = entriesPage, opts?: { status?: string; selfOnly?: boolean; query?: string }) => {
      const status = opts?.status ?? statusFilter;
      const self = opts?.selfOnly ?? selfOnly;
      const text = opts?.query ?? appliedQuery;
      setEntriesLoading(true);
      try {
        const data = await listKnowledgeEntries({
          status: status || undefined,
          q: text.trim() || undefined,
          self_reviewed: self ? 'true' : undefined,
          page: page + 1,
          page_size: PAGE_SIZE,
        });
        setEntries(data.items ?? []);
        setEntriesTotal(data.total ?? 0);
        setEntriesPage(page);
        setEntriesError(null);
        setEntriesLoaded(true);
      } catch (err) {
        setEntriesError(err);
        setEntriesLoaded(true);
      } finally {
        setEntriesLoading(false);
      }
    },
    [appliedQuery, entriesPage, selfOnly, statusFilter],
  );

  const loadCandidates = useCallback(async () => {
    setCandidatesLoading(true);
    try {
      const data = await listKnowledgeCandidates({ limit: 50 });
      setCandidates(data.items ?? []);
      setCandidatesTotal(data.total ?? 0);
      setCandidatesError(null);
      setCandidatesLoaded(true);
    } catch (err) {
      setCandidatesError(err);
      setCandidatesLoaded(true);
    } finally {
      setCandidatesLoading(false);
    }
  }, []);

  // 每个 Tab 的数据**进入时才拉**：一次进页面不该打三条接口，而那三条里任意一条
  // 失败都会让首屏出现一条与被看的 Tab 无关的报错。
  useEffect(() => {
    if (tab === 'entries' && !entriesLoaded) void loadEntries(0);
  }, [tab, entriesLoaded, loadEntries]);

  useEffect(() => {
    if (tab === 'candidates' && !candidatesLoaded) void loadCandidates();
  }, [tab, candidatesLoaded, loadCandidates]);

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
  const hasEntryFilters = statusFilter !== '' || selfOnly || appliedQuery.trim() !== '';
  const entriesState = blockState({
    error: entriesError,
    rowCount: entries.length,
    loading: entriesLoading,
    hasFilters: hasEntryFilters,
  });
  const candidatesState = blockState({
    error: candidatesError,
    rowCount: candidates.length,
    loading: candidatesLoading,
  });

  /** clearEntryFilters 回到默认范围并重置分页（筛选无结果时的"清除筛选"）。 */
  function clearEntryFilters() {
    setStatusFilter('');
    setSelfOnly(false);
    setListQuery('');
    setAppliedQuery('');
    void loadEntries(0, { status: '', selfOnly: false, query: '' });
  }

  /** openCreate 打开新建表单；`source` 非空表示"采纳某张单的某条候选"。 */
  function openCreate(source?: { order_id: number; candidate_index: number }, draft?: Partial<EntryDraft>, label?: string) {
    setFormError('');
    setFormNonce((n) => n + 1);
    setFormState({
      mode: 'create',
      code: '',
      draft: { ...EMPTY_DRAFT, ...(draft ?? {}) },
      source,
      sourceLabel: label,
    });
  }

  function openEdit(target: KnowledgeEntryView) {
    setFormError('');
    setFormNonce((n) => n + 1);
    setFormState({ mode: 'edit', code: target.entry_code, draft: draftOf(target) });
  }

  /** applyEntry 把一次写操作的结果同步进列表与详情（避免"保存了但列表还是旧值"）。 */
  function applyEntry(next: KnowledgeEntryView) {
    setEntries((rows) => rows.map((row) => (row.entry_code === next.entry_code ? next : row)));
    setEntry((cur) => (cur && cur.entry_code === next.entry_code ? next : cur));
  }

  /** submitCreate 新建条目 —— 只建草稿，发布走审核（"发布需审核"是验收原文）。 */
  async function submitCreate(draft: EntryDraft) {
    setBusy(true);
    setFormError('');
    try {
      const created = await createKnowledgeEntry({
        title: draft.title.trim(),
        symptom: draft.symptom,
        cause: draft.cause,
        actions: linesOf(draft.actions),
        conditions: linesOf(draft.conditions),
        tags: tagsOf(draft.tags),
        fault_code: draft.fault_code.trim(),
        resource_type: draft.resource_type.trim(),
        source: formState?.source,
      });
      setFormState(null);
      setNotice(
        tr(
          `已创建 ${created.entry_code}（草稿），需要审核发布后才能被检索到`,
          `${created.entry_code} created as draft; it becomes searchable after review`,
        ),
      );
      // 候选队列与条目列表的可见内容都变了（候选行会变成"已采纳"）。把两个
      // loaded 标记翻回 false 就够了：两处 useEffect 会在下一次渲染各自重拉一次
      // —— 再手动调一次 loadEntries 只会把同一条接口打两遍。
      setCandidatesLoaded(false);
      setEntriesLoaded(false);
    } catch (err) {
      setFormError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function submitEdit(base: EntryDraft, draft: EntryDraft) {
    if (!formState) return;
    const patch = patchOf(base, draft);
    if (Object.keys(patch).length === 0) {
      setFormError(tr('没有改动任何字段', 'Nothing has changed'));
      return;
    }
    setBusy(true);
    setFormError('');
    try {
      const updated = await updateKnowledgeEntry(formState.code, patch);
      setFormState(null);
      applyEntry(updated);
      setNotice(
        updated.requires_review
          ? tr(
              `已保存 ${updated.entry_code}：正文有变更，条目已退回草稿，需要重新审核发布`,
              `${updated.entry_code} saved: the body changed, so the entry is back in draft and needs review again`,
            )
          : tr(`已保存 ${updated.entry_code}`, `${updated.entry_code} saved`),
      );
      void loadEntries(entriesPage);
    } catch (err) {
      setFormError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function submitReview(decision: 'approve' | 'reject', note: string) {
    if (!reviewTarget) return;
    setBusy(true);
    setReviewError('');
    try {
      const updated = await publishKnowledgeEntry(reviewTarget.entry_code, { decision, note });
      setReviewTarget(null);
      applyEntry(updated);
      setNotice(
        decision === 'approve'
          ? tr(
              `已发布 ${updated.entry_code} v${updated.version}${updated.self_reviewed ? '（自审，已留痕）' : ''}`,
              `${updated.entry_code} v${updated.version} published${updated.self_reviewed ? ' (self-reviewed, recorded)' : ''}`,
            )
          : tr(
              `已驳回 ${updated.entry_code}（驳回不改库，过程已留痕）`,
              `${updated.entry_code} rejected (nothing was written; the decision is audited)`,
            ),
      );
      void loadEntries(entriesPage);
    } catch (err) {
      setReviewError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function archiveEntry(target: KnowledgeEntryView) {
    const reason = await promptAction(
      tr(
        `归档 ${target.entry_code}？归档后不会出现在检索结果里，可写一句原因（会进审计）`,
        `Archive ${target.entry_code}? It leaves search results. You may add a reason (it is audited)`,
      ),
      '',
    );
    if (reason === null) return;
    setBusy(true);
    setWriteError('');
    try {
      const updated = await archiveKnowledgeEntry(target.entry_code, reason.trim());
      applyEntry(updated);
      setNotice(tr(`已归档 ${updated.entry_code}`, `${updated.entry_code} archived`));
      void loadEntries(entriesPage);
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function restoreEntry(target: KnowledgeEntryView) {
    setBusy(true);
    setWriteError('');
    try {
      const updated = await restoreKnowledgeEntry(target.entry_code);
      applyEntry(updated);
      setNotice(
        tr(
          `已恢复 ${updated.entry_code} 为草稿（恢复不会直接回已发布，需要重新审核）`,
          `${updated.entry_code} restored to draft (restore never republishes directly)`,
        ),
      );
      void loadEntries(entriesPage);
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function reindexEntry(target: KnowledgeEntryView) {
    setBusy(true);
    setWriteError('');
    try {
      const updated = await reindexKnowledgeEntry(target.entry_code);
      applyEntry(updated);
      setNotice(tr(`已把 ${updated.entry_code} 标记为待重建索引`, `${updated.entry_code} queued for reindex`));
      void loadEntries(entriesPage);
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function removeEntry(target: KnowledgeEntryView) {
    const ok = await confirmAction(
      tr(
        `删除 ${target.entry_code}？只允许删除草稿或已归档的条目，已发布的条目要先归档。`,
        `Delete ${target.entry_code}? Only drafts and archived entries can be deleted; archive a published entry first.`,
      ),
    );
    if (!ok) return;
    setBusy(true);
    setWriteError('');
    try {
      await deleteKnowledgeEntry(target.entry_code);
      setEntries((rows) => rows.filter((row) => row.entry_code !== target.entry_code));
      if (selectedCode === target.entry_code) setSearchParams({});
      setNotice(tr(`已删除 ${target.entry_code}`, `${target.entry_code} deleted`));
      void loadEntries(entriesPage);
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('知识库', 'Knowledge base')}
        subtitle={tr(
          '按故障现象检索已发布的处置经验；没有匹配内容时系统会明确拒答，不会编造答案',
          'Search published handling experience by symptom. When nothing matches, the system refuses explicitly instead of inventing an answer',
        )}
        actions={
          <>
            <Button
              variant="ghost"
              onClick={() => {
                if (tab === 'entries') void loadEntries(entriesPage);
                else if (tab === 'candidates') void loadCandidates();
                else if (q.trim()) void runSearch();
              }}
            >
              <RefreshCw size={14} className="mr-1" />
              {tr('刷新', 'Refresh')}
            </Button>
            {canWrite ? (
              <Button variant="primary" onClick={() => openCreate()}>
                <Plus size={14} className="mr-1" />
                {tr('新建条目', 'New entry')}
              </Button>
            ) : null}
          </>
        }
      />

      <div className="space-y-4 px-6 py-4">
        {notice ? (
          <div
            role="status"
            className="flex items-start gap-2 rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200"
          >
            <span className="min-w-0 break-words">{notice}</span>
            <Button variant="subtle" size="sm" className="ml-auto" onClick={() => setNotice('')}>
              {tr('知道了', 'Dismiss')}
            </Button>
          </div>
        ) : null}

        {writeError ? (
          <div
            role="alert"
            className="flex items-start gap-2 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200"
          >
            <span className="min-w-0 break-words">{writeError}</span>
            <Button variant="subtle" size="sm" className="ml-auto" onClick={() => setWriteError('')}>
              {tr('知道了', 'Dismiss')}
            </Button>
          </div>
        ) : null}

        <Tabs value={tab} onValueChange={(v) => setTab(String(v) as TabKey)}>
          <TabsList className="mb-4">
            <TabsTrigger value="search">
              <Search size={14} />
              {tr('检索', 'Search')}
            </TabsTrigger>
            <TabsTrigger value="entries">
              <Library size={14} />
              {tr('条目', 'Entries')}
            </TabsTrigger>
            <TabsTrigger value="candidates">
              <CheckCheck size={14} />
              {tr('候选队列', 'Candidates')}
            </TabsTrigger>
          </TabsList>

          {/* ① 检索：T-45 的四条验收（引用可点击 / 拒答态 / 降级角标）逐字保留。 */}
          <TabsContent value="search" className="space-y-4">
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
                      <div
                        key={`${s.entry_code}-${s.anchor}`}
                        className="rounded border border-zinc-800 bg-zinc-900/40 p-3"
                      >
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
          </TabsContent>

          {/* ② 条目：列表 + 审核发布 + 归档恢复。 */}
          <TabsContent value="entries" className="space-y-3">
            <div className="flex flex-wrap items-end gap-2">
              <div className="w-40">
                <Label htmlFor="kb-status">{tr('状态', 'Status')}</Label>
                <Select
                  id="kb-status"
                  label={tr('状态', 'Status')}
                  className="w-full"
                  value={statusFilter}
                  onValueChange={(v) => setStatusFilter(String(v))}
                  options={[
                    { value: '', label: tr('全部', 'All') },
                    { value: 'draft', label: tr('草稿', 'Draft') },
                    { value: 'published', label: tr('已发布', 'Published') },
                    { value: 'archived', label: tr('已归档', 'Archived') },
                  ]}
                />
              </div>
              <div className="min-w-0 flex-1">
                <Label htmlFor="kb-query">{tr('按标题 / 症状 / 原因筛选', 'Filter by title / symptom / cause')}</Label>
                <Input
                  id="kb-query"
                  value={listQuery}
                  onChange={(e) => setListQuery(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      setAppliedQuery(listQuery);
                      void loadEntries(0, { query: listQuery });
                    }
                  }}
                  placeholder={tr('输入关键词后回车', 'Type a keyword and press Enter')}
                />
              </div>
              <Button
                onClick={() => {
                  setAppliedQuery(listQuery);
                  void loadEntries(0, { query: listQuery });
                }}
                disabled={entriesLoading}
              >
                {entriesLoading ? tr('查询中…', 'Loading…') : tr('查询', 'Apply')}
              </Button>
              <label className="flex items-center gap-2 pb-2 text-xs text-zinc-400">
                <Checkbox
                  checked={selfOnly}
                  onCheckedChange={(checked) => setSelfOnly(checked === true)}
                  aria-label={tr('只看自审上线的条目', 'Only self-reviewed entries')}
                />
                {tr('只看自审上线', 'Self-reviewed only')}
              </label>
              {hasEntryFilters ? (
                <Button variant="ghost" onClick={clearEntryFilters} className="mb-1">
                  {tr('清除筛选', 'Clear filters')}
                </Button>
              ) : null}
            </div>

            {entriesState === 'ready' ? (
              <MeTable
                stickyActions
                head={[
                  tr('编号', 'Code'),
                  tr('标题', 'Title'),
                  tr('状态', 'Status'),
                  tr('版本', 'Version'),
                  tr('故障码', 'Fault code'),
                  tr('命中', 'Hits'),
                  tr('索引', 'Index'),
                  tr('更新时间', 'Updated'),
                  tr('操作', 'Actions'),
                ]}
              >
                {entries.map((row) => (
                  <EntryRow
                    key={row.entry_code}
                    row={row}
                    tr={tr}
                    canWrite={canWrite}
                    busy={busy}
                    onOpen={() => openDetail(row.entry_code)}
                    onEdit={() => openEdit(row)}
                    onReview={() => {
                      setReviewError('');
                      setReviewTarget(row);
                    }}
                    onArchive={() => void archiveEntry(row)}
                    onRestore={() => void restoreEntry(row)}
                    onReindex={() => void reindexEntry(row)}
                    onDelete={() => void removeEntry(row)}
                  />
                ))}
              </MeTable>
            ) : entriesState === 'loading' ? null : (
              <PageEmpty
                /*
                  四个状态必须分开：403 不能渲染成"还没有知识条目" —— 那是在告诉
                  用户"库里是空的"，而真相是"你没有这个权限"（HLD 8.5 / 整页 403
                  同一口径）。所以 forbidden 走 PageForbidden 的同一套文案（
                  `_shared` 的 emptyReasonMeta），不覆盖 title/hint。
                */
                reason={
                  entriesState === 'error'
                    ? 'error'
                    : entriesState === 'forbidden'
                      ? 'forbidden'
                      : entriesState === 'no-result'
                        ? 'no-result'
                        : 'empty'
                }
                error={entriesError}
                title={
                  entriesState === 'no-result'
                    ? tr('没有匹配的条目', 'No entries match the filters')
                    : entriesState === 'empty'
                      ? tr('还没有知识条目', 'No knowledge entries yet')
                      : undefined
                }
                hint={
                  entriesState === 'no-result'
                    ? tr('换一个关键词，或清除筛选后重试', 'Try another keyword, or clear the filters')
                    : entriesState === 'empty'
                      ? tr(
                          '条目要有内容才能被检索到：新建一条草稿，审核发布后即可被检索。',
                          'An entry needs content before it can be found: create a draft, then publish it after review.',
                        )
                      : undefined
                }
                action={
                  entriesState === 'no-result' ? (
                    <Button variant="ghost" onClick={clearEntryFilters}>
                      {tr('清除筛选', 'Clear filters')}
                    </Button>
                  ) : entriesState === 'empty' && canWrite ? (
                    <Button variant="primary" onClick={() => openCreate()}>
                      <Plus size={14} className="mr-1" />
                      {tr('新建条目', 'New entry')}
                    </Button>
                  ) : entriesState === 'error' ? (
                    <Button variant="ghost" onClick={() => void loadEntries(entriesPage)}>
                      {tr('重试', 'Retry')}
                    </Button>
                  ) : undefined
                }
              />
            )}

            <PaginationFooter
              page={entriesPage}
              pageSize={PAGE_SIZE}
              shown={entries.length}
              total={entriesTotal}
              loading={entriesLoading}
              onPageChange={(next) => void loadEntries(next)}
            />
          </TabsContent>

          {/* ③ 候选队列：工单复盘里提的候选，采纳后才变成条目。 */}
          <TabsContent value="candidates" className="space-y-3">
            <p className="text-xs text-zinc-500">
              {tr(
                '候选来自工单复盘，不落库：同一张单最多产出一条知识，已采纳的行会标出来。',
                'Candidates come from work-order reviews and are not stored: each order produces at most one entry, and adopted rows are marked.',
              )}
            </p>

            {candidatesState === 'ready' ? (
              <Card className="divide-y divide-zinc-800/60">
                {candidates.map((group) => (
                  <div key={group.order_id} className="space-y-2 p-3">
                    <div className="flex flex-wrap items-center gap-2 text-xs">
                      <span className="font-mono text-zinc-400">{group.order_no}</span>
                      <span className="font-medium text-zinc-200">{group.order_title}</span>
                      <span className="text-zinc-500">
                        {tr('复盘时间', 'Reviewed')}: {formatTime(group.reviewed_at ?? undefined)}
                      </span>
                      {group.promoted_entry_code ? (
                        <Chip tone="success" dense>
                          {tr('已采纳', 'Adopted')} {group.promoted_entry_code}
                        </Chip>
                      ) : null}
                      {group.blocked_reason ? (
                        <Chip tone="warning" dense>
                          {group.blocked_reason}
                        </Chip>
                      ) : null}
                    </div>

                    {group.candidates.length === 0 ? (
                      <InCardEmpty
                        title={tr('这张单没有知识候选', 'No knowledge candidates in this order')}
                        hint={tr(
                          '复盘时没有勾选"沉淀为知识"，所以没有候选',
                          'Nothing was ticked as "worth documenting" during the review',
                        )}
                      />
                    ) : (
                      <ul className="space-y-2">
                        {group.candidates.map((c) => {
                          const adopted = group.promoted_entry_code !== '';
                          const blocked = group.blocked_reason !== '' || adopted;
                          return (
                            <li
                              key={`${group.order_id}-${c.index}`}
                              className="rounded border border-zinc-800/60 bg-zinc-900/30 p-2"
                            >
                              <div className="flex flex-wrap items-center gap-2">
                                <span className="text-xs font-medium text-zinc-200">{c.title}</span>
                                {c.tags.length > 0 ? (
                                  <span className="text-[11px] text-zinc-500">{c.tags.join(' · ')}</span>
                                ) : null}
                                {canWrite ? (
                                  <Button
                                    size="sm"
                                    className="ml-auto"
                                    disabled={blocked || busy}
                                    onClick={() =>
                                      openCreate(
                                        { order_id: group.order_id, candidate_index: c.index },
                                        {
                                          title: c.title,
                                          symptom: c.body,
                                          tags: c.tags.join(', '),
                                        },
                                        tr(
                                          `来源工单 ${group.order_no} 的第 ${c.index + 1} 条候选`,
                                          `From order ${group.order_no}, candidate #${c.index + 1}`,
                                        ),
                                      )
                                    }
                                  >
                                    <Plus size={12} className="mr-1" />
                                    {tr('采纳为条目', 'Adopt as entry')}
                                  </Button>
                                ) : null}
                              </div>
                              <p className="mt-1 whitespace-pre-wrap text-xs text-zinc-400">{c.body}</p>
                              {adopted ? (
                                <p className="mt-1 text-[11px] text-emerald-300">
                                  {tr(
                                    `这张单已经产出过条目 ${group.promoted_entry_code}`,
                                    `This order already produced entry ${group.promoted_entry_code}`,
                                  )}
                                </p>
                              ) : null}
                            </li>
                          );
                        })}
                      </ul>
                    )}
                  </div>
                ))}
              </Card>
            ) : candidatesState === 'loading' ? null : (
              <PageEmpty
                reason={candidatesState === 'error' ? 'error' : 'empty'}
                error={candidatesError}
                title={
                  candidatesState === 'empty'
                    ? tr('没有待审核的知识候选', 'No knowledge candidates waiting')
                    : undefined
                }
                hint={
                  candidatesState === 'empty'
                    ? tr(
                        '复盘时勾选"沉淀为知识"，候选就会出现在这里（默认只查最近 30 天）。',
                        'Tick "document as knowledge" during a review and the candidate shows up here (last 30 days by default).',
                      )
                    : undefined
                }
                action={
                  candidatesState === 'error' ? (
                    <Button variant="ghost" onClick={() => void loadCandidates()}>
                      {tr('重试', 'Retry')}
                    </Button>
                  ) : undefined
                }
              />
            )}

            {candidatesState === 'ready' ? (
              <div className="text-[11px] text-zinc-600">
                {tr(`窗口内 ${candidatesTotal} 张单有候选`, `${candidatesTotal} orders with candidates in the window`)}
              </div>
            ) : null}
          </TabsContent>
        </Tabs>

        {/* 只读详情：引用的落点，整页共用一份实现。
            anchor id 必须与后端 KnowledgeAnchor* 常量逐字相同 —— 引用 URL 就是
            /mechops/knowledge?code=...#cause，id 一旦漂了，点开引用只会停在页首。 */}
        {selectedCode ? (
          <div className="rounded border border-zinc-800 bg-zinc-900/40 p-3">
            <div className="mb-2 flex items-center justify-between gap-2">
              <div className="text-xs text-zinc-400">
                {tr('条目详情', 'Entry')} <span className="font-mono">{selectedCode}</span>
              </div>
              <div className="flex items-center gap-2">
                {entry && canWrite && entry.status === 'draft' ? (
                  <Button
                    size="sm"
                    onClick={() => {
                      setReviewError('');
                      setReviewTarget(entry);
                    }}
                  >
                    {tr('审核', 'Review')}
                  </Button>
                ) : null}
                {entry && canWrite ? (
                  <Button size="sm" variant="ghost" onClick={() => openEdit(entry)}>
                    <Pencil size={12} className="mr-1" />
                    {tr('编辑', 'Edit')}
                  </Button>
                ) : null}
                <Link
                  to="/mechops/knowledge"
                  className="text-[11px] text-sky-400 hover:underline"
                  onClick={() => setSearchParams({})}
                >
                  {tr('关闭详情', 'Close')}
                </Link>
              </div>
            </div>
            {entryError ? (
              <p className="text-xs text-red-300">
                {tr('条目读取失败（可能已删除）', 'Entry unavailable (it may have been deleted)')}
              </p>
            ) : entry ? (
              <div className="space-y-2">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-sm font-medium text-zinc-200">
                    {entry.title} <span className="font-mono text-[11px] text-zinc-500">v{entry.version}</span>
                  </span>
                  <Chip tone={statusTone(entry.status)} dense>
                    {tr(...(STATUS_LABELS[entry.status] ?? [entry.status, entry.status]))}
                  </Chip>
                  {entry.self_reviewed ? (
                    <Chip tone="warning" dense>
                      {tr('自审上线', 'Self-reviewed')}
                    </Chip>
                  ) : null}
                  <span className="text-[11px] text-zinc-500">
                    {tr('审核人', 'Reviewer')}: {entry.reviewed_by_name || '—'}
                  </span>
                </div>
                <Section
                  id="symptom"
                  heading={tr('典型症状', 'Symptom')}
                  text={entry.symptom}
                  highlighted={anchorHit === 'symptom'}
                />
                <Section
                  id="cause"
                  heading={tr('原因判断', 'Cause')}
                  text={entry.cause}
                  highlighted={anchorHit === 'cause'}
                />
                <Section
                  id="actions"
                  heading={tr('处置步骤', 'Actions')}
                  text={(entry.actions ?? []).map((a, i) => `${i + 1}. ${a}`).join('\n')}
                  highlighted={anchorHit === 'actions'}
                />
                <Section
                  id="conditions"
                  heading={tr('适用条件', 'Conditions')}
                  text={(entry.conditions ?? []).join('\n')}
                  highlighted={anchorHit === 'conditions'}
                />
              </div>
            ) : (
              <p className="text-xs text-zinc-500">{tr('加载中…', 'Loading…')}</p>
            )}
          </div>
        ) : null}
      </div>

      {formState ? (
        <EntryFormModal
          key={`${formState.mode}-${formState.code}-${formNonce}`}
          mode={formState.mode}
          initial={formState.draft}
          sourceLabel={formState.sourceLabel}
          busy={busy}
          error={formError}
          onClose={() => setFormState(null)}
          onSubmit={(draft) => {
            if (formState.mode === 'create') void submitCreate(draft);
            else void submitEdit(formState.draft, draft);
          }}
        />
      ) : null}

      {reviewTarget ? (
        <ReviewModal
          key={reviewTarget.entry_code}
          entry={reviewTarget}
          busy={busy}
          error={reviewError}
          onClose={() => setReviewTarget(null)}
          onSubmit={(decision, note) => void submitReview(decision, note)}
        />
      ) : null}

      {dialog}
    </div>
  );
}

/**
 * EntryRow 是条目列表的一行。
 *
 * 操作按状态给，不按"能干什么"给：草稿只有「审核 / 编辑 / 删除」，已发布只有
 * 「归档 / 重建索引」—— 一个已发布的条目不能被"删除"，因为那会绕过归档留痕
 * （后端也是 409 + 给 archive 动作）。
 */
function EntryRow({
  row,
  tr,
  canWrite,
  busy,
  onOpen,
  onEdit,
  onReview,
  onArchive,
  onRestore,
  onReindex,
  onDelete,
}: {
  row: KnowledgeEntryView;
  tr: (zh: string, en: string) => string;
  canWrite: boolean;
  busy: boolean;
  onOpen(): void;
  onEdit(): void;
  onReview(): void;
  onArchive(): void;
  onRestore(): void;
  onReindex(): void;
  onDelete(): void;
}) {
  const indexTone = row.index?.state === 'indexed' ? 'success' : row.index?.state === 'failed' ? 'danger' : 'default';
  const indexLabel =
    row.index?.state === 'indexed'
      ? tr('已索引', 'Indexed')
      : row.index?.state === 'failed'
        ? tr('索引失败', 'Index failed')
        : tr('待索引', 'Pending');
  return (
    <tr className="border-b border-zinc-800/40 last:border-0">
      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{row.entry_code}</td>
      <td className="min-w-0 px-3 py-2 text-xs text-zinc-200">
        <button type="button" onClick={onOpen} className="text-left hover:text-sky-300 hover:underline">
          {row.title}
        </button>
        {row.self_reviewed ? (
          <Chip tone="warning" dense className="ml-2">
            {tr('自审', 'Self')}
          </Chip>
        ) : null}
      </td>
      <td className="whitespace-nowrap px-3 py-2">
        <Chip tone={statusTone(row.status)} dense>
          {tr(...(STATUS_LABELS[row.status] ?? [row.status, row.status]))}
        </Chip>
      </td>
      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">v{row.version}</td>
      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">{row.fault_code || '—'}</td>
      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{row.hit_count ?? 0}</td>
      <td className="whitespace-nowrap px-3 py-2">
        <Chip
          tone={indexTone}
          dense
          title={row.index?.error ? row.index.error : undefined}
        >
          {indexLabel}
          {row.index?.attempts ? ` ×${row.index.attempts}` : ''}
        </Chip>
      </td>
      <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(row.updated_at)}</td>
      <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
        <div className="flex items-center gap-1">
          <Button size="sm" variant="ghost" onClick={onOpen}>
            {tr('查看', 'View')}
          </Button>
          {canWrite && row.status === 'draft' ? (
            <>
              <Button size="sm" onClick={onReview} disabled={busy}>
                {tr('审核', 'Review')}
              </Button>
              <Button size="sm" variant="ghost" onClick={onEdit} disabled={busy}>
                {tr('编辑', 'Edit')}
              </Button>
            </>
          ) : null}
          {canWrite && row.status === 'published' ? (
            <>
              <Button size="sm" variant="ghost" onClick={onArchive} disabled={busy}>
                {tr('归档', 'Archive')}
              </Button>
              <Button size="sm" variant="ghost" onClick={onReindex} disabled={busy}>
                {tr('重建索引', 'Reindex')}
              </Button>
            </>
          ) : null}
          {canWrite && row.status === 'archived' ? (
            <>
              <Button size="sm" variant="ghost" onClick={onRestore} disabled={busy}>
                {tr('恢复为草稿', 'Restore')}
              </Button>
              <Button size="sm" variant="ghost" onClick={onEdit} disabled={busy}>
                {tr('编辑', 'Edit')}
              </Button>
            </>
          ) : null}
          {canWrite && row.status !== 'published' ? (
            <Button size="sm" variant="dangerGhost" onClick={onDelete} disabled={busy}>
              <Trash2 size={12} aria-hidden />
            </Button>
          ) : null}
        </div>
      </td>
    </tr>
  );
}

/**
 * EntryFormModal 是新建/编辑条目的表单。
 *
 * 只在打开时挂载（父组件条件渲染 + key），所以 `initial` 只在挂载那一刻读一次 ——
 * 不需要"初值变了就重置"的 effect，那个 effect 会在父组件每次重渲染时把用户正在
 * 打字的正文冲掉。
 */
function EntryFormModal({
  mode,
  initial,
  sourceLabel,
  busy,
  error,
  onClose,
  onSubmit,
}: {
  mode: 'create' | 'edit';
  initial: EntryDraft;
  sourceLabel?: string;
  busy: boolean;
  error: string;
  onClose(): void;
  onSubmit(draft: EntryDraft): void;
}) {
  const { tr } = useI18n();
  const [draft, setDraft] = useState<EntryDraft>(initial);
  const [titleTouched, setTitleTouched] = useState(false);
  const titleMissing = draft.title.trim() === '';

  return (
    <Modal
      open
      onClose={onClose}
      size="lg"
      title={mode === 'create' ? tr('新建知识条目', 'New knowledge entry') : tr('编辑知识条目', 'Edit knowledge entry')}
      footer={
        <div className="flex items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            {tr('取消', 'Cancel')}
          </Button>
          <Button
            variant="primary"
            type="submit"
            form="kb-entry-form"
            disabled={busy}
            onClick={() => setTitleTouched(true)}
          >
            {busy ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
          </Button>
        </div>
      }
    >
      <form
        id="kb-entry-form"
        className="space-y-3"
        onSubmit={(event) => {
          event.preventDefault();
          setTitleTouched(true);
          if (titleMissing) return;
          onSubmit(draft);
        }}
      >
        {sourceLabel ? (
          <div className="rounded border border-sky-500/30 bg-sky-500/10 px-3 py-2 text-[11px] text-sky-200">
            {sourceLabel}
          </div>
        ) : null}

        {mode === 'edit' ? (
          <p className="text-[11px] text-amber-300">
            {tr(
              '改动正文（症状 / 原因 / 步骤 / 条件）会把条目退回草稿，需要重新审核发布。',
              'Editing the body (symptom / cause / steps / conditions) sends the entry back to draft and it needs review again.',
            )}
          </p>
        ) : null}

        <div>
          <Label htmlFor="kb-title">{tr('标题（必填）', 'Title (required)')}</Label>
          {/*
            标题用**显式校验**而不是原生 required：页脚按钮在 form 之外（`form=`
            关联），原生气泡挂在输入框上，两种提示会打架；更麻烦的是浏览器会把提交
            整个吃掉，看起来就是"点了保存没反应"。这里与审核弹窗同一套口径：
            aria-invalid + 一行说明。
          */}
          <Input
            id="kb-title"
            value={draft.title}
            onChange={(e) => setDraft({ ...draft, title: e.target.value })}
            onBlur={() => setTitleTouched(true)}
            aria-invalid={titleTouched && titleMissing}
            aria-describedby={titleTouched && titleMissing ? 'kb-title-error' : undefined}
          />
          {titleTouched && titleMissing ? (
            <p id="kb-title-error" className="mt-1 text-[11px] text-red-300">
              {tr('标题必填', 'A title is required')}
            </p>
          ) : null}
        </div>

        <div className="grid gap-3 sm:grid-cols-2">
          <div>
            <Label htmlFor="kb-fault-code">{tr('故障码', 'Fault code')}</Label>
            <Input
              id="kb-fault-code"
              value={draft.fault_code}
              onChange={(e) => setDraft({ ...draft, fault_code: e.target.value })}
            />
          </div>
          <div>
            <Label htmlFor="kb-resource-type">{tr('设备类型', 'Resource type')}</Label>
            <Input
              id="kb-resource-type"
              value={draft.resource_type}
              onChange={(e) => setDraft({ ...draft, resource_type: e.target.value })}
            />
          </div>
        </div>

        <div>
          <Label htmlFor="kb-symptom">{tr('典型症状', 'Symptom')}</Label>
          <Textarea
            id="kb-symptom"
            value={draft.symptom}
            onChange={(e) => setDraft({ ...draft, symptom: e.target.value })}
            rows={3}
          />
        </div>

        <div>
          <Label htmlFor="kb-cause">{tr('原因判断', 'Cause')}</Label>
          <Textarea
            id="kb-cause"
            value={draft.cause}
            onChange={(e) => setDraft({ ...draft, cause: e.target.value })}
            rows={3}
          />
        </div>

        <div>
          <Label htmlFor="kb-actions">{tr('处置步骤（一行一条）', 'Actions (one per line)')}</Label>
          <Textarea
            id="kb-actions"
            value={draft.actions}
            onChange={(e) => setDraft({ ...draft, actions: e.target.value })}
            rows={4}
          />
        </div>

        <div>
          <Label htmlFor="kb-conditions">{tr('适用条件（一行一条）', 'Conditions (one per line)')}</Label>
          <Textarea
            id="kb-conditions"
            value={draft.conditions}
            onChange={(e) => setDraft({ ...draft, conditions: e.target.value })}
            rows={2}
          />
        </div>

        <div>
          <Label htmlFor="kb-tags">{tr('标签（逗号分隔）', 'Tags (comma separated)')}</Label>
          <Input
            id="kb-tags"
            value={draft.tags}
            onChange={(e) => setDraft({ ...draft, tags: e.target.value })}
          />
        </div>

        {error ? (
          <p role="alert" className="text-xs text-red-300">
            {error}
          </p>
        ) : null}
      </form>
    </Modal>
  );
}

/**
 * ReviewModal 是审核发布。
 *
 * 两种决定共用一个意见框，且**都要求 ≥5 字**：后端只在自审时强制 approve 的
 * note（裁决 R-2），而前端拿不到调用者 id —— 与其猜"这次算不算自审"，不如把
 * 门槛放在前端统一执行：更严的要求永远不会被服务端反驳，而 R-2 想留的那行
 * "为什么我批准了自己的稿"也一定在库里。
 */
function ReviewModal({
  entry,
  busy,
  error,
  onClose,
  onSubmit,
}: {
  entry: KnowledgeEntryView;
  busy: boolean;
  error: string;
  onClose(): void;
  onSubmit(decision: 'approve' | 'reject', note: string): void;
}) {
  const { tr } = useI18n();
  const [note, setNote] = useState('');
  const [touched, setTouched] = useState(false);
  const trimmed = note.trim();
  const tooShort = trimmed.length < REVIEW_NOTE_MIN;

  return (
    <Modal
      open
      onClose={onClose}
      size="md"
      title={tr('审核知识条目', 'Review knowledge entry')}
      footer={
        <div className="flex items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            {tr('取消', 'Cancel')}
          </Button>
          <Button
            variant="dangerGhost"
            disabled={busy}
            onClick={() => {
              setTouched(true);
              if (tooShort) return;
              onSubmit('reject', trimmed);
            }}
          >
            {tr('驳回', 'Reject')}
          </Button>
          <Button
            variant="primary"
            disabled={busy}
            onClick={() => {
              setTouched(true);
              if (tooShort) return;
              onSubmit('approve', trimmed);
            }}
          >
            {busy ? tr('提交中…', 'Submitting…') : tr('通过并发布', 'Approve and publish')}
          </Button>
        </div>
      }
    >
      <div className="space-y-3">
        <div className="rounded border border-zinc-800 bg-zinc-900/40 p-3 text-xs text-zinc-300">
          <div className="font-medium text-zinc-200">{entry.title}</div>
          <div className="mt-1 font-mono text-[11px] text-zinc-500">
            {entry.entry_code} · v{entry.version} · {tr('投稿人', 'Author')}: {entry.created_by_name || '—'}
          </div>
          {entry.symptom ? <p className="mt-2 whitespace-pre-wrap text-zinc-400">{entry.symptom}</p> : null}
        </div>

        <div>
          <Label htmlFor="kb-review-note">
            {tr(`审核意见（至少 ${REVIEW_NOTE_MIN} 字）`, `Review note (at least ${REVIEW_NOTE_MIN} characters)`)}
          </Label>
          <Textarea
            id="kb-review-note"
            value={note}
            onChange={(e) => setNote(e.target.value)}
            onBlur={() => setTouched(true)}
            rows={3}
            aria-invalid={touched && tooShort}
            aria-describedby="kb-review-note-hint"
          />
          <p id="kb-review-note-hint" className="mt-1 text-[11px] text-zinc-500">
            {tr(
              '自审（投稿人与审核人相同）必须写清为什么可以发布，这一行会进审计。',
              'A self-review (same author and reviewer) must say why publishing is acceptable; this line is audited.',
            )}
          </p>
          {touched && tooShort ? (
            <p className="mt-1 text-[11px] text-red-300">
              {tr(
                `审核意见至少 ${REVIEW_NOTE_MIN} 字（现在 ${trimmed.length} 字）`,
                `At least ${REVIEW_NOTE_MIN} characters (currently ${trimmed.length})`,
              )}
            </p>
          ) : null}
        </div>

        <p className="text-[11px] text-zinc-500">
          {tr(
            '通过会把版本号 +1 并让条目可以被检索到；驳回不写库，只留一条审计。',
            'Approving bumps the version and makes the entry searchable; rejecting writes nothing but an audit row.',
          )}
        </p>

        {error ? (
          <p role="alert" className="text-xs text-red-300">
            {error}
          </p>
        ) : null}
      </div>
    </Modal>
  );
}

/**
 * Section 渲染一段正文，`id` 就是后端引用的锚点（`#symptom` / `#cause` / …）。
 *
 * 锚点 id 必须与后端 `KnowledgeAnchor*` 常量逐字相同：引用 URL 就是
 * `/mechops/knowledge?code=...#cause`，id 一旦漂了，点开引用只会停在页首。
 *
 * `highlighted` 是"刚才落到的那一段"：只加一层淡底与细边框（没有发光、没有
 * 动效 —— 设计语言不欢迎会抢业务信息的东西），目的是让"滚到哪一段"看得见。
 */
function Section({
  id,
  heading,
  text,
  highlighted,
}: {
  id: string;
  heading: string;
  text: string;
  highlighted?: boolean;
}) {
  if (!text) return null;
  return (
    <div
      id={id}
      data-anchor-hit={highlighted ? 'true' : undefined}
      className={highlighted ? 'rounded border border-sky-500/30 bg-sky-500/5 px-2 py-1' : undefined}
    >
      <div className="text-[11px] uppercase tracking-wide text-zinc-500">{heading}</div>
      <p className="whitespace-pre-wrap text-sm text-zinc-300">{text}</p>
    </div>
  );
}
