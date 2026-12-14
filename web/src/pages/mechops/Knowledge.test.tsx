import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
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
