import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  ArrowRightLeft,
  Boxes,
  ClipboardList,
  Package,
  Plus,
  RefreshCw,
  ScanBarcode,
  Truck,
} from 'lucide-react';
import {
  Button,
  Card,
  Chip,
  PaginationFooter,
  Input,
  Label,
  PageHeader,
  Select,
  Switch,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from '@/components/ui';
import { Modal } from '@/components/Modal';
import { StockLevelBar, isLowStock, levelBarState } from '@/components/mechops/StockLevelBar';
import { useI18n } from '@/i18n/locale';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import { PageForbidden } from './PageGuard';
import { request } from '@/api/client';
import {
  createSparePart,
  createStockLevel,
  createStocktake,
  createStocktakeItem,
  discontinueSparePart,
  excludeStocktakeItem,
  listReplenishments,
  listSpareParts,
  listStockLevels,
  listStockLocations,
  getStocktake,
  listStockMovements,
  listStocktakeItems,
  listStocktakes,
  patchStocktakeItems,
  previewStocktake,
  receiveReplenishment,
  replaceBackMovement,
  scanEmptyLevel,
  submitStocktake,
  updateSparePart,
  updateStockLevel,
  type DiffReasonCode,
  type ErrAction,
  type ReplenishmentRow,
  type SparePartView,
  type StockLevelRow,
  type StockLocationRow,
  type StockMovementRow,
  type StocktakeDetail,
  type StocktakeItemPatch,
  type StocktakeItemRow,
  type StocktakePreview,
  type StocktakeRow,
} from '@/api/mechops';
import {
  InCardEmpty,
  MeTable,
  PageEmpty,
  StaleBanner,
  blockState,
  errorText,
  formatTime,
  isConflict,
  isInvalidArgument,
} from './_shared';

// ---------------------------------------------------------------------------
// T-42：备件与库存页（主数据 / 两级库存 / 补货与流水 / 盘点）
//
// 这一页把三个后端切片（T-36 主数据、T-37 库存与领用、T-38 盘点）变成一页能
// 用的界面。三个 Tab 各回答一个问题，**不按后端切片切**：
//
//   库存        —— 柜子里现在有什么、哪些低于下限、要不要补
//   补货与流水  —— 缺的货到哪一步了、什么件还没换回来
//   盘点        —— 账实对不对、怎么开始盘、盘完怎么落账
//
// 四条口径写死在页面里，做错任何一条都会直接误导运维：
//
//  ① **三个状态标志分开画**（停用 / 停产 / 主数据已删除）。停用与停产都
//     **仍可领用**（库存是真的），所以它们是标签，不是禁用：把整行置灰或把
//     按钮禁掉，会让「这件件还能用」这个事实消失，柜子里那 3 个件就再也
//     没人敢动。这正是 T-36 那条「`COALESCE(p.enabled,1)` 把删件报成在用」
//     的收尾 —— 两个方向都不能错：删件不能长得像在用，在用也不能长得像删件。
//  ② **低库存的判定只有一条**：`min_qty > 0 && qty < min_qty`（见 StockLevelBar）。
//  ③ **盘点 409 的两个动作照着服务端给的渲染**：`details.actions` 里的
//     `{label, method, path}` 原样成为按钮，路径里的单号由服务端给。
//     R-C-3 的验收原文是「只报错不给动作不算通过」—— 自己拼一句「账面已变」
//     比不提示更糟：用户知道坏了，但不知道该点哪里。
//  ④ **盘点进行中会拦住同中心的领件**：那不是一个错误，是一次有意的封锁
//     （设计 §5.4④）。所以它在本页以「这条单正在挡着领件」的横幅出现，并给出
//     去哪张单，而不是只在别人领件时才弹一个 409。
// ---------------------------------------------------------------------------

/**
 * ITEM_PAGE_SIZE 是明细一页的行数，也是服务端允许的最大页长。
 *
 * `Page.Normalize()`（biz/mechops/ports.go:47）把 `page_size` **硬顶 200** ——
 * 那是全站契约，不是这一页的私事。以前这里写 500，服务端静默截成 200，
 * 而页面没有任何分页：一张 300 行的单，第 201~300 行在界面上根本不存在，
 * 录不进也排除不了，提交永远 400 unentered（P1）。
 */
const ITEM_PAGE_SIZE = 200;

// ---------------------------------------------------------------------------
// 错误体读取
//
// 后端的错误体统一是 `{error, code, details?}`（routes.go 的 errorBody），
// `request()` 把整个 body 放在 ApiError.payload 上。三个读取器集中在这里，
// 免得每个 catch 各写一遍 `as` 断言。
// ---------------------------------------------------------------------------

/** apiCode 取错误码（`mechops.stocktake_book_changed` 这类）。 */
function apiCode(err: unknown): string {
  const e = err as { code?: string } | null | undefined;
  return e?.code ?? '';
}

/** apiDetails 取错误体的 details 段（没有就 undefined）。 */
function apiDetails(err: unknown): Record<string, unknown> | undefined {
  const payload = (err as { payload?: unknown } | null | undefined)?.payload;
  if (!payload || typeof payload !== 'object') return undefined;
  const details = (payload as { details?: unknown }).details;
  return details && typeof details === 'object' ? (details as Record<string, unknown>) : undefined;
}

/**
 * apiActions returns the server's "what can I do next" list.
 *
 * 这些动作**不是**提示文案：每一条都带 `method` + 已展开真实单号的 `path`。
 * 页面把它们原样变成按钮（见 runServerAction），不自己拼路径。
 */
function apiActions(err: unknown): ErrAction[] {
  const actions = apiDetails(err)?.actions;
  if (!Array.isArray(actions)) return [];
  return actions
    .filter((a): a is ErrAction => Boolean(a) && typeof (a as ErrAction).path === 'string')
    // **模板路径一律不渲染**（P2）。`{item_id}` 这类占位符没人能展开，照着它
    // 发请求会打到 `/items/%7Bitem_id%7D/exclude` —— 一条点下去必然失败的按钮，
    // 比没有按钮更糟（用户会以为系统坏了，而不是"这一步要逐行做"）。
    // 这是一道**防御**：服务端已经不再返回带占位符的动作，但下一个在 details 里
    // 加动作的人不一定记得这条。
    .filter((a) => !a.path.includes('{') && !a.path.includes('}'));
}

/** unenteredLines 取 400「还有未盘行」的 details.lines（每行带真实 item_id）。 */
type UnenteredLine = { item_id: number; part_code: string; location_code: string; book_qty: number };

function unenteredLines(err: unknown): UnenteredLine[] {
  const lines = apiDetails(err)?.lines;
  if (!Array.isArray(lines)) return [];
  return lines.filter((l): l is UnenteredLine => Boolean(l) && typeof (l as UnenteredLine).item_id === 'number');
}

/** stocktakeBlockedLines 取 409 的受影响行（`details.items`）。 */
type BookChangedLine = {
  item_id: number;
  part_code: string;
  location_code: string;
  book_qty: number;
  current_qty: number;
  delta: number;
};

function bookChangedLines(err: unknown): BookChangedLine[] {
  const items = apiDetails(err)?.items;
  return Array.isArray(items) ? (items as BookChangedLine[]) : [];
}

/**
 * runServerAction sends exactly the method + path the server handed us.
 *
 * 为什么连路径也照抄：`path` 里的单号就是那个 409 的当事人。自己写
 * `/stocktakes/${id}/reopen` 会多出一处「哪个 id」的判断，而它一旦与响应
 * 不一致（重开之后旧单被取代、用户又点了另一张单），就会打到一张不相干的单上。
 * 这里唯一做的转换是把服务端的 `/v1/...` 换成 SPA 的基址前缀 —— 那是基址，
 * 不是路径，客户端 `request()` 统一加 `/api/v1`。
 */
async function runServerAction(action: ErrAction): Promise<unknown> {
  const method = (action.method || 'POST').toUpperCase();
  if (method !== 'POST' && method !== 'DELETE') {
    throw new Error(`unsupported action method ${method}`);
  }
  if (action.path.includes('{') || action.path.includes('}')) {
    // apiActions 已经滤过一道；这里是第二道，防的是"绕过渲染直接调"的新代码。
    throw new Error(`action ${action.action} has an unexpanded template path: ${action.path}`);
  }
  const path = action.path.startsWith('/v1') ? action.path.slice(3) : action.path;
  return request(method, path);
}

// ---------------------------------------------------------------------------
// 闭集与文案
// ---------------------------------------------------------------------------

/** locationTypeLabel 是库位 4 类的文案（station/vehicle → center → group）。 */
const locationTypeLabel: Record<string, [string, string]> = {
  group: ['集团库', 'Group store'],
  center: ['中心库', 'Center store'],
  station: ['站级柜', 'Station cabinet'],
  vehicle: ['车载柜', 'Vehicle cabinet'],
};

const klt = (code: string): [string, string] => locationTypeLabel[code] ?? [code, code];

/** movementTypeLabel 是流水 4 类的文案（append-only，只读）。 */
const movementTypeLabel: Record<string, [string, string]> = {
  issue: ['领用出库', 'Issued'],
  replenish_in: ['补货入库', 'Received'],
  replenish_out: ['调拨出库', 'Transferred out'],
  stocktake_adjust: ['盘点调整', 'Stocktake adjust'],
};

const stocktakeStateLabel: Record<string, [string, string]> = {
  draft: ['录入中', 'Draft'],
  submitted: ['已提交', 'Submitted'],
};

const itemStateLabel: Record<string, [string, string]> = {
  unentered: ['未盘', 'Not counted'],
  counted: ['已盘', 'Counted'],
  excluded: ['已排除', 'Excluded'],
};

/**
 * DIFF_REASONS 是 PRD §3.3 的 6 类原因 + 各自允许的方向。
 *
 * 方向不是用户填的（由 `actual - book` 的符号算出来），所以这里按方向过滤
 * 下拉选项：让用户只能选「解释得通」的那个。留一个前端过滤不是为了省掉服务端
 * 校验（服务端照样 400），而是为了不让人先选一个再被打回来重选。
 */
const DIFF_REASONS: { code: DiffReasonCode; label: [string, string]; dirs: string[] }[] = [
  { code: 'issue_unlogged', label: ['领用未登记', 'Issued but unlogged'], dirs: ['shortage'] },
  { code: 'logged_not_shipped', label: ['登记未出库', 'Logged but not shipped'], dirs: ['surplus'] },
  { code: 'wrong_location', label: ['归错库位', 'Wrong location'], dirs: ['shortage', 'surplus'] },
  { code: 'lost', label: ['遗失 / 被盗', 'Lost / stolen'], dirs: ['shortage'] },
  { code: 'damaged', label: ['损坏报废', 'Damaged / scrapped'], dirs: ['shortage'] },
  { code: 'legacy_mismatch', label: ['历史账实不符', 'Legacy mismatch'], dirs: ['shortage', 'surplus'] },
];

/** directionOf 是前端唯一的「方向」判定（与服务端 DiffDirectionBetween 同口径）。 */
function directionOf(book: number, actual: number | null): '' | 'shortage' | 'surplus' {
  if (actual === null || actual === book) return '';
  return actual < book ? 'shortage' : 'surplus';
}

/** reasonOptions 按方向过滤可选原因（无差异时只给「不选」）。 */
function reasonOptions(
  direction: '' | 'shortage' | 'surplus',
  tr: (zh: string, en: string) => string,
): { value: string; label: string }[] {
  const blank = { value: '', label: tr('（无差异，不填）', '(no diff)') };
  if (direction === '') return [blank];
  return [blank, ...DIFF_REASONS.filter((r) => r.dirs.includes(direction))
    .map((r) => ({ value: r.code, label: `${tr(...r.label)} · ${r.code}` }))];
}

// ---------------------------------------------------------------------------
// 页面
// ---------------------------------------------------------------------------

export default function MeChOpsSpare() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();
  // 读写两条线分开判（数字都对得上服务端的守卫，别凭印象改）：
  //
  //   读   → `mechops:spare:list`（T51-07 把 18 条备件读路由从借用的
  //          resources:list 换成这个自有键；五个内置角色都持有，所以可见性零变化）
  //   写   → `mechops:stock:write`（A/S；F 刻意没有 —— 现场只领用，不改账面）
  //   换回 → `mechops:orders:write`（F 有它，见 handler 注释）
  const canRead = hasObjAct(perm.view, 'mechops:spare:list');
  const canWrite = hasObjAct(perm.view, 'mechops:stock:write');
  // 换回登记走 orders:write（现场技师有它、刻意没有 stock:write，见 handler 注释）。
  const canReplaceBack = hasObjAct(perm.view, 'mechops:orders:write');

  const [tab, setTab] = useState('stock');
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<string>('');
  const [pageError, setPageError] = useState<unknown>(null);

  // ---- 主数据（备件 + 库位）：三个 Tab 都要用它们的展示列，所以提到页面级 ----
  const [parts, setParts] = useState<SparePartView[]>([]);
  const [partsLoading, setPartsLoading] = useState(true);
  const [partsError, setPartsError] = useState<unknown>(null);
  const [partsTotal, setPartsTotal] = useState(0);
  const [locations, setLocations] = useState<StockLocationRow[]>([]);
  const [locationsError, setLocationsError] = useState<unknown>(null);
  const [masterOpen, setMasterOpen] = useState(false);
  // 「给某件备件配水位」的弹窗由**页面**持有，不放进主数据弹窗里：
  // 两层 Modal 各自 Portal，内层点一下会被外层当成「点了外面」而关掉。
  const [levelForPart, setLevelForPart] = useState<SparePartView | null>(null);

  // ---- 库存 ----
  const [levels, setLevels] = useState<StockLevelRow[]>([]);
  const [levelsLoading, setLevelsLoading] = useState(true);
  const [levelsError, setLevelsError] = useState<unknown>(null);
  const [levelsTotal, setLevelsTotal] = useState(0);
  const [filterPart, setFilterPart] = useState('');
  const [filterSection, setFilterSection] = useState('');
  const [onlyBelow, setOnlyBelow] = useState(false);
  const [filterLocation, setFilterLocation] = useState(0);
  const [editingLevel, setEditingLevel] = useState<StockLevelRow | null>(null);

  // ---- 补货与流水 ----
  const [openRepls, setOpenRepls] = useState<ReplenishmentRow[]>([]);
  const [replError, setReplError] = useState<unknown>(null);
  const [replLoading, setReplLoading] = useState(true);
  const [replsTotal, setReplsTotal] = useState(0);
  const [unreplaced, setUnreplaced] = useState<StockMovementRow[]>([]);
  const [moveError, setMoveError] = useState<unknown>(null);
  const [moveLoading, setMoveLoading] = useState(true);
  const [movesTotal, setMovesTotal] = useState(0);
  const [receiving, setReceiving] = useState<ReplenishmentRow | null>(null);

  // ---- 盘点 ----
  const [takes, setTakes] = useState<StocktakeRow[]>([]);
  const [takesLoading, setTakesLoading] = useState(true);
  const [takesError, setTakesError] = useState<unknown>(null);
  const [takesTotal, setTakesTotal] = useState(0);
  const [picked, setPicked] = useState<StocktakeDetail | null>(null);
  const [items, setItems] = useState<StocktakeItemRow[]>([]);
  const [itemsLoading, setItemsLoading] = useState(false);
  const [itemsError, setItemsError] = useState<unknown>(null);
  // itemsTotal 是服务端报的总行数。一张全库盘点可能是两万行，而明细一次只取
  // 500 行（PATCH 一次最多 800 行）——差额必须**说出来**，不能让用户以为
  // 「这张单只有 500 行」。
  const [itemsTotal, setItemsTotal] = useState(0);
  // P1：明细分页。服务端 `Page.Normalize()` 把 page_size **硬顶 200**
  // （ports.go:47，全站契约，不为这一页改），所以"一次最多读 200 行"是事实，
  // 一张 300 行的单必须能翻页 —— 否则第 201~300 行在界面上根本不存在，
  // 用户既看不到也录不进去，提交永远 400 unentered。
  const [itemsPage, setItemsPage] = useState(0); // 0-based，与 PaginationFooter 一致
  // 默认视图 = 「只看还没盘的」（后端已支持 state 过滤）。盘点的实际动作就是
  // 「把剩下的录完」，一屏全是已盘行反而要把没盘的翻出来。
  const [itemsState, setItemsState] = useState('unentered');
  /** rateKnown=false 表示详情还没取到，rate 是占位值而不是真值（P5）。 */
  const [rateKnown, setRateKnown] = useState(false);
  /** drafts 是「还没保存的实盘数与原因」，key = item_id。 */
  const [drafts, setDrafts] = useState<Record<number, { actual: string; reason: string; note: string }>>({});
  /** submitBlock 是提交失败时的结构化说明（409 的两条路径 + 400 未盘行）。 */
  const [submitBlock, setSubmitBlock] = useState<{ err: unknown; lines: BookChangedLine[] } | null>(null);
  const [createOpen, setCreateOpen] = useState(false);
  // 盘盈行是 R-38-3 的「账上没有、实物有」纠正入口 —— 没有它，历史账实不符
  // 只能靠把某个已有行改成一个说不通的数来「凑」。
  const [surplusOpen, setSurplusOpen] = useState(false);

  const loadParts = useCallback(async () => {
    setPartsLoading(true);
    try {
      const res = await listSpareParts({ page_size: 200 });
      setParts(res.items ?? []);
      setPartsTotal(res.total ?? 0);
      setPartsError(null);
    } catch (err) {
      setPartsError(err);
    } finally {
      setPartsLoading(false);
    }
  }, []);

  const loadLocations = useCallback(async () => {
    try {
      const res = await listStockLocations({ page_size: 200 });
      setLocations(res.items ?? []);
      setLocationsError(null);
    } catch (err) {
      setLocationsError(err);
    }
  }, []);

  const loadLevels = useCallback(async () => {
    setLevelsLoading(true);
    try {
      const res = await listStockLevels({
        page_size: 200,
        part_id: filterPart || undefined,
        location_id: filterLocation || undefined,
        section_code: filterSection || undefined,
        below_min: onlyBelow ? true : undefined,
      });
      setLevels(res.items ?? []);
      setLevelsTotal(res.total ?? 0);
      setLevelsError(null);
    } catch (err) {
      setLevelsError(err);
    } finally {
      setLevelsLoading(false);
    }
  }, [filterPart, filterLocation, filterSection, onlyBelow]);

  const loadFlow = useCallback(async () => {
    setReplLoading(true);
    setMoveLoading(true);
    try {
      // state=open 就是补货建议：服务端会排除停用/停产件（D-3 口径），
      // 历史单据不带 state 时才返回它们。
      const repl = await listReplenishments({ state: 'open', page_size: 100 });
      setOpenRepls(repl.items ?? []);
      setReplsTotal(repl.total ?? 0);
      setReplError(null);
    } catch (err) {
      setReplError(err);
    } finally {
      setReplLoading(false);
    }
    try {
      const mv = await listStockMovements({ unreplaced: true, page_size: 100 });
      setUnreplaced(mv.items ?? []);
      setMovesTotal(mv.total ?? 0);
      setMoveError(null);
    } catch (err) {
      setMoveError(err);
    } finally {
      setMoveLoading(false);
    }
  }, []);

  const loadTakes = useCallback(async () => {
    setTakesLoading(true);
    try {
      const res = await listStocktakes({ page_size: 100 });
      setTakes(res.items ?? []);
      setTakesTotal(res.total ?? 0);
      setTakesError(null);
    } catch (err) {
      setTakesError(err);
    } finally {
      setTakesLoading(false);
    }
  }, []);

  /**
   * loadItems 拉**一页**明细（P1）。
   *
   * pageSize 固定 200 = 服务端 `Page.Normalize()` 的上限（ports.go:47）。写
   * 500 只会被静默截成 200，而界面会以为"这单就 200 行"—— 那正是 300 行的单
   * 永远提交不了的成因。分页由 `PaginationFooter` 承担，`itemsTotal` 是服务端
   * 报的总数，两者一起才能表达"共 N 行，这是第 M 页"。
   */
  const loadItems = useCallback(async (id: number, page: number, state: string) => {
    setItemsLoading(true);
    try {
      const res = await listStocktakeItems(id, {
        page: page + 1, // 服务端页码从 1 开始
        page_size: ITEM_PAGE_SIZE,
        state: state || undefined,
      });
      setItems(res.items ?? []);
      setItemsTotal(res.total ?? 0);
      // R3：**不在这里清草稿**。翻页与切视图都走这个方法，而草稿是按 item_id
      // 键的（天然跨页）—— 清掉等于"第 1 页输入 3、翻到第 2 页再回来，3 就没了"，
      // 且没有任何提示。清空的时机只有两个：换单（openTake）、保存成功（只删已提交的 id）。
      setItemsError(null);
    } catch (err) {
      setItemsError(err);
    } finally {
      setItemsLoading(false);
    }
  }, []);

  useEffect(() => { void loadParts(); void loadLocations(); }, [loadParts, loadLocations]);
  useEffect(() => { void loadLevels(); }, [loadLevels]);
  useEffect(() => { void loadFlow(); }, [loadFlow]);
  useEffect(() => { void loadTakes(); }, [loadTakes]);
  // 明细的唯一取数入口：单号 / 页码 / 视图任一变化都重取。openTake 因此不再
  // 自己调 loadItems（两处各调一次会让"翻页后又被拉回第一页"。
  const pickedID = picked?.id ?? 0;
  useEffect(() => {
    if (!pickedID) return;
    void loadItems(pickedID, itemsPage, itemsState);
  }, [pickedID, itemsPage, itemsState, loadItems]);

  const refreshAll = useCallback(async () => {
    await Promise.all([loadParts(), loadLocations(), loadLevels(), loadFlow(), loadTakes()]);
    if (picked) await loadItems(picked.id, itemsPage, itemsState);
  }, [loadParts, loadLocations, loadLevels, loadFlow, loadTakes, loadItems, picked, itemsPage, itemsState]);

  /**
   * openTake 打开一张单的明细（并清掉上一张的草稿与 409 说明）。
   *
   * 不论来源都重新拉一次详情：列表投影里**没有** `rate`（相符率由明细现算，
   * 一页 100 张单各算一次不值得），拿列表行冒充详情会让已提交的单显示
   * 「相符率 0%」—— 一个假数字比空着更糟。
   */
  const openTake = useCallback(async (take: StocktakeRow | StocktakeDetail) => {
    setSubmitBlock(null);
    setItemsPage(0);
    // R1①：默认视图按**单据状态**决定，不是全局写死。
    //   草稿 → 「只看未盘」：这一页的动作就是"把剩下的录完"；
    //   已提交 → 「全部」：这一页的动作是"核对这张单当时盘了什么"，
    //            过滤掉行等于把证据藏起来。
    // 上一轮把默认值写死成 'unentered'，已提交单一进来就是"没有未盘的行"，
    // 而同一屏还写着"已盘 3 / 共 3" —— 自相矛盾。
    setItemsState(take.state === 'draft' ? 'unentered' : '');
    // R3：草稿按 item_id 键、天然跨页，所以只在**换单**时清空（跨单串味才是真风险）；
    // 翻页与切视图都不清（那是同一个人的同一张单）。
    setDrafts({});
    setRateKnown(false);
    // 列表投影里没有 rate（相符率由明细现算），这里先放一个**占位**：
    // rateKnown=false 期间界面画「—」而不是 0%（P5）。画 0% 是在声称
    // 「相符率是 0」，而真相是「还没读到」。
    setPicked('rate' in take ? take : { ...take, rate: 0, rate_denominator_note: '', diff_lines: 0 });
    try {
      const fresh = await getStocktake(take.id);
      setPicked(fresh);
      setRateKnown(true);
    } catch (err) {
      // 详情拿不到时保留列表行（至少行数与状态是对的），错误走页面横幅。
      // rate 保持"未知"，不冒充 0。
      setPageError(err);
    }
  }, []);

  // -------------------------------------------------------------------------
  // 动作
  // -------------------------------------------------------------------------

  async function scanEmpty(level: StockLevelRow) {
    setBusy(true);
    setPageError(null);
    try {
      const res = await scanEmptyLevel(level.id);
      // existing=true 是幂等命中：文案必须说「已经有一条」，否则用户会以为
      // 自己又开了一张单（而服务端确实没多开）。
      setNotice(res.existing
        ? tr(`这个柜子已经有一条待补货需求：${res.repl_code}（未重复建单）`,
          `This cabinet already has open demand ${res.repl_code}; nothing was created twice`)
        : tr(`已生成补货需求 ${res.repl_code}`, `Replenishment ${res.repl_code} created`));
      await loadFlow();
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  async function saveLevel(level: StockLevelRow, min: number, max: number, kanban: string) {
    setBusy(true);
    setPageError(null);
    try {
      await updateStockLevel(level.id, { min_qty: min, max_qty: max, kanban_state: kanban });
      setEditingLevel(null);
      await loadLevels();
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  async function receive(repl: ReplenishmentRow, qty: number, note: string) {
    setBusy(true);
    setPageError(null);
    try {
      const out = await receiveReplenishment(repl.id, { qty, note: note || undefined });
      // 部分入库后需求保留，「已到 N/M」就是用户唯一的进度视图。
      setNotice(tr(`已登记到货 ${qty}，当前进度 ${out.received_qty}/${out.requested_qty}`,
        `Recorded ${qty} received; progress ${out.received_qty}/${out.requested_qty}`));
      setReceiving(null);
      await Promise.all([loadFlow(), loadLevels()]);
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  async function replaceBack(mv: StockMovementRow) {
    setBusy(true);
    setPageError(null);
    try {
      await replaceBackMovement(mv.id, { note: tr('现场已换回原型号', 'Swapped back on site') });
      setNotice(tr(`已标记换回：${mv.part_code}`, `Marked as replaced back: ${mv.part_code}`));
      await loadFlow();
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  /**
   * saveItems 把草稿里**改过的行**批量保存（未改的行不发，避免无谓的写）。
   *
   * P3 的两条铁律，都是"清空输入框"逼出来的：
   *
   *  ① **清空不发送任何东西**。清空输入框在界面上表达"这行还没盘"，而接口
   *     的 `actual_qty` 只能写一个数 —— 没有"改回未盘"这回事。于是"清空"
   *     只能是**本地视图**，不发请求；真正撤销要走「未盘并排除」。
   *  ② **绝不发 `diff_reason: ""`**。曾经为了让"无差异行不留旧原因"而发空串，
   *     结果在"清空实盘数"这条路径上把仍有差异的行写成了"有差异、无原因"
   *     （服务端现在也会 400 拦它，见 validateItemDiff）。无差异行的原因由
   *     服务端在 `actual == book_qty` 时自己收回，前端不用操心 —— 这一行
   *     只在 `actual_qty` 一起提交时才可能变成"无差异"。
   */
  async function saveItems() {
    if (!picked) return;
    const payload: StocktakeItemPatch[] = [];
    let cleared = 0;
    for (const item of items) {
      const draft = drafts[item.id];
      if (!draft) continue;
      const patch: StocktakeItemPatch = { item_id: item.id };
      let changed = false;
      // R2：清空实盘数只跳过 **actual_qty / diff_reason** 两个字段，不跳过整行。
      // 上一轮 `continue` 把整行丢了，于是"未录行只改备注"（服务端明确允许的
      // 那条路径，见 validateItemDiff 的"还没录数：这条路径允许只改 note"）
      // 保存后一个包都没发，还回一句「没有需要保存的修改」—— 备注永远存不进去。
      const clearedInput = draft.actual === '';
      if (clearedInput) {
        if (item.actual_qty != null) cleared += 1;
      } else {
        const actual = Number(draft.actual);
        if (Number.isFinite(actual) && actual >= 0 && actual !== item.actual_qty) {
          patch.actual_qty = actual;
          changed = true;
        }
        const currentReason = item.diff_reason ?? '';
        // 原因**只提交非空值**（空串一律不发，服务端会 400；无差异行的旧原因
        // 由服务端在 `actual == book_qty` 时自己收回）。
        if (draft.reason !== currentReason && draft.reason !== '') {
          patch.diff_reason = draft.reason;
          changed = true;
        }
      }
      // 备注与实盘数无关：没录数也能先写「明天再盘」，清空了也照样能保存。
      if (draft.note !== (item.note ?? '')) {
        patch.note = draft.note;
        changed = true;
      }
      if (changed) payload.push(patch);
    }
    if (payload.length === 0) {
      // R4：两条提示合成一条，不再让"已保存 1 行"覆盖掉"有 N 行没提交"。
      // 一个 `cleared > 0` 的批次如果只剩下这些行没改动，说的必须是"没提交"。
      setNotice(cleared > 0
        ? tr(`${cleared} 行的实盘数被清空，但**没有提交**：已录的实盘数不能改回「未盘」。要撤销请用「未盘并排除」。`,
          `${cleared} row(s) have an empty count. That is NOT submitted: a recorded count cannot be reset to uncounted. Use Exclude to undo.`)
        : tr('没有需要保存的修改', 'Nothing to save'));
      return;
    }
    setBusy(true);
    setPageError(null);
    try {
      const detail = await patchStocktakeItems(picked.id, payload);
      setPicked(detail);
      setRateKnown(true);
      // R3：只删**已提交的**那几行的草稿，其余页的未保存输入原样留着。
      setDrafts((prev) => {
        const next = { ...prev };
        for (const p of payload) delete next[p.item_id];
        return next;
      });
      await loadItems(picked.id, itemsPage, itemsState);
      // R4：清空计数并进同一条提示 —— 两句话分开写时，后一句会盖掉前一句，
      // 用户会以为被清空的那几行也一起保存了。
      //
      // R7：**必须说"本页"**。saveItems 只遍历当前页的 `items`，两页各录一行、
      // 点一次保存只会落一行；原来那句"已保存 N 行"读起来像全都存了，而用户翻到
      // 第二页看到输入框还在时，会怀疑自己到底有没有点保存。
      // 跨页草稿数 = 草稿里有、既不在本页、也不在本次载荷里的条数 —— 那些确实还
      // 没保存，得一并说出来（它们不会被这次保存带走，也不会被静默丢弃）。
      const pageIDs = new Set(items.map((it) => it.id));
      const savedIDs = new Set(payload.map((p) => p.item_id));
      const otherPage = Object.keys(drafts).filter((k) => {
        const id = Number(k);
        return !pageIDs.has(id) && !savedIDs.has(id);
      }).length;
      const saved = itemsState === 'unentered'
        ? tr(`已保存本页 ${payload.length} 行（当前只看「未盘」，已录的行已移出本页）`,
          `Saved ${payload.length} row(s) on this page; rows you counted leave this "not counted" view`)
        : tr(`已保存本页 ${payload.length} 行`, `Saved ${payload.length} row(s) on this page`);
      const crossPage = otherPage > 0
        ? tr(`；另有 ${otherPage} 行在其它页未保存`, `; ${otherPage} more row(s) on other pages are still unsaved`)
        : '';
      setNotice(cleared > 0
        ? tr(`${saved}${crossPage}；另有 ${cleared} 行的实盘数被清空，**没有提交**（已录的实盘数不能改回「未盘」，要撤销请用「未盘并排除」）`,
          `${saved}${crossPage}. ${cleared} row(s) with an empty count were NOT submitted — a recorded count cannot be reset; use Exclude to undo.`)
        : `${saved}${crossPage}`);
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  async function submitTake() {
    if (!picked) return;
    setBusy(true);
    setPageError(null);
    setSubmitBlock(null);
    try {
      const detail = await submitStocktake(picked.id);
      setPicked(detail);
      setRateKnown(true);
      setNotice(tr('已提交，库存已按实盘调整', 'Submitted; stock now matches the count'));
      await Promise.all([loadTakes(), loadLevels(), loadItems(picked.id, itemsPage, itemsState)]);
    } catch (err) {
      // 409「账面已变」与 400「还有未盘行」都要**带着清单**展示：前者给两个
      // 动作（服务端给的），后者给"还剩哪几行"。一律落成一句话等于把用户
      // 卡在一张永远提交不了的单上。
      setSubmitBlock({ err, lines: bookChangedLines(err) });
      await loadItems(picked.id, itemsPage, itemsState);
    } finally {
      setBusy(false);
    }
  }

  /**
   * runBlockAction 执行 409 里服务端给的动作，并刷新页面状态。
   *
   * 分支必须按 `action.action`（reopen / abandon / …）而不是"返回体里有没有
   * id"（P2）：那条启发式会把任何返回对象的动作都说成「已按当前账面重开」——
   * 比如放弃单返回 `{ok:true}` 时恰好没 id 所以侥幸对了，但换成一个返回单头的
   * 整单动作就会说错。文案由动作名决定，才跟按钮上那句话对得上。
   */
  async function runBlockAction(action: ErrAction) {
    setBusy(true);
    setPageError(null);
    try {
      const out = await runServerAction(action);
      const detail = out as Partial<StocktakeDetail> | null;
      if (detail && typeof detail.id === 'number') {
        // reopen 返回的是**新单**（201），直接切过去：用户下一步就是继续录数。
        setPicked(detail as StocktakeDetail);
        setRateKnown(true);
        setItemsPage(0);
        setNotice(action.action === 'reopen'
          ? tr(`已按当前账面重开：${detail.take_code ?? ''}（已录实盘数已保留）`,
            `Reopened as ${detail.take_code ?? ''}; counted values were kept`)
          : tr(`已执行「${action.label}」`, `Done: ${action.label}`));
      } else {
        // 没有单可看的动作（如 abandon = DELETE）：回到列表。
        setPicked(null);
        setNotice(action.action === 'abandon'
          ? tr('已放弃该盘点单', 'Stocktake abandoned')
          : tr(`已执行「${action.label}」`, `Done: ${action.label}`));
      }
      setSubmitBlock(null);
      await Promise.all([loadTakes(), loadLevels()]);
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  /**
   * excludeUnentered 把 400 里列出的未盘行逐行标记「未盘并排除」。
   *
   * 为什么由前端驱动而不是服务端的一个批量动作（P2）：排除是**按行**的写
   * （`POST .../items/{item_id}/exclude`），而一个 `actions[].path` 表达不了
   * N 个不同的 item_id。服务端把每行的真实 id 放在 `details.lines` 里，这里
   * 顺序调用即可 —— 顺序而非并发：并发 20 个写请求打同一张单，除了把库压在
   * 一起没有任何好处，而中途失败时"哪些成功了"反而更难说清。
   */
  async function excludeUnentered(lines: UnenteredLine[]) {
    if (!picked) return;
    setBusy(true);
    setPageError(null);
    let done = 0;
    let failure: unknown = null;
    for (const line of lines) {
      try {
        await excludeStocktakeItem(picked.id, line.item_id);
        done += 1;
      } catch (err) {
        failure = err;
        break;
      }
    }
    try {
      const fresh = await getStocktake(picked.id);
      setPicked(fresh);
      setRateKnown(true);
    } catch {
      // 详情取不到不影响"排除了几行"这件事本身，忽略（下面的 notice 会说清）。
    }
    await loadItems(picked.id, itemsPage, itemsState);
    setBusy(false);
    if (failure != null) {
      setPageError(failure);
      setNotice(tr(`已排除 ${done} / ${lines.length} 行后中断`, `Excluded ${done} of ${lines.length} rows before failing`));
      return;
    }
    setSubmitBlock(null);
    setNotice(tr(`已把 ${done} 行标记「未盘并排除」（不计入相符率分母）`,
      `Marked ${done} row(s) as excluded (they leave the match-rate denominator)`));
  }

  async function excludeItem(item: StocktakeItemRow) {
    if (!picked) return;
    setBusy(true);
    setPageError(null);
    try {
      const detail = await excludeStocktakeItem(picked.id, item.id);
      setPicked(detail);
      // 这个响应里带 rate（详情形状），所以相符率从此是已知值。
      setRateKnown(true);
      await loadItems(picked.id, itemsPage, itemsState);
    } catch (err) {
      setPageError(err);
    } finally {
      setBusy(false);
    }
  }

  // -------------------------------------------------------------------------
  // 派生数据
  // -------------------------------------------------------------------------

  const sections = useMemo(() => {
    const set = new Set<string>();
    for (const l of locations) if (l.section_code) set.add(l.section_code);
    for (const lv of levels) if (lv.section_code) set.add(lv.section_code);
    return Array.from(set).sort();
  }, [locations, levels]);

  const partOptions = useMemo(
    () => [{ value: '', label: tr('全部备件', 'All parts') },
      ...parts.map((p) => ({ value: String(p.id), label: `${p.part_code} · ${p.name}` }))],
    [parts, tr],
  );

  const sectionOptions = useMemo(
    () => [{ value: '', label: tr('全部中心', 'All sections') },
      ...sections.map((s) => ({ value: s, label: s }))],
    [sections, tr],
  );

  // 水位表的四态：任一筛选生效时，空列表是「筛选无结果」而不是「还没有库存」。
  const levelState = blockState({
    error: levelsError,
    rowCount: levels.length,
    loading: levelsLoading,
    hasFilters: Boolean(filterPart || filterSection || onlyBelow || filterLocation),
  });
  const replState = blockState({ error: replError, rowCount: openRepls.length, loading: replLoading });
  const moveState = blockState({ error: moveError, rowCount: unreplaced.length, loading: moveLoading });
  const takeState = blockState({ error: takesError, rowCount: takes.length, loading: takesLoading });
  // 「还没有备件」是整页的前提条件：没有主数据时库存/盘点都无从谈起。
  const noParts = !partsLoading && !partsError && parts.length === 0;

  // 正在录入的盘点单会拦住**同中心**的领件（设计 §5.4④，后端返回 409
  // `mechops.stocktake_in_progress`）。被重开单取代的旧单不算：它的账面已经
  // 过期，服务端也不再拿它挡人。
  const blockingTakes = takes.filter((t) => t.state === 'draft' && t.superseded_by == null);
  const lowCount = levels.filter((lv) => isLowStock(lv.qty, lv.min_qty)).length;
  const emptyCount = levels.filter((lv) => levelBarState(lv.qty, lv.min_qty) === 'empty').length;
  const now = useMemo(() => new Date().toISOString(), []);

  // 没有 spare:list 就不画这一页（T51-14）。
  //
  // 为什么页面自己也判一次，而路由上已经有 MechopsPageGuard：守卫按 menu[] 的
  // 精确 path 匹配，而**菜单项缺失时它 fail-open**（那条 fail-open 是刻意留的：
  // 新页先上线路由、后端菜单还没收录时不能白屏）。这里按 objs 再判一次，正好
  // 补上那个窗口 —— 而且用的是这一页 18 条读接口真正的键。
  //
  // 只在 perm.view 已到达时判：view 还没到时 hasObjAct 一律 true（fail-open），
  // 提前判会把"权限接口慢了一拍"变成"页面闪一下 403"。
  if (perm.view && !canRead) {
    return <PageForbidden view={perm.view} path="/mechops/spare" objAct="mechops:spare:list" />;
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('备件与库存', 'Spare & inventory')}
        subtitle={tr('库位水位、看板补货与盘点；停用与停产只影响采购，不影响领用',
          'Levels per cabinet, kanban replenishment and stocktakes; disabled or discontinued parts can still be issued')}
        actions={
          <>
            <Button variant="ghost" onClick={() => void refreshAll()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button variant="ghost" onClick={() => setMasterOpen(true)}>
              <Boxes size={14} className="mr-1" />{tr('主数据', 'Master data')}
            </Button>
            {canWrite && tab === 'stocktake' && (
              <Button onClick={() => setCreateOpen(true)}>
                <Plus size={14} className="mr-1" />{tr('新建盘点', 'New stocktake')}
              </Button>
            )}
          </>
        }
      />

      <div className="px-6 py-4">
        {notice && (
          <div role="status" className="mb-3 flex items-start gap-2 rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
            <span className="min-w-0 break-words">{notice}</span>
            <Button variant="subtle" size="sm" className="ml-auto" onClick={() => setNotice('')}>
              {tr('知道了', 'Dismiss')}
            </Button>
          </div>
        )}
        {pageError != null && (
          <div role="alert" className="mb-3 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
            <span className="break-words">{errorText(pageError)}</span>
          </div>
        )}

        <Tabs value={tab} onValueChange={(v) => setTab(String(v))}>
          <TabsList className="mb-4">
            <TabsTrigger value="stock">
              <Package size={14} />
              {tr('库存', 'Stock')}
            </TabsTrigger>
            <TabsTrigger value="flow">
              <Truck size={14} />
              {tr('补货与流水', 'Replenishment')}
            </TabsTrigger>
            <TabsTrigger value="stocktake">
              <ClipboardList size={14} />
              {tr('盘点', 'Stocktakes')}
            </TabsTrigger>
          </TabsList>

          {/* ---------------------------- 库存 ---------------------------- */}
          <TabsContent value="stock" className="space-y-3">
            {noParts ? (
              <PageEmpty
                reason="empty"
                title={tr('还没有备件主数据', 'No spare parts yet')}
                hint={tr('先把要管的件登记进来，再给每个柜子配水位；没有主数据时库存与盘点都无从谈起',
                  'Register the parts first, then set levels per cabinet; without master data there is nothing to stock')}
                action={canWrite
                  ? <Button onClick={() => setMasterOpen(true)}>{tr('新建备件', 'New part')}</Button>
                  : <span className="text-[11px] text-zinc-500">{tr('请联系管理员登记备件', 'Ask an administrator to register parts')}</span>}
              />
            ) : (
              <>
                <Card className="space-y-2">
                  <div className="flex flex-wrap items-end gap-2">
                    <Select label={tr('备件', 'Part')} value={filterPart} onValueChange={setFilterPart}
                      options={partOptions} className="w-64" searchable />
                    <Select label={tr('中心', 'Section')} value={filterSection} onValueChange={setFilterSection}
                      options={sectionOptions} className="w-40" />
                    <div className="flex items-center gap-2 pb-1">
                      <Switch checked={onlyBelow} onCheckedChange={setOnlyBelow}
                        aria-label={tr('只看低于下限', 'Only below floor')} />
                      <span className="text-xs text-zinc-400">{tr('只看低于下限', 'Only below floor')}</span>
                    </div>
                    {filterLocation !== 0 && (
                      <Button size="sm" variant="subtle" onClick={() => setFilterLocation(0)}>
                        {tr('清除库位筛选', 'Clear cabinet filter')}
                      </Button>
                    )}
                    {/* P6：计数器只在数据**已就绪**时渲染。加载中或请求失败时
                        画「低于下限 0 条」等于在说"一个都不缺"，而真相是"没读到"。 */}
                    {levelState === 'ready' && (
                      <div className="ml-auto flex items-center gap-2 text-[11px] text-zinc-500">
                        <span>{tr(`低于下限 ${lowCount} 条`, `${lowCount} below floor`)}</span>
                        <span>{tr(`空箱 ${emptyCount} 条`, `${emptyCount} empty`)}</span>
                        {/* 「已加载 M / 共 N」：一页只取 200 条，而筛选后可能更多 ——
                            不写清楚会让"这一页没有"被读成"全都没有"。 */}
                        {levelsTotal > levels.length && (
                          <span className="text-zinc-600">
                            {tr(`已加载 ${levels.length} / 共 ${levelsTotal} 条`,
                              `${levels.length} of ${levelsTotal} loaded`)}
                          </span>
                        )}
                      </div>
                    )}
                  </div>
                  {locationsError != null && <StaleBanner error={locationsError} />}
                </Card>

                <div className="grid gap-3 lg:grid-cols-[260px_minmax(0,1fr)]">
                  {/* 库位树：库位的层级由 location_type 决定（station/vehicle → center → group）。 */}
                  <Card className="min-w-0 space-y-2 p-3">
                    <div className="text-xs text-zinc-500">{tr('库位', 'Cabinets')}</div>
                    {locations.length === 0 ? (
                      <div className="text-[11px] text-zinc-600">
                        {tr('还没有库位，请先在主数据里建中心库与站级柜',
                          'No cabinets yet — create a center store and station cabinets in master data')}
                      </div>
                    ) : (
                      <ul className="max-h-80 space-y-0.5 overflow-y-auto">
                        {locations.map((loc) => {
                          const active = filterLocation === loc.id;
                          return (
                            <li key={loc.id}>
                              <button
                                type="button"
                                aria-pressed={active}
                                onClick={() => setFilterLocation(active ? 0 : loc.id)}
                                className={`flex w-full items-center gap-1.5 rounded px-1.5 py-1 text-left text-[11px] ${
                                  active ? 'bg-indigo-500/15 text-zinc-100' : 'text-zinc-400 hover:bg-zinc-800/50'
                                }`}
                              >
                                <span className="min-w-0 flex-1 truncate font-mono">{loc.location_code}</span>
                                <span className="shrink-0 text-zinc-600">{tr(...klt(loc.location_type))}</span>
                                {!loc.enabled && (
                                  <span className="shrink-0 text-zinc-500">{tr('停用', 'Disabled')}</span>
                                )}
                              </button>
                            </li>
                          );
                        })}
                      </ul>
                    )}
                  </Card>

                  <div className="min-w-0">
                    {levelState === 'ready' && levelsError ? <StaleBanner error={levelsError} /> : null}
                    {levelState === 'ready' ? (
                      <MeTable
                        head={[
                          tr('备件', 'Part'),
                          tr('库位', 'Cabinet'),
                          tr('水位', 'Level'),
                          tr('下限/上限', 'Floor / ceiling'),
                          tr('状态', 'Status'),
                          tr('操作', 'Actions'),
                        ]}
                        stickyActions
                      >
                        {levels.map((lv) => {
                          const low = isLowStock(lv.qty, lv.min_qty);
                          return (
                            <tr key={lv.id} className="border-b border-zinc-800/40 last:border-0">
                              <td className="max-w-[220px] truncate px-3 py-2">
                                <span className="font-mono text-xs text-zinc-300">{lv.part_code}</span>
                                <span className="ml-2 text-[11px] text-zinc-500">{lv.part_name}</span>
                              </td>
                              <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                                {lv.location_code}
                              </td>
                              <td className="px-3 py-2">
                                <StockLevelBar qty={lv.qty} minQty={lv.min_qty} maxQty={lv.max_qty} unit={lv.unit} />
                              </td>
                              <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">
                                {lv.min_qty} / {lv.max_qty > 0 ? lv.max_qty : '—'}
                              </td>
                              <td className="px-3 py-2">
                                {/* 三个标志分开画：它们描述的是三件不同的事，
                                    而且**都不影响能不能领用**。 */}
                                <span className="flex flex-wrap items-center gap-1 whitespace-nowrap">
                                  {low && <Chip dense tone="warning">{tr('低于下限', 'Below floor')}</Chip>}
                                  {!lv.part_enabled && <Chip dense tone="default">{tr('停用', 'Disabled')}</Chip>}
                                  {lv.discontinued && <Chip dense tone="danger">{tr('停产', 'Discontinued')}</Chip>}
                                  {lv.part_deleted && <Chip dense tone="danger">{tr('主数据已删除', 'Part deleted')}</Chip>}
                                  {!low && lv.part_enabled && !lv.discontinued && !lv.part_deleted && (
                                    <span className="text-[11px] text-zinc-500">{tr('正常', 'OK')}</span>
                                  )}
                                </span>
                              </td>
                              <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                                {canWrite ? (
                                  <span className="flex items-center gap-1">
                                    <Button size="sm" variant="subtle" disabled={busy}
                                      onClick={() => void scanEmpty(lv)}>
                                      <ScanBarcode size={12} className="mr-1" />
                                      {tr('空箱扫码', 'Empty scan')}
                                    </Button>
                                    <Button size="sm" variant="subtle" onClick={() => setEditingLevel(lv)}>
                                      {tr('设水位', 'Set level')}
                                    </Button>
                                  </span>
                                ) : (
                                  <span className="text-[11px] text-zinc-600">{tr('只读', 'Read-only')}</span>
                                )}
                              </td>
                            </tr>
                          );
                        })}
                      </MeTable>
                    ) : levelState === 'loading' ? null : (
                      <PageEmpty
                        reason={levelState}
                        error={levelsError}
                        title={levelState === 'empty' ? tr('这些库位还没有水位', 'No levels in these cabinets yet') : undefined}
                        hint={levelState === 'empty'
                          ? tr('水位是「哪个柜子放多少件」：在主数据里建库位后，用「新建水位」把它和备件绑起来',
                            'A level ties a part to a cabinet: create the cabinet in master data, then add a level')
                          : undefined}
                        action={levelState === 'no-result'
                          ? <Button onClick={() => { setFilterPart(''); setFilterSection(''); setOnlyBelow(false); setFilterLocation(0); }}>
                            {tr('清除筛选', 'Clear filters')}
                          </Button>
                          : levelState === 'empty' && canWrite
                            // P9：首次无数据 + 有权限 → 卡片里必须有一个主按钮。
                            // 水位的可达路径是「主数据 → 给某件配水位」（水位是
                            // 「件 × 柜」的组合，没有"凭空建一条水位"这回事），
                            // 所以按钮直接把主数据弹窗打开。
                            ? <Button onClick={() => setMasterOpen(true)}>{tr('添加水位', 'Add a level')}</Button>
                            : levelState === 'error' || levelState === 'forbidden'
                              ? <Button onClick={() => void loadLevels()}>{tr('重试', 'Retry')}</Button>
                              : undefined}
                      />
                    )}
                  </div>
                </div>
              </>
            )}
          </TabsContent>

          {/* ------------------------ 补货与流水 ------------------------ */}
          <TabsContent value="flow" className="space-y-3">
            <Card className="space-y-2">
              <div className="flex items-center gap-2">
                <Truck size={14} className="text-zinc-500" />
                <span className="text-xs text-emerald-300">{tr('待补货', 'Open replenishment')}</span>
                <span className="text-[11px] text-zinc-600">
                  {tr('扫码空箱或人工调拨产生的未完成需求；停用/停产的件不会出现在建议里',
                    'Demands from empty scans or transfers; disabled or discontinued parts are filtered out')}
                </span>
                {replsTotal > openRepls.length && (
                  <span className="text-[11px] text-zinc-600">
                    {tr(`已加载 ${openRepls.length} / 共 ${replsTotal} 条`, `${openRepls.length} of ${replsTotal} loaded`)}
                  </span>
                )}
              </div>
              {replState === 'ready' && replError ? <StaleBanner error={replError} /> : null}
              {replState === 'ready' ? (
                <MeTable head={[tr('补货单', 'Code'), tr('备件', 'Part'), tr('去向', 'To'), tr('已到/需求', 'Received'), tr('状态', 'State'), tr('操作', 'Actions')]} stickyActions>
                  {openRepls.map((r) => (
                    <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">{r.repl_code}</td>
                      <td className="max-w-[200px] truncate px-3 py-2 text-[11px] text-zinc-300">
                        <span className="font-mono">{r.part_code}</span>
                        <span className="ml-2 text-zinc-500">{r.part_name}</span>
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{r.to_location_code}</td>
                      <td className="whitespace-nowrap px-3 py-2 tabular-nums text-[11px] text-zinc-300">
                        {/* 部分入库时需求保留，「已到 N/M」是唯一的进度视图（R-37-8）。 */}
                        {r.received_qty}/{r.requested_qty}
                      </td>
                      <td className="px-3 py-2">
                        <Chip dense tone={r.state === 'open' ? 'info' : 'default'}>
                          {r.state === 'open' ? tr('待入库', 'Open') : r.state === 'fulfilled' ? tr('已完成', 'Fulfilled') : r.state}
                        </Chip>
                        {r.part_discontinued && <Chip dense tone="danger">{tr('已停产', 'Discontinued')}</Chip>}
                      </td>
                      <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                        {canWrite ? (
                          <Button size="sm" variant="subtle" disabled={busy} onClick={() => setReceiving(r)}>
                            {tr('到货登记', 'Receive')}
                          </Button>
                        ) : (
                          <span className="text-[11px] text-zinc-600">{tr('只读', 'Read-only')}</span>
                        )}
                      </td>
                    </tr>
                  ))}
                </MeTable>
              ) : replState === 'loading' ? null : (
                <InCardEmpty reason={replState} error={replError}
                  title={replState === 'empty' ? tr('没有待补货的需求', 'No open replenishment') : undefined}
                  hint={replState === 'empty'
                    ? tr('柜子里缺货时扫码空箱就会生成需求；也可以直接人工调拨入库',
                      'Scan an empty cabinet to raise demand, or register a transfer directly')
                    : undefined}
                  action={replState === 'error' || replState === 'forbidden'
                    ? <Button onClick={() => void loadFlow()}>{tr('重试', 'Retry')}</Button>
                    : undefined}
                />
              )}
            </Card>

            <Card className="space-y-2">
              <div className="flex items-center gap-2">
                <ArrowRightLeft size={14} className="text-zinc-500" />
                <span className="text-xs text-amber-300">{tr('待换回', 'Awaiting swap-back')}</span>
                <span className="text-[11px] text-zinc-600">
                  {tr('用「仅应急」替代件领出去的件，没有换回之前这张工单关不掉（R-36-4）',
                    'Emergency substitutes block closing the order until swapped back')}
                </span>
                {movesTotal > unreplaced.length && (
                  <span className="text-[11px] text-zinc-600">
                    {tr(`已加载 ${unreplaced.length} / 共 ${movesTotal} 条`, `${unreplaced.length} of ${movesTotal} loaded`)}
                  </span>
                )}
              </div>
              {moveState === 'ready' && moveError ? <StaleBanner error={moveError} /> : null}
              {moveState === 'ready' ? (
                <MeTable head={[tr('备件', 'Part'), tr('库位', 'Cabinet'), tr('数量', 'Qty'), tr('来源', 'Source'), tr('应换回', 'Due'), tr('操作', 'Actions')]} stickyActions>
                  {unreplaced.map((mv) => {
                    const overdue = mv.replace_back_due_at ? new Date(mv.replace_back_due_at).getTime() < new Date(now).getTime() : false;
                    return (
                      <tr key={mv.id} className="border-b border-zinc-800/40 last:border-0">
                        <td className="max-w-[200px] truncate px-3 py-2 text-[11px] text-zinc-300">
                          <span className="font-mono">{mv.part_code}</span>
                          <span className="ml-2 text-zinc-500">{mv.part_name}</span>
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{mv.location_code}</td>
                        <td className="whitespace-nowrap px-3 py-2 tabular-nums text-[11px] text-zinc-300">{Math.abs(mv.delta_qty)}</td>
                        <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-400">
                          {tr(...(movementTypeLabel[mv.movement_type] ?? [mv.movement_type, mv.movement_type]))}
                          {mv.source_no && <span className="ml-1 font-mono text-zinc-500">{mv.source_no}</span>}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 text-[11px]">
                          <span className={overdue ? 'text-red-300' : 'text-zinc-400'}>{formatTime(mv.replace_back_due_at)}</span>
                          {overdue && <Chip dense tone="danger" className="ml-1">{tr('已超期', 'Overdue')}</Chip>}
                        </td>
                        <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                          {/* 换回是 orders:write，不是 stock:write：现场的技师有前者、
                              刻意没有后者，用 stock:write 会让「换回来了但标记不了」。 */}
                          {canReplaceBack ? (
                            <Button size="sm" variant="subtle" disabled={busy} onClick={() => void replaceBack(mv)}>
                              {tr('已换回', 'Swapped back')}
                            </Button>
                          ) : (
                            <span className="text-[11px] text-zinc-600">{tr('只读', 'Read-only')}</span>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </MeTable>
              ) : moveState === 'loading' ? null : (
                <InCardEmpty reason={moveState} error={moveError}
                  title={moveState === 'empty' ? tr('没有待换回的件', 'Nothing awaiting swap-back') : undefined}
                  hint={moveState === 'empty'
                    ? tr('这里只列「仅应急」替代件的领用记录；换回之后它就不再拦住关单',
                      'Only emergency substitute issues appear here; swapping back unblocks the order')
                    : undefined}
                  action={moveState === 'error' || moveState === 'forbidden'
                    ? <Button onClick={() => void loadFlow()}>{tr('重试', 'Retry')}</Button>
                    : undefined}
                />
              )}
            </Card>
          </TabsContent>

          {/* ---------------------------- 盘点 ---------------------------- */}
          <TabsContent value="stocktake" className="space-y-3">
            {/*
              领用被拦住的说明。这条**不是**错误提示，而是一条状态：盘点期间同中心
              不能领件（设计 §5.4④）。把它放在这里而不是只在领件那一刻弹 409，
              是因为「为什么今天领不了件」的答案应该能主动查到 —— 而不是等某个
              技师报「系统坏了」。文案与 409 的语义一致：等提交、或让库管放弃。
            */}
            {blockingTakes.length > 0 && (
              <Card className="space-y-2 border-amber-500/40 bg-amber-500/10">
                <div className="text-xs text-amber-100">
                  {tr(`${blockingTakes.length} 张盘点单正在录入：这些中心的领件会被拒绝（409 mechops.stocktake_in_progress）。等盘点提交后再领件；确需紧急领用，请让库管先提交或放弃该单。`,
                    `${blockingTakes.length} stocktake(s) are in progress: issuing parts in those sections is rejected with 409 mechops.stocktake_in_progress. Wait for the submit, or ask the storekeeper to submit or abandon it.`)}
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  {blockingTakes.map((t) => (
                    <span key={t.id} className="flex items-center gap-1">
                      <span className="font-mono text-[11px] text-amber-200">{t.take_code}</span>
                      <Button size="sm" variant="subtle" onClick={() => void openTake(t)}>
                        {tr('去那张单', 'Open it')}
                      </Button>
                    </span>
                  ))}
                </div>
              </Card>
            )}
            {picked ? (
              <StocktakeDetailPanel
                tr={tr}
                canWrite={canWrite}
                busy={busy}
                detail={picked}
                items={items}
                itemsTotal={itemsTotal}
                itemsPage={itemsPage}
                itemsState={itemsState}
                rateKnown={rateKnown}
                onPageChange={(p) => setItemsPage(p)}
                onStateChange={(st) => { setItemsState(st); setItemsPage(0); }}
                itemsLoading={itemsLoading}
                itemsError={itemsError}
                drafts={drafts}
                onDraftChange={(id, next) => setDrafts((prev) => ({ ...prev, [id]: next }))}
                onSave={() => void saveItems()}
                onSubmit={() => void submitTake()}
                onExclude={(item) => void excludeItem(item)}
                onBack={() => { setPicked(null); setSubmitBlock(null); }}
                block={submitBlock}
                onRunAction={(a) => void runBlockAction(a)}
                onExcludeUnentered={(lines) => void excludeUnentered(lines)}
                onRetryItems={() => void loadItems(picked.id, itemsPage, itemsState)}
                onAddSurplus={() => setSurplusOpen(true)}
              />
            ) : takeState === 'ready' ? (
              <>
                {takesTotal > takes.length && (
                  <div className="text-[11px] text-zinc-600">
                    {tr(`已加载 ${takes.length} / 共 ${takesTotal} 张`, `${takes.length} of ${takesTotal} loaded`)}
                  </div>
                )}
              <MeTable
                head={[
                  tr('盘点单', 'Stocktake'),
                  tr('范围', 'Scope'),
                  tr('状态', 'State'),
                  tr('已盘/未盘/排除', 'Counted / pending / excluded'),
                  tr('建单时间', 'Created'),
                  tr('操作', 'Actions'),
                ]}
                stickyActions
              >
                {takes.map((t) => (
                  <tr key={t.id} className="border-b border-zinc-800/40 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{t.take_code}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-400">
                      {t.scope_all ? tr('全库', 'All') : t.section_code || '—'}
                      <span className="ml-1 text-zinc-600">{tr(`共 ${t.line_count} 行`, `${t.line_count} lines`)}</span>
                    </td>
                    <td className="px-3 py-2">
                      <Chip dense tone={t.state === 'submitted' ? 'success' : 'info'}>
                        {tr(...(stocktakeStateLabel[t.state] ?? [t.state, t.state]))}
                      </Chip>
                      {t.superseded_by != null && (
                        <Chip dense tone="default" className="ml-1">{tr('已被重开单取代', 'Superseded')}</Chip>
                      )}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 tabular-nums text-[11px] text-zinc-400">
                      {t.counted_count} / {t.unentered_count} / {t.excluded_count}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(t.created_at)}</td>
                    <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                      <Button size="sm" variant="subtle" onClick={() => void openTake(t)}>
                        {t.state === 'draft' ? tr('录入', 'Enter counts') : tr('查看', 'View')}
                      </Button>
                    </td>
                  </tr>
                ))}
              </MeTable>
              </>
            ) : takeState === 'loading' ? null : (
              <PageEmpty
                reason={takeState}
                error={takesError}
                title={takeState === 'empty' ? tr('还没有盘点单', 'No stocktakes yet') : undefined}
                hint={takeState === 'empty'
                  ? tr('盘点是「账实对账」：建单时冻结账面，录入实盘数，提交时整单校验后才改库存',
                    'A stocktake freezes the book quantity, records the physical count, and only then adjusts stock')
                  : undefined}
                action={takeState === 'empty' && canWrite
                  ? <Button onClick={() => setCreateOpen(true)}>{tr('新建盘点', 'New stocktake')}</Button>
                  : takeState === 'error' || takeState === 'forbidden'
                    ? <Button onClick={() => void loadTakes()}>{tr('重试', 'Retry')}</Button>
                    : undefined}
              />
            )}
          </TabsContent>
        </Tabs>
      </div>

      {/* 主数据抽屉：备件 + 库位（水位与盘点都要选它们，属于前置数据）。 */}
      <MasterDataModal
        open={masterOpen}
        onClose={() => setMasterOpen(false)}
        canWrite={canWrite}
        parts={parts}
        partsTotal={partsTotal}
        partsLoading={partsLoading}
        partsError={partsError}
        locations={locations}
        onChanged={async () => { await Promise.all([loadParts(), loadLocations(), loadLevels()]); }}
        onNotice={setNotice}
        onAddLevel={(part) => setLevelForPart(part)}
      />

      {levelForPart && (
        <LevelModal
          level={null}
          part={levelForPart}
          locations={locations}
          busy={busy}
          onClose={() => setLevelForPart(null)}
          onSave={async (min, max, kanban, locationId) => {
            setBusy(true);
            setPageError(null);
            try {
              await createStockLevel({
                part_id: levelForPart.id,
                location_id: locationId ?? 0,
                min_qty: min,
                max_qty: max,
                kanban_state: kanban,
              });
              setLevelForPart(null);
              await Promise.all([loadLevels(), loadParts()]);
              setNotice(tr(`已为 ${levelForPart.part_code} 配好水位`, `Level created for ${levelForPart.part_code}`));
            } catch (err) {
              setPageError(err);
            } finally {
              setBusy(false);
            }
          }}
        />
      )}

      {editingLevel && (
        <LevelModal
          level={editingLevel}
          busy={busy}
          onClose={() => setEditingLevel(null)}
          onSave={(min, max, kanban) => void saveLevel(editingLevel, min, max, kanban)}
        />
      )}

      {receiving && (
        <ReceiveModal
          repl={receiving}
          busy={busy}
          onClose={() => setReceiving(null)}
          onSave={(qty, note) => void receive(receiving, qty, note)}
        />
      )}

      {surplusOpen && picked && (
        <SurplusModal
          tr={tr}
          stocktakeId={picked.id}
          parts={parts}
          locations={locations}
          onClose={() => setSurplusOpen(false)}
          onCreated={async (detail) => {
            setSurplusOpen(false);
            setPicked(detail);
            setRateKnown(true);
            await loadItems(detail.id, 0, itemsState);
            setNotice(tr('已加一条盘盈行（账面取当下真实值）', 'Surplus line added with the current book quantity'));
          }}
        />
      )}

      {createOpen && (
        <CreateStocktakeModal
          tr={tr}
          locations={locations}
          onClose={() => setCreateOpen(false)}
          onCreated={async (detail) => {
            setCreateOpen(false);
            setNotice(tr(`已建单 ${detail.take_code}（${detail.line_count} 行，账面已冻结）`,
              `Created ${detail.take_code} with ${detail.line_count} lines; book quantities are frozen`));
            await loadTakes();
            await openTake(detail);
          }}
        />
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// 盘点明细 + 提交（含 409 的两个动作）
// ---------------------------------------------------------------------------

type Draft = { actual: string; reason: string; note: string };

function StocktakeDetailPanel({
  tr,
  canWrite,
  busy,
  detail,
  items,
  itemsTotal,
  itemsPage,
  itemsState,
  rateKnown,
  onPageChange,
  onStateChange,
  itemsLoading,
  itemsError,
  drafts,
  onDraftChange,
  onSave,
  onSubmit,
  onExclude,
  onBack,
  block,
  onRunAction,
  onExcludeUnentered,
  onRetryItems,
  onAddSurplus,
}: {
  tr: (zh: string, en: string) => string;
  canWrite: boolean;
  busy: boolean;
  detail: StocktakeDetail;
  items: StocktakeItemRow[];
  itemsTotal: number;
  /** 0-based，与 PaginationFooter 一致 */
  itemsPage: number;
  /** '' = 全部；'unentered' = 只看还没盘的（默认视图） */
  itemsState: string;
  /** false = 详情没取到，rate 是占位值，界面必须画「—」而不是 0% */
  rateKnown: boolean;
  onPageChange: (page: number) => void;
  onStateChange: (state: string) => void;
  itemsLoading: boolean;
  itemsError: unknown;
  drafts: Record<number, Draft>;
  onDraftChange: (id: number, next: Draft) => void;
  onSave: () => void;
  onSubmit: () => void;
  onExclude: (item: StocktakeItemRow) => void;
  onBack: () => void;
  block: { err: unknown; lines: BookChangedLine[] } | null;
  onRunAction: (a: ErrAction) => void;
  onExcludeUnentered: (lines: UnenteredLine[]) => void;
  onRetryItems: () => void;
  onAddSurplus: () => void;
}) {
  const editable = detail.state === 'draft' && detail.superseded_by == null && canWrite;
  const code = block ? apiCode(block.err) : '';
  const actions = block ? apiActions(block.err) : [];
  // 400「还有未盘行」的清单：每行带**真实 item_id**，所以排除可以按行发起。
  const unenteredSummary = block ? unenteredLines(block.err) : [];

  return (
    <Card className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="ghost" onClick={onBack}>{tr('返回列表', 'Back to list')}</Button>
        <span className="font-mono text-xs text-zinc-200">{detail.take_code}</span>
        <Chip dense tone={detail.state === 'submitted' ? 'success' : 'info'}>
          {tr(...(stocktakeStateLabel[detail.state] ?? [detail.state, detail.state]))}
        </Chip>
        <span className="text-[11px] text-zinc-500">
          {tr(`已盘 ${detail.counted_count} / 未盘 ${detail.unentered_count} / 排除 ${detail.excluded_count} / 共 ${detail.line_count}`,
            `${detail.counted_count} counted, ${detail.unentered_count} pending, ${detail.excluded_count} excluded of ${detail.line_count}`)}
        </span>
        {detail.state === 'submitted' && (
          // P5：详情没取到时 rate 只是个占位 0，画出来就是"相符率 0%"这个假数字。
          // 未知就画「—」，并把口径文案留在 title 里（口径是随响应来的）。
          <span className="text-[11px] text-zinc-300" title={detail.rate_denominator_note}>
            {rateKnown
              ? tr(`相符率 ${detail.rate}%（有差异 ${detail.diff_lines} 行）`,
                `${detail.rate}% match (${detail.diff_lines} diff lines)`)
              : tr('相符率 —（详情未取到）', 'match rate — (detail unavailable)')}
          </span>
        )}
        <span className="ml-auto flex items-center gap-2">
          {editable && (
            <>
              <Button size="sm" variant="ghost" disabled={busy} onClick={onAddSurplus}>
                {tr('加盘盈行', 'Add surplus line')}
              </Button>
              <Button size="sm" variant="ghost" disabled={busy} onClick={onSave}>
                {busy ? tr('保存中…', 'Saving…') : tr('保存录入', 'Save counts')}
              </Button>
              <Button size="sm" disabled={busy} onClick={onSubmit}>
                {tr('提交并调账', 'Submit')}
              </Button>
            </>
          )}
        </span>
      </div>

      {/*
        提交失败的结构化说明。三条路径分开处理，因为它们要用户做的事**完全不同**：
          409 book_changed   → 两个动作（服务端给的路径），重开保留已录实盘数
          400 unentered      → 把剩下的行录完，或显式排除
          其它               → 原样显示服务端的句子（可能是并发提交 = 409 conflict）
      */}
      {block && (
        <div role="alert" className="space-y-2 rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-100">
          <div className="font-medium">
            {code === 'mechops.stocktake_book_changed'
              ? tr('提交被拒：你盘点期间这些库位的账面变了（整单未生效）',
                'Rejected: the book quantity changed while you were counting (nothing was applied)')
              : code === 'mechops.stocktake_unentered'
                ? tr('提交被拒：还有未盘的行（未录入 ≠ 盘为 0）',
                  'Rejected: some lines are still uncounted (blank is not zero)')
                : tr('提交被拒', 'Rejected')}
          </div>
          {block.lines.length > 0 && (
            <ul className="space-y-0.5 font-mono">
              {block.lines.map((line) => (
                <li key={line.item_id}>
                  {line.part_code}@{line.location_code}
                  <span className="ml-2 text-amber-200/80">
                    {tr(`账面 ${line.book_qty} → 现在 ${line.current_qty}`, `book ${line.book_qty} → now ${line.current_qty}`)}
                  </span>
                </li>
              ))}
            </ul>
          )}
          {unenteredSummary.length > 0 && (
            <>
              <ul className="space-y-0.5 font-mono">
                {unenteredSummary.slice(0, 8).map((line) => (
                  <li key={line.item_id}>{line.part_code}@{line.location_code}</li>
                ))}
                {unenteredSummary.length > 8 && (
                  <li className="text-amber-200/70">{tr(`…等 ${unenteredSummary.length} 行`, `…${unenteredSummary.length} lines in total`)}</li>
                )}
              </ul>
              {/*
                整单动作在这里是**逐行**的（P2）：排除必须按 item_id 发起，而
                一个 actions[].path 表达不了 N 个 id。所以这条按钮由前端驱动，
                服务端只提供数据（每行真实 item_id）。
                上限 50：再多就不该"一键排除"了 —— 那等于替用户决定"这些都不盘了"，
                而几十行的决定值得他先看看清单。
              */}
              {unenteredSummary.length <= 50 ? (
                <Button size="sm" variant="subtle" disabled={busy}
                  onClick={() => onExcludeUnentered(unenteredSummary)}>
                  {tr(`把这 ${unenteredSummary.length} 行标记「未盘并排除」`,
                    `Exclude these ${unenteredSummary.length} line(s)`)}
                </Button>
              ) : (
                // R5：按钮消失必须给解释。60 行"一键全排除"等于替用户决定
                // "这些都不盘了"，那是他自己的账，得由他一行一行点。
                <div className="text-[11px] text-amber-200/80">
                  {tr(`未盘 ${unenteredSummary.length} 行，超过 50 行不提供一键排除（那等于替你决定"这些都不盘了"）。请用「只看未盘」逐行排除，或先把剩下的录完。`,
                    `${unenteredSummary.length} uncounted lines is above the 50-line one-click limit (that would decide "none of these count" for you). Exclude line by line in the "Not counted only" view, or finish counting them.`)}
                </div>
              )}
            </>
          )}
          {/* 动作按钮：label / method / path 全部来自响应。**不自己拼路径**。 */}
          {actions.length > 0 && (
            <div className="flex flex-wrap items-center gap-2 pt-1">
              {actions.map((a) => (
                <Button key={a.action} size="sm" variant={a.action === 'reopen' ? 'primary' : 'subtle'}
                  disabled={busy} onClick={() => onRunAction(a)}>
                  {a.label}
                </Button>
              ))}
            </div>
          )}
          {code === 'mechops.stocktake_book_changed' && (
            <div className="text-[11px] text-amber-200/80">
              {tr('「按当前账面重开」只刷新账面，你已录的实盘数会原样保留；放弃则这半天录的数作废',
                'Reopening only refreshes the book quantity and keeps every count you entered; abandoning discards them')}
            </div>
          )}
          <div className="font-mono text-[10px] text-amber-200/70">{apiCode(block.err) || errorText(block.err)}</div>
        </div>
      )}

      <div className="flex flex-wrap items-center gap-2">
        <Select label={tr('视图', 'View')} value={itemsState} onValueChange={onStateChange}
          options={[
            { value: 'unentered', label: tr('只看未盘', 'Not counted only') },
            { value: 'counted', label: tr('只看已盘', 'Counted only') },
            { value: 'excluded', label: tr('只看已排除', 'Excluded only') },
            { value: '', label: tr('全部', 'All') },
          ]} className="w-40" />
        <span className="text-[11px] text-zinc-500">
          {/* 两句话必须说对：200 是服务端 Page.Normalize 的上限，800 是
              stocktakeItemPatchMax（一次保存的行数上限）。 */}
          {tr(`一页最多读 200 行（服务端上限），一次最多保存 800 行`,
            `Up to 200 lines per page (server limit); up to 800 lines per save`)}
        </span>
      </div>

      {itemsTotal > items.length && (
        <div role="status" className="rounded border border-zinc-800/60 bg-zinc-900/40 px-2 py-1.5 text-[11px] text-zinc-400">
          {tr(`本页 ${items.length} 行 / 共 ${itemsTotal} 行 —— 用下方分页翻页，或切「只看未盘」继续录`,
            `${items.length} of ${itemsTotal} lines on this page; page through below, or switch to "Not counted only"`)}
        </div>
      )}

      {itemsError != null ? (
        <div role="alert" className="flex items-center gap-2 text-[11px] text-red-300">
          <span>{tr('明细读取失败：', 'Failed to load lines: ')}{errorText(itemsError)}</span>
          <Button size="sm" variant="ghost" onClick={onRetryItems}>{tr('重试', 'Retry')}</Button>
        </div>
      ) : itemsLoading && items.length === 0 ? null : items.length === 0 ? (
        /*
          R1：空态必须分两件事，它们的处置完全不同 ——
            · 本单真的 0 行（`line_count === 0`）：建单时那个范围没配水位，得回去补水位；
            · 当前**视图**筛掉了所有行：单里有 N 行，只是不在此视图里。
          上一轮无条件写「这张单没有明细行」，于是在已提交单的「查看」路径上，
          同一屏左边写着"共 3 行"、右边写着"没有明细行" —— 这是账实对账的证据页，
          自相矛盾的证据比没有证据更糟。出口是「查看全部行」。
        */
        detail.line_count === 0 ? (
          <InCardEmpty reason="empty"
            title={tr('这张单没有明细行', 'This stocktake has no lines')}
            hint={tr('建单时冻结 0 行说明当时这些库位没有配水位', 'Zero frozen lines means no level existed in that scope')} />
        ) : (
          <InCardEmpty reason="no-result"
            title={itemsState === 'unentered'
              ? tr(`没有未盘的行（本单共 ${detail.line_count} 行）`, `No uncounted lines left (this stocktake has ${detail.line_count})`)
              : tr(`没有符合当前视图的行（本单共 ${detail.line_count} 行）`,
                `No lines match this view (this stocktake has ${detail.line_count})`)}
            hint={tr('换个视图可以看到其它行；已提交的单默认展示全部',
              'Switch the view to see the other lines; a submitted stocktake shows all lines by default')}
            action={itemsState ? <Button onClick={() => onStateChange('')}>{tr('查看全部行', 'Show all lines')}</Button> : undefined} />
        )
      ) : (
        <MeTable head={[
          tr('备件', 'Part'),
          tr('库位', 'Cabinet'),
          tr('账面', 'Book'),
          tr('实盘', 'Counted'),
          tr('差异', 'Diff'),
          tr('原因', 'Reason'),
          tr('备注', 'Note'),
          tr('操作', 'Actions'),
        ]} stickyActions>
          {items.map((item) => {
            const draft = drafts[item.id] ?? {
              actual: item.actual_qty == null ? '' : String(item.actual_qty),
              reason: item.diff_reason ?? '',
              note: item.note ?? '',
            };
            // 清空输入框 = 「还没盘」（null），**不是** 0：这一条就是
            // R-38-2「未录入 ≠ 盘为 0」在界面上的样子。
            const liveActual = draft.actual === '' ? null : Number(draft.actual);
            const safeActual = liveActual != null && Number.isFinite(liveActual) ? liveActual : null;
            const direction = directionOf(item.book_qty, safeActual);
            const diff = safeActual == null ? null : safeActual - item.book_qty;
            const excluded = item.state === 'excluded';
            return (
              <tr key={item.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="max-w-[200px] truncate px-3 py-2">
                  <span className="font-mono text-xs text-zinc-300">{item.part_code}</span>
                  <span className="ml-2 text-[11px] text-zinc-500">{item.part_name}</span>
                  {/* 明细里的三态同样是标签，不是禁用：盘点是「把账改成实」，
                      主数据的状态不改变这一行要不要盘。 */}
                  {/* P8：三个标志各自是一个事实，任何一处都不抑制另一个。
                      `part_enabled=false` 在"主数据被删"时会由 COALESCE 兜成
                      false（fail-closed），所以它和「主数据已删除」同时出现是
                      **正确**的：前者说"系统里查不到一件可用的"，后者说"为什么"。
                      抑制掉它，用户就只看到"删除"而看不出"这一行已经不可引用"。 */}
                  {!item.part_enabled && <Chip dense tone="default" className="ml-1">{tr('停用', 'Disabled')}</Chip>}
                  {item.part_discontinued && <Chip dense tone="danger" className="ml-1">{tr('停产', 'Discontinued')}</Chip>}
                  {item.part_deleted && <Chip dense tone="danger" className="ml-1">{tr('主数据已删除', 'Deleted')}</Chip>}
                </td>
                <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{item.location_code}</td>
                <td className="whitespace-nowrap px-3 py-2 tabular-nums text-[11px] text-zinc-300">{item.book_qty}</td>
                <td className="px-3 py-2">
                  <Input
                    aria-label={tr(`实盘数 ${item.part_code}@${item.location_code}`, `Counted qty ${item.part_code}@${item.location_code}`)}
                    type="number"
                    min={0}
                    className="w-20"
                    disabled={!editable || excluded}
                    value={draft.actual}
                    placeholder={tr('未盘', 'blank')}
                    onChange={(e) => {
                      // 实盘数一改，方向就可能变；方向变成「无差异」而原因还
                      // 留着，保存时会被服务端 400（无差异行不允许填原因）。
                      // 就地一起清掉，用户不用再手动删一次。
                      const next = e.target.value;
                      const nextActual = next === '' ? null : Number(next);
                      const nextDir = directionOf(item.book_qty, Number.isFinite(nextActual as number) ? nextActual : null);
                      onDraftChange(item.id, {
                        ...draft,
                        actual: next,
                        reason: nextDir === draft.reason || nextDir !== '' ? draft.reason : '',
                      });
                    }}
                  />
                </td>
                <td className="whitespace-nowrap px-3 py-2 tabular-nums text-[11px]">
                  {excluded ? (
                    <Chip dense tone="default">{tr('已排除', 'Excluded')}</Chip>
                  ) : diff == null ? (
                    <span className="text-zinc-600">{tr('未盘', 'Not counted')}</span>
                  ) : diff === 0 ? (
                    <span className="text-emerald-400">{tr('无差异', 'No diff')}</span>
                  ) : (
                    <span className={diff < 0 ? 'text-amber-300' : 'text-sky-300'}>
                      {diff > 0 ? `+${diff}` : diff}
                      <span className="ml-1 text-zinc-500">{diff < 0 ? tr('盘亏', 'shortage') : tr('盘盈', 'surplus')}</span>
                    </span>
                  )}
                </td>
                <td className="px-3 py-2">
                  {/* 选项按方向过滤：让用户只能选「解释得通」的那一个。
                      无差异时只剩「不填」—— R-38-5 不允许无差异行带原因。 */}
                  <Select
                    label={tr('差异原因', 'Diff reason')}
                    value={draft.reason}
                    onValueChange={(v) => onDraftChange(item.id, { ...draft, reason: v })}
                    options={reasonOptions(direction, tr)}
                    disabled={!editable || excluded}
                    className="w-48"
                  />
                </td>
                <td className="px-3 py-2">
                  <Input
                    aria-label={tr(`备注 ${item.part_code}@${item.location_code}`, `Note ${item.part_code}@${item.location_code}`)}
                    className="w-40"
                    disabled={!editable || excluded}
                    value={draft.note}
                    onChange={(e) => onDraftChange(item.id, { ...draft, note: e.target.value })}
                  />
                </td>
                <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                  {excluded ? (
                    <span className="text-[11px] text-zinc-600">{tr(...itemStateLabel.excluded)}</span>
                  ) : (
                    <Button size="sm" variant="subtle" disabled={!editable || busy}
                      onClick={() => onExclude(item)}>
                      {tr('未盘并排除', 'Exclude')}
                    </Button>
                  )}
                </td>
              </tr>
            );
          })}
        </MeTable>
      )}

      {/* 分页脚（P1）。`total` 用服务端报的总行数，而不是"本页有几行"——
          300 行的单在第一页只有 200 行，靠本页行数永远翻不到第二页。 */}
      {itemsTotal > 0 && (
        <PaginationFooter
          page={itemsPage}
          pageSize={ITEM_PAGE_SIZE}
          shown={items.length}
          total={itemsTotal}
          loading={itemsLoading}
          onPageChange={onPageChange}
        />
      )}
    </Card>
  );
}

// ---------------------------------------------------------------------------
// 建单（先预览行数，再按闸门二次确认）
// ---------------------------------------------------------------------------

function CreateStocktakeModal({
  tr,
  locations,
  onClose,
  onCreated,
}: {
  tr: (zh: string, en: string) => string;
  locations: StockLocationRow[];
  onClose: () => void;
  onCreated: (detail: StocktakeDetail) => void;
}) {
  const [scopeAll, setScopeAll] = useState(false);
  const [sectionCode, setSectionCode] = useState('');
  const [pickedLocations, setPickedLocations] = useState<number[]>([]);
  const [preview, setPreview] = useState<StocktakePreview | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);

  const selectable = locations.filter((l) => l.location_type === 'station' || l.location_type === 'vehicle' || l.location_type === 'center');

  function toggleLocation(id: number) {
    setPreview(null);
    setConfirmed(false);
    setPickedLocations((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));
  }

  const scopeBody = () => ({
    location_ids: pickedLocations,
    part_ids: [] as number[],
    all: scopeAll,
  });

  async function runPreview() {
    setBusy(true);
    setErr(null);
    try {
      const out = await previewStocktake({
        location_ids: pickedLocations.join(','),
        part_ids: '',
        all: scopeAll,
        section_code: sectionCode || undefined,
      });
      setPreview(out);
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  async function submit() {
    setBusy(true);
    setErr(null);
    try {
      const detail = await createStocktake({
        scope: scopeBody(),
        section_code: sectionCode || undefined,
        confirm_all: confirmed,
      });
      onCreated(detail);
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  const needConfirm = preview?.requires_double_confirm === true;
  const canSubmit = !busy
    && (scopeAll || pickedLocations.length > 0 || sectionCode !== '')
    && (!needConfirm || confirmed);

  return (
    <Modal open onClose={onClose} title={tr('新建盘点单', 'New stocktake')} size="lg"
      footer={
        <div className="flex items-center gap-2">
          <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
          <Button variant="ghost" disabled={busy} onClick={() => void runPreview()}>
            {tr('预览行数', 'Preview rows')}
          </Button>
          <Button disabled={!canSubmit} onClick={() => void submit()}>
            {busy ? tr('处理中…', 'Working…') : tr('建单（冻结账面）', 'Create')}
          </Button>
        </div>
      }
    >
      <div className="space-y-3 text-xs text-zinc-300">
        <p className="text-[11px] text-zinc-500">
          {tr('建单那一刻会把每个「备件 × 库位」的账面数抄下来冻结；之后无论谁领用或补货，本单的账面都不再变。',
            'Creating a stocktake freezes the book quantity of every part and cabinet; later issues do not change it.')}
        </p>
        <div className="flex items-center gap-2">
          <Switch checked={scopeAll} onCheckedChange={(v) => { setScopeAll(v); setPreview(null); setConfirmed(false); }}
            aria-label={tr('全库盘点', 'All locations')} />
          <span>{tr('全库盘点（所有库位）', 'All locations')}</span>
        </div>
        <div>
          <Label htmlFor="st-section">{tr('中心（可选）', 'Section (optional)')}</Label>
          <Input id="st-section" value={sectionCode} placeholder="S01"
            onChange={(e) => { setSectionCode(e.target.value); setPreview(null); setConfirmed(false); }} />
        </div>
        {!scopeAll && (
          <div>
            <div className="mb-1 text-[11px] text-zinc-500">{tr('选择库位（不选则只按中心）', 'Pick cabinets (or use the section only)')}</div>
            <ul className="max-h-52 space-y-0.5 overflow-y-auto rounded border border-zinc-800/60 p-2">
              {selectable.map((l) => (
                <li key={l.id}>
                  <label className="flex cursor-pointer items-center gap-2 text-[11px]">
                    <input
                      type="checkbox"
                      checked={pickedLocations.includes(l.id)}
                      onChange={() => toggleLocation(l.id)}
                    />
                    <span className="font-mono">{l.location_code}</span>
                    <span className="text-zinc-500">{tr(...klt(l.location_type))}</span>
                  </label>
                </li>
              ))}
            </ul>
          </div>
        )}
        {preview && (
          <div className={preview.requires_double_confirm ? 'rounded border border-amber-500/40 bg-amber-500/10 px-2 py-1.5 text-[11px] text-amber-100' : 'text-[11px] text-zinc-400'}>
            {tr(`这个范围会生成 ${preview.estimated_rows} 行明细`, `This scope creates ${preview.estimated_rows} lines`)}
            {preview.requires_double_confirm && (
              <div className="mt-1 space-y-1">
                <div>
                  {tr(`超过 ${preview.all_confirm_threshold} 行阈值，必须显式确认（全库盘点误点一次能让库卡住半天）`,
                    `Above the ${preview.all_confirm_threshold}-line threshold: explicit confirmation is required`)}
                </div>
                <label className="flex items-center gap-2">
                  <input type="checkbox" checked={confirmed} onChange={(e) => setConfirmed(e.target.checked)} />
                  {tr(`我确认要盘这 ${preview.estimated_rows} 行`, `I confirm counting ${preview.estimated_rows} lines`)}
                </label>
              </div>
            )}
          </div>
        )}
        {err != null && (
          <div role="alert" className="text-[11px] text-red-300">
            {isConflict(err)
              ? tr('建单冲突，请刷新后重试', 'Conflicting create; refresh and retry')
              : isInvalidArgument(err) ? errorText(err) : errorText(err)}
          </div>
        )}
      </div>
    </Modal>
  );
}

// ---------------------------------------------------------------------------
// 盘盈行（R-38-3）
//
// 「账上没有、实物有」是历史账实不符与退料无门的唯一纠正入口。两件事必须说清：
//  - `book_qty` 取**当下真实账面**（通常 0），不是硬写 0：如果这个柜子其实记着
//    3 个，用户从盘盈入口录 7，那不是「盘盈 7 个」而是「账实差 4 个」。
//  - 归因（note 或原因）**至少给一个**：凭空给账面加量，事后得有人能解释。
//    服务端对两个都空会 400，这里提前拦住并把话说明白。
// ---------------------------------------------------------------------------

function SurplusModal({
  tr,
  stocktakeId,
  parts,
  locations,
  onClose,
  onCreated,
}: {
  tr: (zh: string, en: string) => string;
  stocktakeId: number;
  parts: SparePartView[];
  locations: StockLocationRow[];
  onClose: () => void;
  onCreated: (detail: StocktakeDetail) => void;
}) {
  const [partId, setPartId] = useState('');
  const [locationId, setLocationId] = useState('');
  const [actual, setActual] = useState('1');
  const [reason, setReason] = useState('');
  const [note, setNote] = useState('');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);

  const partOptions = parts.map((p) => ({ value: String(p.id), label: `${p.part_code} · ${p.name}` }));
  const locationOptions = locations.map((l) => ({ value: String(l.id), label: `${l.location_code} · ${tr(...klt(l.location_type))}` }));
  const hasAttribution = reason !== '' || note.trim() !== '';

  async function submit() {
    setBusy(true);
    setErr(null);
    try {
      const detail = await createStocktakeItem(stocktakeId, {
        part_id: Number(partId),
        location_id: Number(locationId),
        actual_qty: Number(actual),
        diff_reason: reason || undefined,
        note: note.trim() || undefined,
      });
      onCreated(detail);
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal open onClose={onClose} title={tr('加一条盘盈行', 'Add a surplus line')} size="md"
      footer={
        <div className="flex items-center gap-2">
          <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
          <Button disabled={busy || !partId || !locationId || !hasAttribution} onClick={() => void submit()}>
            {tr('添加', 'Add')}
          </Button>
        </div>
      }
    >
      <div className="space-y-3 text-xs">
        <div>
          <Label htmlFor="sp-part">{tr('备件', 'Part')}</Label>
          <Select id="sp-part" label={tr('备件', 'Part')} value={partId} onValueChange={setPartId}
            options={[{ value: '', label: tr('请选择备件', 'Pick a part') }, ...partOptions]} className="w-full" searchable />
        </div>
        <div>
          <Label htmlFor="sp-location">{tr('库位', 'Cabinet')}</Label>
          <Select id="sp-location" label={tr('库位', 'Cabinet')} value={locationId} onValueChange={setLocationId}
            options={[{ value: '', label: tr('请选择库位', 'Pick a cabinet') }, ...locationOptions]} className="w-full" />
        </div>
        <div>
          <Label htmlFor="sp-actual">{tr('实盘数量', 'Counted qty')}</Label>
          <Input id="sp-actual" type="number" min={1} value={actual} onChange={(e) => setActual(e.target.value)} />
        </div>
        <div>
          <Label htmlFor="sp-reason">{tr('差异原因（可选）', 'Reason (optional)')}</Label>
          <Select id="sp-reason" label={tr('差异原因', 'Reason')} value={reason} onValueChange={setReason} className="w-full"
            options={reasonOptions('surplus', tr)} />
        </div>
        <div>
          <Label htmlFor="sp-note">{tr('备注（与原因至少给一个）', 'Note (reason or note is required)')}</Label>
          <Input id="sp-note" value={note} placeholder={tr('例如：系统上线基线 2026-07-01', 'e.g. baseline 2026-07-01')}
            onChange={(e) => setNote(e.target.value)} />
        </div>
        <div className="text-[11px] text-zinc-500">
          {tr('账面数取这个柜子当下的真实值（没有水位行时天然为 0）；原因与备注至少填一个。',
            'The book quantity is whatever that cabinet currently holds (0 when no row exists); fill a reason or a note.')}
        </div>
        {err != null && <div role="alert" className="text-[11px] text-red-300">{errorText(err)}</div>}
      </div>
    </Modal>
  );
}

// ---------------------------------------------------------------------------
// 主数据（备件 + 库位）
// ---------------------------------------------------------------------------

function MasterDataModal({
  open,
  onClose,
  canWrite,
  parts,
  partsTotal,
  partsLoading,
  partsError,
  locations,
  onChanged,
  onNotice,
  onAddLevel,
}: {
  open: boolean;
  onClose: () => void;
  canWrite: boolean;
  parts: SparePartView[];
  partsTotal: number;
  partsLoading: boolean;
  partsError: unknown;
  locations: StockLocationRow[];
  onChanged: () => Promise<void>;
  onNotice: (text: string) => void;
  /** 配水位交给页面渲染（同层弹窗，避免嵌套 Modal 被外层当成点击外面而关闭）。 */
  onAddLevel: (part: SparePartView) => void;
}) {
  const { tr } = useI18n();
  const [tab, setTab] = useState<'parts' | 'locations'>('parts');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const [form, setForm] = useState({ part_code: '', name: '', unit: '个' });

  async function createPart() {
    setBusy(true);
    setErr(null);
    try {
      await createSparePart({ part_code: form.part_code.trim(), name: form.name.trim(), unit: form.unit.trim() || '个' });
      setForm({ part_code: '', name: '', unit: '个' });
      await onChanged();
      onNotice(tr('已新增备件', 'Part created'));
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  async function toggleEnabled(part: SparePartView) {
    setBusy(true);
    setErr(null);
    try {
      await updateSparePart(part.id, { enabled: !part.enabled });
      await onChanged();
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  async function discontinue(part: SparePartView) {
    setBusy(true);
    setErr(null);
    try {
      // 先 confirm=false 算影响面（R-36-6 的预览），有在途工单时如实告知。
      const impact = await discontinueSparePart(part.id, { confirm: false });
      const res = await discontinueSparePart(part.id, {
        confirm: true,
        due_note: tr('T-42 页面登记停产', 'Discontinued from the inventory page'),
      });
      onNotice(res.already_discontinued
        ? tr(`${part.part_code} 早已停产`, `${part.part_code} was already discontinued`)
        : tr(`${part.part_code} 已停产（影响面：在途工单 ${impact.open_orders} 张、绑定 ${impact.bindings} 条）`,
          `${part.part_code} discontinued (${impact.open_orders} open orders, ${impact.bindings} bindings affected)`));
      await onChanged();
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal open={open} onClose={onClose} title={tr('主数据', 'Master data')} size="xl">
      <div className="space-y-3">
        <Tabs value={tab} onValueChange={(v) => setTab(v as 'parts' | 'locations')}>
          <TabsList className="mb-3">
            <TabsTrigger value="parts">{tr('备件', 'Parts')}</TabsTrigger>
            <TabsTrigger value="locations">{tr('库位', 'Cabinets')}</TabsTrigger>
          </TabsList>
          <TabsContent value="parts" className="space-y-3">
            {canWrite && (
              <div className="flex flex-wrap items-end gap-2">
                <div className="w-40">
                  <Label htmlFor="mp-code">{tr('备件编码', 'Part code')}</Label>
                  <Input id="mp-code" value={form.part_code} onChange={(e) => setForm({ ...form, part_code: e.target.value })} />
                </div>
                <div className="w-52">
                  <Label htmlFor="mp-name">{tr('名称', 'Name')}</Label>
                  <Input id="mp-name" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} />
                </div>
                <div className="w-24">
                  <Label htmlFor="mp-unit">{tr('单位', 'Unit')}</Label>
                  <Input id="mp-unit" value={form.unit} onChange={(e) => setForm({ ...form, unit: e.target.value })} />
                </div>
                <Button disabled={busy || !form.part_code.trim()} onClick={() => void createPart()}>
                  {tr('新增', 'Create')}
                </Button>
              </div>
            )}
            {err != null && <div role="alert" className="text-[11px] text-red-300">{errorText(err)}</div>}
            {partsError != null ? <StaleBanner error={partsError} /> : null}
            {partsTotal > parts.length && (
              <div className="text-[11px] text-zinc-600">
                {tr(`已加载 ${parts.length} / 共 ${partsTotal} 件`, `${parts.length} of ${partsTotal} parts loaded`)}
              </div>
            )}
            {partsLoading && parts.length === 0 ? null : (
              <MeTable head={[
                tr('编码', 'Code'),
                tr('名称', 'Name'),
                tr('合计/缓存/差异', 'Sum / cached / drift'),
                tr('状态', 'State'),
                tr('操作', 'Actions'),
              ]} stickyActions>
                {parts.map((p) => (
                  <tr key={p.id} className="border-b border-zinc-800/40 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{p.part_code}</td>
                    <td className="max-w-[200px] truncate px-3 py-2 text-[11px] text-zinc-400">{p.name}</td>
                    <td className="whitespace-nowrap px-3 py-2 tabular-nums text-[11px] text-zinc-400">
                      {p.stock} / {p.stock_cached}
                      {p.stock_mismatch !== 0 && (
                        <span className="ml-1 text-amber-300">{p.stock_mismatch > 0 ? `+${p.stock_mismatch}` : p.stock_mismatch}</span>
                      )}
                    </td>
                    <td className="px-3 py-2">
                      <span className="flex flex-wrap items-center gap-1">
                        {!p.enabled && <Chip dense tone="default">{tr('停用', 'Disabled')}</Chip>}
                        {p.discontinued && <Chip dense tone="danger">{tr('停产', 'Discontinued')}</Chip>}
                        {p.enabled && !p.discontinued && <span className="text-[11px] text-zinc-500">{tr('在用', 'Active')}</span>}
                        {/* 停用与停产都**不影响领用**：这里是标签而不是禁用，
                            否则「这件件其实还能用」这个事实会从界面上消失。 */}
                      </span>
                    </td>
                    <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                      <span className="flex items-center gap-1">
                        <Button size="sm" variant="subtle" disabled={!canWrite || busy} onClick={() => void toggleEnabled(p)}>
                          {p.enabled ? tr('停用', 'Disable') : tr('启用', 'Enable')}
                        </Button>
                        {!p.discontinued && (
                          <Button size="sm" variant="subtle" disabled={!canWrite || busy} onClick={() => void discontinue(p)}>
                            {tr('停产', 'Discontinue')}
                          </Button>
                        )}
                        <Button size="sm" variant="subtle" disabled={!canWrite} onClick={() => onAddLevel(p)}>
                          {tr('配水位', 'Add level')}
                        </Button>
                      </span>
                    </td>
                  </tr>
                ))}
              </MeTable>
            )}
          </TabsContent>
          <TabsContent value="locations" className="space-y-2">
            <div className="text-[11px] text-zinc-500">
              {tr('库位层级由类型推导：站级柜/车载柜属中心库，中心库属集团库。',
                'Hierarchy comes from the type: station cabinets belong to a center store, centers to the group store.')}
            </div>
            <MeTable head={[tr('编码', 'Code'), tr('类型', 'Type'), tr('中心', 'Section'), tr('名称', 'Name'), tr('状态', 'State')]}>
              {locations.map((l) => (
                <tr key={l.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{l.location_code}</td>
                  <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-400">{tr(...klt(l.location_type))}</td>
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{l.section_code || '—'}</td>
                  <td className="max-w-[200px] truncate px-3 py-2 text-[11px] text-zinc-400">{l.name || '—'}</td>
                  <td className="px-3 py-2">
                    <Chip dense tone={l.enabled ? 'default' : 'warning'}>{l.enabled ? tr('启用', 'Enabled') : tr('停用', 'Disabled')}</Chip>
                  </td>
                </tr>
              ))}
            </MeTable>
          </TabsContent>
        </Tabs>
      </div>

    </Modal>
  );
}

// ---------------------------------------------------------------------------
// 水位编辑 / 新建
// ---------------------------------------------------------------------------

function LevelModal({
  level,
  part,
  locations,
  busy,
  onClose,
  onSave,
}: {
  level: StockLevelRow | null;
  part?: SparePartView;
  locations?: StockLocationRow[];
  busy: boolean;
  onClose: () => void;
  onSave: (min: number, max: number, kanban: string, locationId?: number) => void;
}) {
  const { tr } = useI18n();
  const [min, setMin] = useState(String(level?.min_qty ?? 0));
  const [max, setMax] = useState(String(level?.max_qty ?? 0));
  const [kanban, setKanban] = useState(level?.kanban_state ?? 'full');
  const [locationId, setLocationId] = useState('');
  const creating = level == null;
  const locationOptions = (locations ?? []).map((l) => ({ value: String(l.id), label: `${l.location_code} · ${tr(...klt(l.location_type))}` }));

  return (
    <Modal open onClose={onClose} title={creating ? tr('配置水位', 'Add a stock level') : tr('设置水位', 'Set stock level')} size="md"
      footer={
        <div className="flex items-center gap-2">
          <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
          <Button disabled={busy || (creating && !locationId)} onClick={() => onSave(Number(min) || 0, Number(max) || 0, kanban, locationId ? Number(locationId) : undefined)}>
            {tr('保存', 'Save')}
          </Button>
        </div>
      }
    >
      <div className="space-y-3 text-xs">
        {creating ? (
          <div>
            <Label htmlFor="lv-location">{tr('库位', 'Cabinet')}</Label>
            <Select id="lv-location" label={tr('库位', 'Cabinet')} value={locationId} onValueChange={setLocationId}
              options={[{ value: '', label: tr('请选择库位', 'Pick a cabinet') }, ...locationOptions]} className="w-full" />
            {part && <div className="mt-1 text-[11px] text-zinc-500">{part.part_code} · {part.name}</div>}
          </div>
        ) : (
          <div className="text-[11px] text-zinc-500">
            {level?.part_code} @ {level?.location_code}
            <span className="ml-2">{tr('数量只能通过领用 / 补货 / 盘点改变，这里改不了',
              'Quantity only changes via issues, replenishment or a stocktake')}</span>
          </div>
        )}
        <div className="grid grid-cols-2 gap-2">
          <div>
            <Label htmlFor="lv-min">{tr('下限（低于它报警）', 'Floor')}</Label>
            <Input id="lv-min" type="number" min={0} value={min} onChange={(e) => setMin(e.target.value)} />
          </div>
          <div>
            <Label htmlFor="lv-max">{tr('上限（满箱量）', 'Ceiling')}</Label>
            <Input id="lv-max" type="number" min={0} value={max} onChange={(e) => setMax(e.target.value)} />
          </div>
        </div>
        <div>
          <Label htmlFor="lv-kanban">{tr('看板状态', 'Kanban state')}</Label>
          <Select id="lv-kanban" label={tr('看板状态', 'Kanban state')} value={kanban} onValueChange={setKanban} className="w-full"
            options={[
              { value: 'full', label: tr('满', 'Full') },
              { value: 'low', label: tr('低', 'Low') },
              { value: 'empty', label: tr('空', 'Empty') },
            ]} />
        </div>
        <div className="text-[11px] text-zinc-500">
          {tr('下限填 0 表示「这个柜子不设下限」，不算低于下限。',
            'A floor of 0 means "no floor configured" — it never counts as below floor.')}
        </div>
      </div>
    </Modal>
  );
}

// ---------------------------------------------------------------------------
// 到货登记
// ---------------------------------------------------------------------------

function ReceiveModal({
  repl,
  busy,
  onClose,
  onSave,
}: {
  repl: ReplenishmentRow;
  busy: boolean;
  onClose: () => void;
  onSave: (qty: number, note: string) => void;
}) {
  const { tr } = useI18n();
  const outstanding = Math.max(0, repl.requested_qty - repl.received_qty);
  const [qty, setQty] = useState(String(outstanding || repl.requested_qty));
  const [note, setNote] = useState('');

  return (
    <Modal open onClose={onClose} title={tr('到货登记', 'Record a receipt')} size="sm"
      footer={
        <div className="flex items-center gap-2">
          <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
          <Button disabled={busy || !(Number(qty) > 0)} onClick={() => onSave(Number(qty), note.trim())}>
            {tr('登记', 'Record')}
          </Button>
        </div>
      }
    >
      <div className="space-y-3 text-xs">
        <div className="text-[11px] text-zinc-400">
          {repl.repl_code} · {repl.part_code} → {repl.to_location_code}
        </div>
        <div className="text-[11px] text-zinc-500">
          {tr(`已到 ${repl.received_qty} / 需求 ${repl.requested_qty}；部分入库时需求保留，到满才关闭`,
            `${repl.received_qty} of ${repl.requested_qty} received; partial receipts keep the demand open`)}
        </div>
        <div>
          <Label htmlFor="rc-qty">{tr('本次到货数量', 'Quantity received')}</Label>
          <Input id="rc-qty" type="number" min={1} value={qty} onChange={(e) => setQty(e.target.value)} />
        </div>
        <div>
          <Label htmlFor="rc-note">{tr('备注', 'Note')}</Label>
          <Input id="rc-note" value={note} onChange={(e) => setNote(e.target.value)} />
        </div>
      </div>
    </Modal>
  );
}
