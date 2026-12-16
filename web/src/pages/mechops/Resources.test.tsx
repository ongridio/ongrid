import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { selectOption } from '@/test/select-option';
import MeChopsResources from './Resources';

// 资产台账的「按子类型 / 按隧道」拆分。断言落在渲染出的文案和真实请求参数
// 上，不用 className —— 类名在换主题后会失效，也证明不了运维实际看到什么、
// 后端实际收到什么。
//
// 后端参数名以 server/mechops/handler_resource.go listResources 为准：
// 它读的是 query 里的 `subtype` 与 `site_code`（下划线），不是驼峰。

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';

const TYPES = [
  {
    id: 7, name: 'tunnel_device', display_name_zh: '隧道机电', display_name_en: 'Tunnel Device',
    category: 'field_device', icon_key: 'tunnel', status_source: 'edge_sample', spec_schema_json: '{}',
    subtype_defs_json: '["ventilation","lighting","fire","plc","co_vi","lane_indicator","emergency_phone"]',
    builtin: true, enabled: true, sort_order: 70,
  },
  {
    id: 8, name: 'network_device', display_name_zh: '网络设备', display_name_en: 'Network Device',
    category: 'it_infra', icon_key: 'network', status_source: 'snmp', spec_schema_json: '{}',
    subtype_defs_json: '["switch","router","optical_transceiver","firewall","industrial_ring"]',
    builtin: true, enabled: true, sort_order: 80,
  },
];

// 两个不同路段上的同名隧道：下拉必须能靠前缀区分它们。
const TREE = [
  {
    id: 1, site_code: 'G3', name_zh: 'G3 京台高速', name_en: 'G3 expressway', site_type: 'section',
    section_code: 'G3', dom: 'dom:G3', stake_number: '', enabled: true,
    children: [
      {
        id: 2, site_code: 'G3-YTS', name_zh: '云台山隧道', name_en: 'Yuntai tunnel', site_type: 'tunnel',
        parent_id: 1, section_code: 'G3', dom: 'dom:G3', stake_number: 'K12', enabled: true,
        children: [
          {
            id: 3, site_code: 'G3-YTS-L1', name_zh: '左洞车道', name_en: 'Left bore lane', site_type: 'lane',
            parent_id: 2, section_code: 'G3', dom: 'dom:G3', stake_number: 'K12+100', enabled: true,
          },
        ],
      },
    ],
  },
  {
    id: 4, site_code: 'G25', name_zh: 'G25 长深高速', name_en: 'G25 expressway', site_type: 'section',
    section_code: 'G25', dom: 'dom:G25', stake_number: '', enabled: true,
    children: [
      {
        id: 5, site_code: 'G25-YTS', name_zh: '云台山隧道', name_en: 'Yuntai tunnel', site_type: 'tunnel',
        parent_id: 4, section_code: 'G25', dom: 'dom:G25', stake_number: 'K88', enabled: true,
      },
    ],
  },
];

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_code: string; stake_number: string; status: string; last_seen_at: string | null;
};

function row(
  id: number, code: string, name: string, subtype: string, siteCode: string,
): Row {
  return {
    id,
    resource_code: code,
    name,
    resource_type: 'tunnel_device',
    subtype,
    site_code: siteCode,
    stake_number: '',
    status: 'online',
    last_seen_at: null,
  };
}

const ROWS: Row[] = [
  row(1, 'TD-G3-001', '射流风机 1#', 'ventilation', 'G3-YTS'),
  row(2, 'TD-G3-002', '左洞 1# 灯', 'lighting', 'G3-YTS-L1'),
];

/**
 * handlers wires the three lists the page reads on mount and records every
 * /resources query so a test can assert what the backend actually received.
 */
function handlers(
  calls: URLSearchParams[],
  pick: (params: URLSearchParams) => Row[] = () => ROWS,
) {
  return [
    http.get(TYPES_URL, () => HttpResponse.json({ items: TYPES, total: TYPES.length })),
    http.get(TREE_URL, () => HttpResponse.json({ items: TREE })),
    http.get(RESOURCES_URL, ({ request }) => {
      const params = new URL(request.url).searchParams;
      calls.push(params);
      const items = pick(params);
      return HttpResponse.json({ items, total: items.length });
    }),
    // The detail drawer loads change history when it opens; the timeline tests
    // open it, so give MSW a default empty page instead of an unhandled request.
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
  ];
}

