import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import {
  addCodeDictVersion, approveCodeRequest, cancelCodeRequest, createCodeRequest, exportCodeQueryCsv,
  getCodeRequest, listCodeDictVersions, listCodeRequests, parseDictEntries, queryCodes, rejectCodeRequest,
  submitCodeRequest, updateCodeRequest, validateProvinceCode,
  type CodeRequestView,
} from './mechops';

// ---------------------------------------------------------------------------
// FR-109 的 API 客户端（T-67）
//
// 每条断言都钉住**请求的路径与方法**（后端路由是 /v1/mechops/code-*，写成别的前端
// 会 404，而 404 在 UI 上会表现为"加载失败"而不是"接口不对"）与**响应解析**。
// 错误码透传单独测一条：前端按 `code` 分支，`ApiError.code` 丢了就等于丢了这个能力。
// ---------------------------------------------------------------------------

const BASE = '/api/v1/mechops';
const REQUEST_VIEW: CodeRequestView = {
  id: 7, request_no: 'CR-20261217-0001', applicant_id: 200, applicant: 's@example.com',
  sys_org: 'dom:G3', dom: 'dom:G3', system_code: 'XT5', equ_code: 'SB010', equ_name: '射流风机',
  equ_position_code: 'ST-T01', qty: 2, purpose: '扩容', status: 'submitted', approver: '',
  submitted_at: '2026-12-16T08:00:00+08:00', reject_reason: '', assigned_codes_json: '[]',
  assigned_resource_ids_json: '[]', created_at: '2026-12-16T07:00:00+08:00',
  updated_at: '2026-12-16T08:00:00+08:00', overdue: true, assigned_codes: [],
  assigned_resource_ids: [], pending_drafts: 2, allowed_next: ['approved', 'rejected', 'cancelled'],
};

