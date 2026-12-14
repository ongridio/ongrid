import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import MeChopsKnowledge from './Knowledge';

// T-45 / FR-602 的知识库最小页：四条断言，钉的是**验收项**而不是样式。
//
//  ① 检索能把答案段落渲染出来（验收：能查）
//  ② 引用可点击 —— 点它就调 `POST .../hits`（§6.5：hit_count 只在点开时累加，
//     读路径不写库），并落到带 `?code=` 的详情 URL（验收：引用可点击）
//  ③ 拒答：`refused=true` 时显示提示、**不渲染任何答案段落**（验收：无证据拒答）
//  ④ 降级：`retrieval_mode=keyword` + `degraded=qdrant_unavailable` 必须显式
//     标出来，而且"没配密钥"与"向量库挂了"的文案要分开（两个不同的运维动作）

const SEARCH_URL = '/api/v1/mechops/knowledge/search';
const HITS_URL = '/api/v1/mechops/knowledge/entries/KB-202612-0007/hits';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

const okResult = {
  retrieval_mode: 'vector',
  degraded: '',
  min_score: 0.62,
  refusal: { refused: false, reason: '', message: '' },
  answer: {
    mode: 'extractive',
    sections: [{ entry_code: 'KB-202612-0007', anchor: 'symptom', heading: '典型症状', text: '车辆通过后栏杆不落下' }],
  },
  citations: [
    {
      entry_code: 'KB-202612-0007',
      title: '收费车道栏杆机不落杆',
      version: 3,
      anchor: 'symptom',
      heading: '典型症状',
      snippet: '车辆通过后栏杆不落下',
      url: '/mechops/knowledge?code=KB-202612-0007#symptom',
      weak: false,
    },
  ],
  took_ms: 41,
  total: 1,
};