// renderPage mounts the ledger and lets the mount-time fetches settle inside
// act, so the "not wrapped in act(...)" noise does not bury real warnings.
async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

describe('mechops asset ledger tunnel split', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('lists the seven tunnel subtypes once 隧道机电 is picked', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...handlers(calls));

    await renderPage();

    // 未选类型时子类型下拉禁用，并说明原因 —— 不给出跨类型混排的选项。
    const subtypeTrigger = screen.getByRole('combobox', { name: '子类型' });
    expect(subtypeTrigger).toBeDisabled();
    expect(subtypeTrigger).toHaveTextContent('请先选择类型');

    await selectOption(screen.getByRole('combobox', { name: '类型' }), '隧道机电');

    const enabled = screen.getByRole('combobox', { name: '子类型' });
    expect(enabled).not.toBeDisabled();
    await act(async () => { await userEvent.click(enabled); });

    for (const name of ['通风', '照明', '消防', 'PLC', 'CO/VI 检测', '车道指示器', '紧急电话']) {
      expect(await screen.findByRole('option', { name })).toBeInTheDocument();
    }
    // 7 个子类型 + 「全部子类型」，没有混进别的类型的子类型。
    expect(screen.getAllByRole('option')).toHaveLength(8);
    expect(screen.queryByRole('option', { name: '交换机' })).not.toBeInTheDocument();
  });

  it('clears the chosen subtype when the resource type changes', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...handlers(calls));

    await renderPage();

    await selectOption(screen.getByRole('combobox', { name: '类型' }), '隧道机电');
    await selectOption(screen.getByRole('combobox', { name: '子类型' }), '通风');
    await waitFor(() => expect(calls.some((p) => p.get('subtype') === 'ventilation')).toBe(true));

    await selectOption(screen.getByRole('combobox', { name: '类型' }), '网络设备');

    // 选了「网络设备」还留着 ventilation 只会查出 0 条且没人知道为什么。
    expect(screen.getByRole('combobox', { name: '子类型' })).toHaveTextContent('全部子类型');
    await waitFor(() => expect(calls.at(-1)?.get('resource_type')).toBe('network_device'));
    expect(calls.at(-1)?.get('subtype')).toBeNull();
  });

  it('sends subtype and site_code together when both filters are set', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...handlers(calls));

    await renderPage();

    await selectOption(screen.getByRole('combobox', { name: '类型' }), '隧道机电');
    await selectOption(screen.getByRole('combobox', { name: '子类型' }), '通风');
    // R-06: 点位筛选覆盖全部点位层级（不再只有隧道），选项带层级路径以便区分同名点位。
    expect(await screen.findByRole('combobox', { name: '点位' })).toBeInTheDocument();
    await selectOption(screen.getByRole('combobox', { name: '点位' }), 'G3 京台高速 / 云台山隧道 (G3-YTS)');

    await waitFor(() => expect(calls.at(-1)?.get('site_code')).toBe('G3-YTS'));
    const last = calls.at(-1);
    expect(last?.get('resource_type')).toBe('tunnel_device');
    expect(last?.get('subtype')).toBe('ventilation');
  });

  it('renders 筛选无结果 instead of 暂无资产 when the filters hide everything', async () => {
    const calls: URLSearchParams[] = [];
    // 过滤条件一上手就查不到：subtype 存在时返回空页。
    server.use(...handlers(calls, (params) => (params.get('subtype') ? [] : ROWS)));

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    await selectOption(screen.getByRole('combobox', { name: '类型' }), '隧道机电');
    await selectOption(screen.getByRole('combobox', { name: '子类型' }), '消防');

    expect(await screen.findByText('筛选无结果')).toBeInTheDocument();
    expect(screen.getByText('清除筛选条件后重试')).toBeInTheDocument();
    // 不能谎称台账为空 —— 那会把用户推去新增一台其实不存在的「空台账」。
    expect(screen.queryByText('暂无资产')).not.toBeInTheDocument();

    // 清除筛选按钮把新增的两个筛选也一起重置。
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '清除筛选' })); });
    await waitFor(() => expect(calls.at(-1)?.get('subtype')).toBeNull());
    expect(calls.at(-1)?.get('resource_type')).toBeNull();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();
  });

  it('trims the keyword once for the list, the empty state and the export', async () => {
    const calls: URLSearchParams[] = [];
    // 只有 trim 之后的关键字才命中：列表若把「  风机  」原样发出去，这里会
    // 返回空页，页面就会显示「筛选无结果」，而导出（本来就 trim）却有行。
    server.use(...handlers(calls, (params) => {
      const keyword = params.get('q');
      return keyword === null || keyword === '风机' ? ROWS : [];
    }));

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    // r44 / UI-07：搜索框加了 `type="search"`（隐式角色 searchbox），
    // `aria-label` 扩到 8 个字段（新增 厂商 / 点位）。断言对象仍是同一个搜索框。
    const box = screen.getByRole('searchbox', { name: '搜索名称 / 编号 / IP / 序列号 / 型号 / 桩号 / 厂商 / 点位' });
    expect(box).toHaveAttribute('type', 'search');
    await act(async () => { await userEvent.type(box, '  风机  {Enter}'); });

    await waitFor(() => expect(calls.at(-1)?.get('q')).toBe('风机'));
    expect(screen.queryByText('筛选无结果')).not.toBeInTheDocument();
    expect(screen.getByText('射流风机 1#')).toBeInTheDocument();
  });

  it('renders the IP column and uses catalog display names for custom types', async () => {
    const customType = {
      ...TYPES[0],
      id: 9,
      name: 'acc_1216_type',
      display_name_zh: '1216 复验自定义类型',
      display_name_en: '1216 Custom Type',
      subtype_defs_json: '[]',
    };
    const withIp = {
      ...row(3, 'CD-001', '自定义设备', '', 'G3-YTS'),
      resource_type: 'acc_1216_type',
      ip: '10.6.54.253',
      port: 8080,
    };
    const withoutIp = {
      ...row(4, 'CD-002', '无地址设备', '', 'G3-YTS'),
      resource_type: 'tunnel_device',
      ip: '',
    };
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: [...TYPES, customType], total: TYPES.length + 1 })),
      http.get(TREE_URL, () => HttpResponse.json({ items: TREE })),
      http.get(RESOURCES_URL, () => HttpResponse.json({ items: [withIp, withoutIp], total: 2 })),
    );

    await renderPage();

    // 默认列（D-3）：编号 / 名称 / 类型 / 状态 / 生命周期 / IP / 点位 + 操作。
    // IP 列仍然存在，只是不再排在子类型之后；子类型 / 桩号 / 最近采集收进列设置。
    const heads = screen.getAllByRole('columnheader').map((h) => h.textContent);
    expect(heads.indexOf('IP')).toBe(5);
    expect(heads).not.toContain('桩号');
    expect(heads).toContain('生命周期');

    // 有 IP 的行把端口拼在同一格（ip:port）。
    const ipRow = screen.getByText('自定义设备').closest('tr') as HTMLElement;
    expect(within(ipRow).getAllByRole('cell')[5]).toHaveTextContent('10.6.54.253:8080');

    // 类型列优先显示 catalog 的中文名，不再把自定义类型打成机器码。
    expect(screen.getByText('1216 复验自定义类型')).toBeInTheDocument();
    expect(screen.queryByText('acc_1216_type')).not.toBeInTheDocument();

    // 没有 IP 的行在 IP 列显示占位符，留空会让读屏以为是漏渲了一列。
    const emptyRow = screen.getByText('无地址设备').closest('tr') as HTMLElement;
    expect(within(emptyRow).getAllByRole('cell')[5]).toHaveTextContent('—');
  });

  it('shows a refusal in the server\'s own words and offers no retry', async () => {
    // 400 invalid_argument 是确定性拒绝（例如子树超过上限）：重试一万次还是 400，
    // 所以既不能宣传「请稍后重试」，也不该摆一个点了没用的重试按钮。
    const refusal = 'invalid argument: site filter "G3-YTS" matches 25000 sites, '
      + 'above the 20000 limit; narrow it with section, resource_type or subtype';
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: TYPES, total: TYPES.length })),
      http.get(TREE_URL, () => HttpResponse.json({ items: TREE })),
      http.get(RESOURCES_URL, () => HttpResponse.json(
        { error: refusal, code: 'mechops.invalid_argument' },
        { status: 400 },
      )),
    );

    await renderPage();

    // 后端原话必须被看见（旧实现只显示通用文案，用户一个字都读不到）。
    expect(await screen.findByText(refusal)).toBeInTheDocument();
    expect(screen.getByText('请求被拒绝')).toBeInTheDocument();
    expect(screen.queryByText('加载失败')).not.toBeInTheDocument();
    // 错误文案仍然可被读屏读到（失败卡片是空区域里唯一的信息）。
    expect(screen.getByRole('alert')).toHaveTextContent(refusal);
    // 「请稍后重试」是错误建议，重试按钮是死路 —— 两者都不能出现。
    expect(screen.queryByText(/请稍后重试/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });

  it('keeps the retry affordance for a transient failure', async () => {
    // 500 是瞬时失败：这里必须保持「请稍后重试」+ 重试按钮，两类错误不能混掉。
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: TYPES, total: TYPES.length })),
      http.get(TREE_URL, () => HttpResponse.json({ items: TREE })),
      http.get(RESOURCES_URL, () => new HttpResponse('boom', { status: 500 })),
    );

    await renderPage();

    expect(await screen.findByText('加载失败')).toBeInTheDocument();
    expect(screen.getByText(/接口调用失败，请稍后重试/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument();
    expect(screen.queryByText('请求被拒绝')).not.toBeInTheDocument();
  });

  it('puts a refusal on its own line when stale rows are still on screen', async () => {
    // rows>0 时失败走 StaleBanner：行要留着，但服务端原文不能糊在中文提示
    // 后面读成中英夹生，所以单独成块（<code>）并标出「这是后端原话」。
    const refusal = 'invalid argument: site filter "G3-YTS" matches 25000 sites, above the 20000 limit';
    let refuse = false;
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: TYPES, total: TYPES.length })),
      http.get(TREE_URL, () => HttpResponse.json({ items: TREE })),
      http.get(RESOURCES_URL, () => (refuse
        ? HttpResponse.json({ error: refusal, code: 'mechops.invalid_argument' }, { status: 400 })
        : HttpResponse.json({ items: ROWS, total: ROWS.length }))),
    );

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    refuse = true;
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '刷新' })); });

    const body = await screen.findByText(refusal);
    expect(body.tagName).toBe('CODE');
    expect(screen.getByText('刷新失败，以下为上一次成功加载的数据：')).toBeInTheDocument();
    // 旧数据仍在屏幕上，不会被一次失败清空。
    expect(screen.getByText('射流风机 1#')).toBeInTheDocument();
  });

  it('groups the current page by tunnel and counts each group', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...handlers(calls));

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    await selectOption(screen.getByRole('combobox', { name: '分组方式' }), '按隧道');

    // 挂在车道上的设备归到它所属的隧道组，而不是自成一组。
    expect(await screen.findByText(/本页按隧道分组/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '折叠或展开 G3 京台高速 / 云台山隧道' })).toBeInTheDocument();
    expect(screen.getByText('本页 2 台')).toBeInTheDocument();

    // 折叠后组内行消失，标题仍在。
    await act(async () => {
      await userEvent.click(screen.getByRole('button', { name: '折叠或展开 G3 京台高速 / 云台山隧道' }));
    });
    expect(screen.queryByText('射流风机 1#')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '折叠或展开 G3 京台高速 / 云台山隧道' })).toBeInTheDocument();
  });
});