beforeEach(() => {
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  URL.createObjectURL = vi.fn(() => 'blob:mock');
  URL.revokeObjectURL = vi.fn();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('FR-109 申请单 API', () => {
  it('lists with the query string and parses {items,total}', async () => {
    let url = '';
    server.use(http.get(`${BASE}/code-requests`, ({ request }) => {
      url = request.url;
      return HttpResponse.json({ items: [REQUEST_VIEW], total: 1 });
    }));
    const page = await listCodeRequests({ status: 'submitted', keyword: 'CR', page: 1, page_size: 20 });
    expect(url).toContain('/api/v1/mechops/code-requests?');
    const q = new URL(url).searchParams;
    expect(q.get('status')).toBe('submitted');
    expect(q.get('keyword')).toBe('CR');
    expect(q.get('page')).toBe('1');
    expect(page.total).toBe(1);
    expect(page.items[0].request_no).toBe('CR-20261217-0001');
    // 派生字段（后端算好的）必须原样落到前端类型上。
    expect(page.items[0].overdue).toBe(true);
    expect(page.items[0].pending_drafts).toBe(2);
    expect(page.items[0].allowed_next).toEqual(['approved', 'rejected', 'cancelled']);
  });

  it('omits empty query values (no status= in the URL)', async () => {
    let url = '';
    server.use(http.get(`${BASE}/code-requests`, ({ request }) => {
      url = request.url;
      return HttpResponse.json({ items: [], total: 0 });
    }));
    await listCodeRequests({ status: '', keyword: '', page: 1 });
    expect(url).not.toContain('status=');
    expect(url).not.toContain('keyword=');
  });

  it('creates with POST and the snake_case body the backend expects', async () => {
    let method = '';
    let body: Record<string, unknown> = {};
    server.use(http.post(`${BASE}/code-requests`, async ({ request }) => {
      method = request.method;
      body = (await request.json()) as Record<string, unknown>;
      return HttpResponse.json({ ...REQUEST_VIEW, status: 'draft', overdue: false, pending_drafts: 0 }, { status: 201 });
    }));
    const created = await createCodeRequest({
      system_code: 'XT5', equ_code: 'SB010', equ_name: '射流风机',
      equ_position_code: 'ST-T01', qty: 2, purpose: '扩容',
    });
    expect(method).toBe('POST');
    expect(body).toEqual({
      system_code: 'XT5', equ_code: 'SB010', equ_name: '射流风机',
      equ_position_code: 'ST-T01', qty: 2, purpose: '扩容',
    });
    expect(created.status).toBe('draft');
  });

  it('reads one request by id', async () => {
    let path = '';
    server.use(http.get(`${BASE}/code-requests/:id`, ({ request }) => {
      path = new URL(request.url).pathname;
      return HttpResponse.json(REQUEST_VIEW);
    }));
    const found = await getCodeRequest(7);
    expect(path).toBe('/api/v1/mechops/code-requests/7');
    expect(found.id).toBe(7);
  });

  it('patches with PATCH (partial body: empty fields are not sent as empty strings)', async () => {
    let method = '';
    let body: Record<string, unknown> = {};
    server.use(http.patch(`${BASE}/code-requests/:id`, async ({ request }) => {
      method = request.method;
      body = (await request.json()) as Record<string, unknown>;
      return HttpResponse.json(REQUEST_VIEW);
    }));
    await updateCodeRequest(7, { qty: 5, purpose: '改用途' });
    expect(method).toBe('PATCH');
    expect(body).toEqual({ qty: 5, purpose: '改用途' });
  });

  it('submits / cancels / approves with POST on the action sub-paths', async () => {
    const hits: string[] = [];
    server.use(
      http.post(`${BASE}/code-requests/:id/submit`, ({ request }) => {
        hits.push(`${request.method} ${new URL(request.url).pathname}`);
        return HttpResponse.json({ ...REQUEST_VIEW, status: 'submitted' });
      }),
      http.post(`${BASE}/code-requests/:id/cancel`, ({ request }) => {
        hits.push(`${request.method} ${new URL(request.url).pathname}`);
        return HttpResponse.json({ ...REQUEST_VIEW, status: 'cancelled' });
      }),
      http.post(`${BASE}/code-requests/:id/approve`, ({ request }) => {
        hits.push(`${request.method} ${new URL(request.url).pathname}`);
        return HttpResponse.json({
          ...REQUEST_VIEW, status: 'approved',
          assigned_codes: ['XT5-SB010-ST-T01-0001'], assigned_resource_ids: [101],
        });
      }),
    );
    await submitCodeRequest(7);
    await cancelCodeRequest(7);
    const approved = await approveCodeRequest(7);
    expect(hits).toEqual([
      'POST /api/v1/mechops/code-requests/7/submit',
      'POST /api/v1/mechops/code-requests/7/cancel',
      'POST /api/v1/mechops/code-requests/7/approve',
    ]);
    expect(approved.assigned_codes).toEqual(['XT5-SB010-ST-T01-0001']);
    expect(approved.assigned_resource_ids).toEqual([101]);
  });

  it('rejects with the reason in the body', async () => {
    let body: Record<string, unknown> = {};
    server.use(http.post(`${BASE}/code-requests/:id/reject`, async ({ request }) => {
      body = (await request.json()) as Record<string, unknown>;
      return HttpResponse.json({ ...REQUEST_VIEW, status: 'rejected', reject_reason: String(body.reason) });
    }));
    const out = await rejectCodeRequest(7, '位置码不对');
    expect(body).toEqual({ reason: '位置码不对' });
    expect(out.status).toBe('rejected');
  });

  it('surfaces the backend business code on ApiError (the UI branches on it)', async () => {
    server.use(http.post(`${BASE}/code-requests/:id/approve`, () => HttpResponse.json({
      code: 'mechops.code_self_approval',
      message: 'mechops.code_self_approval: 申请人不能审批自己的编码申请（四眼原则）',
      error: 'mechops.code_self_approval: 四眼',
      data: { resource_id: 0, request_id: 7 },
    }, { status: 403 })));
    await expect(approveCodeRequest(7)).rejects.toMatchObject({
      name: 'ApiError',
      status: 403,
      code: 'mechops.code_self_approval',
    });
  });

  it('carries the dictionary-missing detail on a 400', async () => {
    server.use(http.post(`${BASE}/code-requests/:id/submit`, () => HttpResponse.json({
      code: 'mechops.code_dict_missing',
      message: 'mechops.code_dict_missing: equ_position_code=ST-XX9 不在可用字典中',
      error: 'mechops.code_dict_missing',
      data: { missing: [{ field: 'equ_position_code', value: 'ST-XX9', candidates: ['ST-T01'] }] },
    }, { status: 400 })));
    await expect(submitCodeRequest(7)).rejects.toMatchObject({ status: 400, code: 'mechops.code_dict_missing' });
  });
});

describe('FR-109 字典与查询 API', () => {
  it('lists dictionary versions and filters by dict_type', async () => {
    let url = '';
    server.use(http.get(`${BASE}/code-dict/versions`, ({ request }) => {
      url = request.url;
      return HttpResponse.json({
        items: [{
          id: 1, dict_type: 'equ_name', version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]',
          effective_at: '2026-12-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '',
          created_at: '2026-12-01T00:00:00+08:00', updated_at: '2026-12-01T00:00:00+08:00',
        }],
        total: 1,
      });
    }));
    const page = await listCodeDictVersions('equ_name');
    expect(new URL(url).searchParams.get('dict_type')).toBe('equ_name');
    expect(parseDictEntries(page.items[0].added_codes_json)).toEqual([{ code: 'SB010', name: '射流风机' }]);
  });

  it('appends a dictionary version with expected_version (optimistic lock)', async () => {
    let body: Record<string, unknown> = {};
    server.use(http.post(`${BASE}/code-dict/versions`, async ({ request }) => {
      body = (await request.json()) as Record<string, unknown>;
      return HttpResponse.json({
        id: 2, dict_type: 'equ_name', version: 'v2', added_codes_json: '[{"code":"SB900","name":"新设备"}]',
        effective_at: '2026-12-17T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '首发',
        created_at: '2026-12-17T00:00:00+08:00', updated_at: '2026-12-17T00:00:00+08:00',
      }, { status: 201 });
    }));
    const created = await addCodeDictVersion({
      dict_type: 'equ_name', added_codes: [{ code: 'SB900', name: '新设备' }],
      remark: '首发', expected_version: 'v1',
    });
    expect(body).toEqual({
      dict_type: 'equ_name', added_codes: [{ code: 'SB900', name: '新设备' }],
      remark: '首发', expected_version: 'v1',
    });
    expect(created.version).toBe('v2');
  });

  it('queries codes and keeps the not-found row semantics', async () => {
    let q = new URLSearchParams();
    server.use(http.get(`${BASE}/code-query`, ({ request }) => {
      q = new URL(request.url).searchParams;
      return HttpResponse.json({
        items: [{
          code: 'NOT-A-CODE', format_ok: false, exists: false, legacy_matched: false,
          name: '—', type_code: '—', dom: '—', lifecycle_state: '', code_state: '',
          site_name: '—', std_status: '',
        }],
        total: 1,
      });
    }));
    const page = await queryCodes({ keyword: 'NOT-A-CODE', include_legacy: 1 });
    expect(q.get('keyword')).toBe('NOT-A-CODE');
    expect(q.get('include_legacy')).toBe('1');
    expect(page.items).toHaveLength(1);
    expect(page.items[0].exists).toBe(false);
    expect(page.items[0].format_ok).toBe(false);
  });

  it('downloads the CSV through the authenticated endpoint (bearer + blob save)', async () => {
    let auth: string | null = null;
    let url = '';
    server.use(http.get(`${BASE}/code-query/export`, ({ request }) => {
      auth = request.headers.get('authorization');
      url = request.url;
      return new HttpResponse('\ufeffcode,exists\nXT5-SB010-ST-T01-0001,true\n', {
        status: 200,
        headers: {
          'Content-Type': 'text/csv; charset=utf-8',
          'Content-Disposition': 'attachment; filename="mechops-code-query.csv"',
        },
      });
    }));
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    await exportCodeQueryCsv({ keyword: 'XT5' });
    expect(auth).toBe('Bearer test-token');
    expect(new URL(url).searchParams.get('keyword')).toBe('XT5');
    expect(clickSpy).toHaveBeenCalledTimes(1);
  });
});

describe('FR-109 前端格式校验与解析', () => {
  it('validates the province code shape (system / equ / position / seq4)', () => {
    expect(validateProvinceCode('XT5-SB010-ST-T01-0001')).toBe(true);
    expect(validateProvinceCode('  XT2-SB031-AZ123456-0007  ')).toBe(true);
    expect(validateProvinceCode('PENDING-CR-20261217-0001-01')).toBe(false);
    expect(validateProvinceCode('CAM-701')).toBe(false);
    expect(validateProvinceCode('XT6-SB010-ST-T01-0001')).toBe(false);
    expect(validateProvinceCode('')).toBe(false);
  });

  it('tolerates dirty dictionary JSON (never throws, degrades to an empty list)', () => {
    expect(parseDictEntries('')).toEqual([]);
    expect(parseDictEntries('not json')).toEqual([]);
    expect(parseDictEntries('{}')).toEqual([]);
    expect(parseDictEntries('[{"code":"SB010","name":"射流风机"}]')).toEqual([{ code: 'SB010', name: '射流风机' }]);
  });
});