beforeEach(() => {
  localStorage.clear();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  server.use(
    http.get('/api/v1/chat/sessions', () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
    http.get(PERMISSIONS_URL, () =>
      HttpResponse.json({
        doms: ['dom:G3'],
        objs: ['mechops:knowledge:list'],
        menu: [],
        role: 'mechops_viewer',
        roles: {},
        mixed_roles: false,
      }),
    ),
  );
});

function renderPage() {
  return render(
    <MemoryRouter>
      <MeChopsKnowledge />
    </MemoryRouter>,
  );
}

describe('机电运维知识库最小页', () => {
  it('检索后渲染答案段落与引用', async () => {
    server.use(http.get(SEARCH_URL, () => HttpResponse.json(okResult)));
    renderPage();

    const box = screen.getByLabelText('检索词');
    await userEvent.type(box, '栏杆机 不落杆');
    await userEvent.click(screen.getByRole('button', { name: /检索/ }));

    // 段落与引用摘要同文（引用就是那一段的节选），所以用 AllBy。
    await waitFor(() => expect(screen.getAllByText('车辆通过后栏杆不落下').length).toBeGreaterThan(0));
    expect(screen.getByText('收费车道栏杆机不落杆')).toBeInTheDocument();
    expect(screen.getByText('典型症状')).toBeInTheDocument();
    // 未降级时不出现降级角标。
    expect(screen.queryByText(/关键词检索（/)).not.toBeInTheDocument();
  });

  it('点引用会累加 hit_count 并落到带 code 的详情', async () => {
    let hitCalls = 0;
    server.use(
      http.get(SEARCH_URL, () => HttpResponse.json(okResult)),
      http.post(HITS_URL, () => {
        hitCalls += 1;
        return HttpResponse.json({ hit_count: 1 });
      }),
      http.get('/api/v1/mechops/knowledge/entries/KB-202612-0007', () =>
        HttpResponse.json({
          entry_code: 'KB-202612-0007',
          title: '收费车道栏杆机不落杆',
          fault_code: '',
          fault_family: '',
          resource_type: '',
          symptom: '车辆通过后栏杆不落下',
          cause: '栏杆机限位开关失效',
          actions: ['断电复位栏杆机', '更换限位开关'],
          conditions: ['适用于直流栏杆机'],
          tags: [],
          status: 'published',
          version: 3,
          self_reviewed: false,
          reviewed_by_name: '李管理员',
          reviewed_at: null,
          published_at: null,
          archive_reason: '',
          hit_count: 0,
          updated_at: '2026-12-01T00:00:00Z',
          anchors: ['symptom', 'cause', 'actions', 'conditions'],
          index: { state: 'indexed', attempts: 0, error: '', indexed_at: null },
        }),
      ),
    );
    renderPage();

    await userEvent.type(screen.getByLabelText('检索词'), '栏杆机');
    await userEvent.click(screen.getByRole('button', { name: /检索/ }));
    await waitFor(() => expect(screen.getByText('收费车道栏杆机不落杆')).toBeInTheDocument());

    await userEvent.click(screen.getByText('收费车道栏杆机不落杆'));
    await waitFor(() => expect(hitCalls).toBe(1));
    // 详情面板出现（引用可点击的第二半：点了真的能看到那一条）。
    await waitFor(() => expect(screen.getByText('条目详情')).toBeInTheDocument());
    expect(screen.getByText('栏杆机限位开关失效')).toBeInTheDocument();
  });

  it('拒答时不渲染任何答案段落', async () => {
    server.use(
      http.get(SEARCH_URL, () =>
        HttpResponse.json({
          ...okResult,
          retrieval_mode: 'keyword',
          degraded: 'embedder_unconfigured',
          refusal: {
            refused: true,
            reason: 'no_evidence',
            message: '知识库中没有与该故障匹配的已发布条目，本次不作答。',
          },
          answer: null,
          citations: [],
          total: 0,
        }),
      ),
    );
    renderPage();

    await userEvent.type(screen.getByLabelText('检索词'), '核电站泄漏');
    await userEvent.click(screen.getByRole('button', { name: /检索/ }));

    await waitFor(() => expect(screen.getByText('本次不作答')).toBeInTheDocument());
    // 拒答必须给下一步（message 原样展示）。
    expect(screen.getByText(/没有与该故障匹配的已发布条目/)).toBeInTheDocument();
    expect(screen.queryByText('车辆通过后栏杆不落下')).not.toBeInTheDocument();
  });

  it('降级时显式标出档位，并区分「没配密钥」与「向量库挂了」', async () => {
    server.use(
      http.get(SEARCH_URL, () =>
        HttpResponse.json({ ...okResult, retrieval_mode: 'keyword', degraded: 'qdrant_unavailable' }),
      ),
    );
    renderPage();

    await userEvent.type(screen.getByLabelText('检索词'), '栏杆机');
    await userEvent.click(screen.getByRole('button', { name: /检索/ }));

    await waitFor(() => expect(screen.getByText('关键词检索（向量库不可用）')).toBeInTheDocument());
    // 档位角标永远显示（验收：降级要标 retrieval_mode）。
    expect(screen.getByText('关键词检索')).toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// T-54：知识页的完整形态（条目 CRUD + 审核发布 + 候选队列）
//
// 上面四条是 T-45 的验收，一个字都没改；这一组守的是 T-54 新增的三件事：
//
//  ① 条目列表按 `knowledge:write` 给按钮（草稿有「审核」，已发布只有「归档」）
//  ② **审核意见至少 5 字**（裁决 R-2 的自审留痕）。前端拿不到调用者 id，所以
//     approve 与 reject 都要求 ≥5 字 —— 提交前的门槛比后端更严，永远不会让一次
//     本该成功的审核被 400 打回。
//  ③ 候选队列：**已采纳的候选取不到动作**（一单一知识是索引级不变量，采纳按钮
//     应该是禁用的，而不是点一下再看 409）。
// ---------------------------------------------------------------------------

const ENTRIES_URL = '/api/v1/mechops/knowledge/entries';
const CANDIDATES_URL = '/api/v1/mechops/knowledge/candidates';
const PUBLISH_URL = '/api/v1/mechops/knowledge/entries/KB-202612-0007/publish';

const draftEntry = {
  entry_code: 'KB-202612-0007',
  title: '收费车道栏杆机不落杆',
  fault_code: 'E-LANE-BARRIER',
  fault_family: 'unreachable',
  resource_type: 'lane_barrier',
  symptom: '车辆通过后栏杆不落下',
  cause: '栏杆机限位开关失效',
  actions: ['断电复位栏杆机', '更换限位开关'],
  conditions: ['适用于直流栏杆机'],
  tags: ['栏杆机'],
  status: 'draft',
  version: 1,
  self_reviewed: false,
  created_by: 1,
  created_by_name: '李管理员',
  reviewed_by: null,
  reviewed_by_name: '',
  reviewed_at: null,
  published_at: null,
  archived_at: null,
  archive_reason: '',
  source_order_id: null,
  hit_count: 0,
  adopt_count: 0,
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
  anchors: ['symptom', 'cause', 'actions', 'conditions'],
  index: { state: 'pending', attempts: 0, error: '', indexed_at: null },
};

function permissionWithWrite() {
  return {
    doms: ['dom:G3'],
    objs: ['mechops:knowledge:list', 'mechops:knowledge:write'],
    menu: [
      { key: 'knowledge', path: '/mechops/knowledge', obj_act: 'mechops:knowledge:list', can_read: true, can_write: true },
    ],
    role: 'mechops_admin',
    roles: {},
    mixed_roles: false,
  };
}

describe('机电运维知识页（T-54 条目 / 审核 / 候选）', () => {
  it('条目列表按状态给动作：草稿有「审核」，已发布只有「归档」', async () => {
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionWithWrite())),
      http.get(ENTRIES_URL, () =>
        HttpResponse.json({
          items: [
            draftEntry,
            {
              ...draftEntry, entry_code: 'KB-202612-0008', title: '费显不亮',
              status: 'published', version: 2, published_at: '2026-12-02T00:00:00Z',
              index: { state: 'indexed', attempts: 1, error: '', indexed_at: null },
            },
          ],
          total: 2,
        }),
      ),
    );
    renderPage();

    await userEvent.click(screen.getByRole('tab', { name: /条目/ }));

    await waitFor(() => expect(screen.getByText('KB-202612-0007')).toBeInTheDocument());
    expect(screen.getByText('草稿')).toBeInTheDocument();
    expect(screen.getByText('已发布')).toBeInTheDocument();
    // 草稿有「审核」，已发布只有「归档 / 重建索引」—— 已发布的条目不提供删除
    // （删除会绕过归档留痕，后端也是 409 + 给 archive 动作）。
    expect(screen.getAllByRole('button', { name: '审核' })).toHaveLength(1);
    expect(screen.getAllByRole('button', { name: '归档' })).toHaveLength(1);
    expect(screen.getAllByRole('button', { name: '重建索引' })).toHaveLength(1);
  });

  it('审核意见少于 5 字时不发请求，够了才发布（自审留痕，裁决 R-2）', async () => {
    let body: Record<string, unknown> | null = null;
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionWithWrite())),
      http.get(ENTRIES_URL, () => HttpResponse.json({ items: [draftEntry], total: 1 })),
      http.post(PUBLISH_URL, async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json({
          ...draftEntry, status: 'published', version: 2, self_reviewed: true, reviewed_by_name: '李管理员',
        });
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: /条目/ }));
    await user.click(await screen.findByRole('button', { name: '审核' }));

    // 意见太短：按钮不吞请求，而是把"为什么不行"说出来。
    await user.type(await screen.findByLabelText(/审核意见/), '可以');
    await user.click(screen.getByRole('button', { name: '通过并发布' }));
    expect(await screen.findByText(/审核意见至少 5 字（现在 2 字）/)).toBeInTheDocument();
    expect(body).toBeNull();

    await user.type(screen.getByLabelText(/审核意见/), '现场已验证，处置步骤可复现');
    await user.click(screen.getByRole('button', { name: '通过并发布' }));

    await waitFor(() => expect(body).not.toBeNull());
    expect(body).toEqual({ decision: 'approve', note: '可以现场已验证，处置步骤可复现' });
    expect(await screen.findByText(/已发布 KB-202612-0007 v2（自审，已留痕）/)).toBeInTheDocument();
  });

  it('候选队列：两种字段拼写都认（后端补上 json tag 也不会变成空组）', async () => {
    /*
      后端 `CandidateGroup` / `CandidateItem`（ports.go:3345/3366）**今天没有
      json tag**，线上是 `OrderID` / `Candidates` 这一套。但"没有 tag"会被顺手
      补上：只读 PascalCase 的 normalizer 那天会把每个字段读成 undefined，队列
      变成 N 组 `{order_id: 0, candidates: []}` —— 页面看着正常，工单号全空。
      这条用例喂的就是**snake_case 的那一份**，钉住"两种拼写都吃"。
    */
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionWithWrite())),
      http.get(CANDIDATES_URL, () =>
        HttpResponse.json({
          items: [
            {
              order_id: 8899, order_no: 'WO-202612-8899', order_title: '车道指示器不亮',
              reviewed_at: '2026-12-05T00:00:00Z',
              candidates: [
                { index: 1, title: '指示器电源板失效', body: '量 24V 无输出则换板', tags: ['指示器'], submitted_by: 7, submitted_at: '2026-12-05T00:00:00Z' },
              ],
              promoted_entry_code: 'KB-202612-8899', promoted_entry_title: '指示器电源板失效',
              blocked_reason: '',
            },
          ],
          total: 1,
        }),
      ),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: /候选队列/ }));

    // 三处各自的来源不同：组头（OrderNo/OrderTitle）、候选（Title/Body）、已采纳标记。
    expect(await screen.findByText('WO-202612-8899')).toBeInTheDocument();
    expect(screen.getByText('车道指示器不亮')).toBeInTheDocument();
    expect(screen.getByText('指示器电源板失效')).toBeInTheDocument();
    expect(screen.getByText('量 24V 无输出则换板')).toBeInTheDocument();
    expect(screen.getByText(/这张单已经产出过条目 KB-202612-8899/)).toBeInTheDocument();
    // 不是"一组空组"：候选确实渲染出来了，采纳按钮因已采纳而禁用。
    expect(screen.getAllByRole('button', { name: /采纳为条目/ })).toHaveLength(1);
    expect(screen.getAllByRole('button', { name: /采纳为条目/ })[0]).toBeDisabled();
  });

  it('候选队列：已采纳的行不给采纳动作，未采纳的能带着来源工单建条目', async () => {
    let created: Record<string, unknown> | null = null;
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionWithWrite())),
      http.get(CANDIDATES_URL, () =>
        HttpResponse.json({
          items: [
            {
              // 后端没有 json tag，字段名是 PascalCase；前端归一化后按 snake_case 用。
              OrderID: 8801, OrderNo: 'WO-202612-8801', OrderTitle: '入口栏杆不落杆',
              ReviewedAt: '2026-12-03T00:00:00Z',
              Candidates: [
                { Index: 0, Title: '栏杆机限位开关失效处置', Body: '先断电复位，再换限位开关', Tags: ['栏杆机'], SubmittedBy: 12, SubmittedAt: '2026-12-03T00:00:00Z' },
              ],
              PromotedEntryCode: 'KB-202612-0009', PromotedEntryTitle: '栏杆机限位开关失效处置', BlockedReason: '',
            },
            {
              OrderID: 8802, OrderNo: 'WO-202612-8802', OrderTitle: '费显不亮',
              ReviewedAt: '2026-12-04T00:00:00Z',
              Candidates: [
                { Index: 0, Title: '费显电源模块失效', Body: '更换电源模块', Tags: ['费显'], SubmittedBy: 12, SubmittedAt: '2026-12-04T00:00:00Z' },
              ],
              PromotedEntryCode: '', PromotedEntryTitle: '', BlockedReason: '',
            },
          ],
          total: 2,
        }),
      ),
      http.post(ENTRIES_URL, async ({ request }) => {
        created = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json({ ...draftEntry, entry_code: 'KB-202612-0010', title: '费显电源模块失效' }, { status: 201 });
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: /候选队列/ }));

    await waitFor(() => expect(screen.getByText('WO-202612-8801')).toBeInTheDocument());
    // 已采纳的那一行：只有一个"采纳为条目"按钮（禁用），并且在行里写明已产出条目。
    const adoptButtons = screen.getAllByRole('button', { name: /采纳为条目/ });
    expect(adoptButtons).toHaveLength(2);
    expect(adoptButtons[0]).toBeDisabled();
    expect(screen.getByText(/这张单已经产出过条目 KB-202612-0009/)).toBeInTheDocument();

    await user.click(adoptButtons[1]);
    // 采纳 = 带着来源工单建条目（candidate_index 让后端比对 title 防串行）。
    await waitFor(() => expect(screen.getByLabelText(/标题/)).toHaveValue('费显电源模块失效'));
    await user.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(created).not.toBeNull());
    expect(created).toMatchObject({
      title: '费显电源模块失效',
      source: { order_id: 8802, candidate_index: 0 },
    });
    expect(await screen.findByText(/已创建 KB-202612-0010（草稿）/)).toBeInTheDocument();
  });

  it('新建条目：标题为空时不发请求并把原因说出来', async () => {
    let posted = 0;
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionWithWrite())),
      http.get(ENTRIES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(ENTRIES_URL, () => {
        posted += 1;
        return HttpResponse.json(draftEntry, { status: 201 });
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: /新建条目/ }));
    await user.click(await screen.findByRole('button', { name: '保存' }));

    expect(await screen.findByText('标题必填')).toBeInTheDocument();
    expect(posted).toBe(0);
  });
});