// FR-303: the timeline is the only place an operator can see why a device is
// in its current state. It merges status transitions with ledger audit rows and
// plots one dictionary metric; the two halves must fail independently.
const TIMELINE_URL = '/api/v1/mechops/audit/resource/1';
const METRIC_DEFS_URL = '/api/v1/mechops/metric-defs';
const METRICS_URL = '/api/v1/mechops/status/metrics';

const metricDefs = {
  items: [{
    id: 1, resource_type: 'tunnel_device', metric_name: 'mechops_tunnel_device_fan_status',
    source_field: 'fan_status', value_type: 'gauge', unit: '', direction: 'higher_better', enabled: true,
  }],
  total: 1,
};

const timeline = {
  resource: { ...ROWS[0], reachability: 'unreachable', health: 'degraded', availability: 'down' },
  status_history: [
    {
      id: 9, resource_id: 1, from_status: 'online', to_status: 'offline',
      reachability: 'unreachable', health: 'degraded', availability: 'down',
      reason_code: 'sample_timeout', source: 'edge_sample', observed_at: '2026-12-07T09:10:00Z',
    },
  ],
  audit: [
    {
      id: 5, occurred_at: '2026-12-07T09:20:00Z', user_email: 'ops@example.test',
      action: 'mechops_status_manual', resource_type: 'mechops_resource', resource_id: '1',
      status: 'success', dom: 'dom:G3', trace: '',
    },
  ],
};