// ---------------------------------------------------------------------------
// O-2：引用落点**不能靠固定延时**
//
// 旧实现在点引用的那一刻 `setTimeout(…, 120)` 去找 `getElementById(anchor)`。
// 真实网络里条目请求常常 >120ms，那时段落还没渲染 —— 引用能打开详情，但滚不到
// 那一段。jsdom 里 MSW 是瞬时的，所以 T-45 的四条用例一个都看不见这个坑：
// 「引用可点击」这条验收**只成立了一半**。
//
// 这条用例的构造就是为了让旧实现在这里变红：
//   · entry 响应被一道**可控闸门**挡住（先不 resolve），因此"滚没滚"与
//     "谁比 120ms 快"无关 —— 旧实现在那 120ms 里找到的只有 null；
//   · 先断言"数据没到时不滚"（旧实现这段时间里确实不滚，所以这一半它也能过）；
//   · 再放行 entry，断言**滚的是 citation 说的那一段**，而且那一段被标出来。
//     旧实现此刻没有任何待办的回调，于是在这一条上超时变红。
// ---------------------------------------------------------------------------

describe('机电运维知识页 —— 引用落点（O-2）', () => {
  it('条目延迟到达时仍然落到引用那一段，且只有那一段被标出来', async () => {
    // 闸门用显式类型的对象持有：`let release = null` 会被 TS 的控制流分析收成
    // `null`（闭包里的赋值它看不见），于是 `release?.()` 报"never 不可调用"。
    const gate: { release: (() => void) | null } = { release: null };
    const scrolled: string[] = [];
    const scrollSpy = vi.fn(function (this: Element) {
      scrolled.push(this.id);
    });
    // jsdom 没有实现 scrollIntoView（T-45 的注释记着这件事），这里装一个探针；
    // 结束时按原样还原，免得把痕迹留给同文件后面的用例。
    const hadOwn = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollIntoView');
    Object.defineProperty(Element.prototype, 'scrollIntoView', {
      value: scrollSpy,
      configurable: true,
      writable: true,
    });

    try {
      server.use(
        http.get(SEARCH_URL, () => HttpResponse.json(okResult)),
        http.post(HITS_URL, () => HttpResponse.json({ hit_count: 1 })),
        http.get(`${ENTRIES_URL}/KB-202612-0007`, async () => {
          await new Promise<void>((resolve) => {
            gate.release = resolve;
          });
          return HttpResponse.json({
            ...draftEntry,
            symptom: '车辆通过后栏杆不落下',
            cause: '栏杆机限位开关失效',
            status: 'published',
          });
        }),
      );
      renderPage();

      const user = userEvent.setup();
      await user.type(screen.getByLabelText('检索词'), '栏杆机');
      await user.click(screen.getByRole('button', { name: /检索/ }));
      await waitFor(() => expect(screen.getByText('收费车道栏杆机不落杆')).toBeInTheDocument());

      await user.click(screen.getByText('收费车道栏杆机不落杆'));

      // ① 条目还在路上：不许滚（旧实现的 120ms 定时器就在这段时间里烧掉）。
      await new Promise((resolve) => setTimeout(resolve, 300));
      expect(screen.queryByText('栏杆机限位开关失效')).not.toBeInTheDocument();
      expect(scrolled).toEqual([]);

      // ② 放行条目：详情渲染出来之后才滚，且滚的是 citation 说的那一段（#symptom）。
      gate.release?.();
      await waitFor(() => expect(scrolled).toEqual(['symptom']));
      // "滚到哪一段"要看得见：只有落点那一段带标记。
      expect(document.getElementById('symptom')).toHaveAttribute('data-anchor-hit', 'true');
      expect(document.getElementById('cause')).not.toHaveAttribute('data-anchor-hit');
      // 详情确实打开了（"引用可点击"的另一半）。
      expect(screen.getByText('栏杆机限位开关失效')).toBeInTheDocument();
    } finally {
      if (hadOwn) Object.defineProperty(Element.prototype, 'scrollIntoView', hadOwn);
      else delete (Element.prototype as unknown as { scrollIntoView?: unknown }).scrollIntoView;
    }
  });

  it('只开详情不点引用（"查看"）时不滚 —— 落点只在引用路径上', async () => {
    const scrolled: string[] = [];
    const hadOwn = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollIntoView');
    Object.defineProperty(Element.prototype, 'scrollIntoView', {
      value: vi.fn(function (this: Element) {
        scrolled.push(this.id);
      }),
      configurable: true,
      writable: true,
    });

    try {
      server.use(
        http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionWithWrite())),
        http.get(ENTRIES_URL, () =>
          HttpResponse.json({ items: [{ ...draftEntry, status: 'published' }], total: 1 }),
        ),
        http.get(`${ENTRIES_URL}/KB-202612-0007`, () =>
          HttpResponse.json({ ...draftEntry, status: 'published', cause: '栏杆机限位开关失效' }),
        ),
      );
      renderPage();

      const user = userEvent.setup();
      await user.click(screen.getByRole('tab', { name: /条目/ }));
      await user.click(await screen.findByRole('button', { name: '查看' }));

      expect(await screen.findByText('栏杆机限位开关失效')).toBeInTheDocument();
      // 等一个 tick 再断言：万一有人把滚动塞回"详情一开就滚"，这里会抓到。
      await new Promise((resolve) => setTimeout(resolve, 50));
      expect(scrolled).toEqual([]);
    } finally {
      if (hadOwn) Object.defineProperty(Element.prototype, 'scrollIntoView', hadOwn);
      else delete (Element.prototype as unknown as { scrollIntoView?: unknown }).scrollIntoView;
    }
  });
});