const metricSeries = {
  series: [{ labels: { resource_id: '1' }, values: [
    { Ts: '2026-12-07T09:00:00Z', Value: 1 },
    { Ts: '2026-12-07T09:01:00Z', Value: 0 },
    { Ts: '2026-12-07T09:02:00Z', Value: 1 },
  ] }],
};

describe('mechops asset timeline', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('merges status transitions and audit rows and plots the metric trend', async () => {
    const calls: URLSearchParams[] = [];
    server.use(
      ...handlers(calls),
      http.get(TIMELINE_URL, () => HttpResponse.json(timeline)),
      http.get(METRIC_DEFS_URL, () => HttpResponse.json(metricDefs)),
      http.get(METRICS_URL, () => HttpResponse.json(metricSeries)),
    );

    await renderPage();
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '射流风机 1#' })); });

    expect(await screen.findByText(/资源时间线/)).toBeInTheDocument();
    // 状态变迁翻成中文（在线 → 离线），并带上原因码。
    expect(screen.getByText('在线 → 离线')).toBeInTheDocument();
    expect(screen.getByText(/sample_timeout/)).toBeInTheDocument();
    // 台账变更同时出现在同一条时间线上。
    expect(screen.getByText('mechops_status_manual')).toBeInTheDocument();
    expect(screen.getByText(/ops@example\.test/)).toBeInTheDocument();
    // 趋势：目录里的第一个指标自动选中，样本 ≥2 才画线。
    expect(await screen.findByRole('img', { name: '指标趋势' })).toBeInTheDocument();
    expect(screen.getByText('样本 3 点')).toBeInTheDocument();
  });

  it('asks for the selected metric over a six-hour window', async () => {
    const metricCalls: URLSearchParams[] = [];
    server.use(
      ...handlers([]),
      http.get(TIMELINE_URL, () => HttpResponse.json(timeline)),
      http.get(METRIC_DEFS_URL, () => HttpResponse.json(metricDefs)),
      http.get(METRICS_URL, ({ request }) => {
        metricCalls.push(new URL(request.url).searchParams);
        return HttpResponse.json(metricSeries);
      }),
    );

    await renderPage();
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '射流风机 1#' })); });
    await screen.findByRole('img', { name: '指标趋势' });

    const p = metricCalls.at(-1)!;
    expect(p.get('resource_id')).toBe('1');
    expect(p.get('metric_name')).toBe('mechops_tunnel_device_fan_status');
    expect(p.get('step')).toBe('60');
    const span = Date.parse(p.get('to')!) - Date.parse(p.get('from')!);
    expect(span).toBe(6 * 3600 * 1000);
  });

  it('keeps the timeline readable when the metric backend fails', async () => {
    server.use(
      ...handlers([]),
      http.get(TIMELINE_URL, () => HttpResponse.json(timeline)),
      http.get(METRIC_DEFS_URL, () => HttpResponse.json(metricDefs)),
      http.get(METRICS_URL, () => new HttpResponse('boom', { status: 500 })),
    );

    await renderPage();
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '射流风机 1#' })); });

    // 趋势取数失败只降级趋势区，时间线照常可读。
    expect(await screen.findByText(/趋势取数失败/)).toBeInTheDocument();
    expect(screen.getByText('在线 → 离线')).toBeInTheDocument();
  });
});
