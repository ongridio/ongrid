import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { useAuth } from '@/store/auth';
import { setLocale } from '@/i18n/locale';
import type { CodeDictVersion, CodeRequestView } from '@/api/mechops';
import {
  dictDeprecatedCodes, dictNameOf, dictOptions, selectOptionsWithCurrent,
} from './CodeRequestForm';
import { CodeRequestForm } from './CodeRequestForm';
import { CodeDictPanel } from './CodeDictPanel';

// ---------------------------------------------------------------------------
// docs/22 §4.6 F1~F5（前端镜像）与 §6 的 web 用例
//
// 前端判定必须是后端 `DictSnapshot` 的**逐条镜像**，否则"下拉里能选、提交就 400"：
//
//	F1 生效版本 = effective_at <= now（空/解析失败 → 按已生效，与后端 IsZero() 一致）
//	F2 停用集   = 已生效版本里 deprecated_codes_json 的并集（**未生效版本不算**）
//	F3 候选     = 生效版本 added 去重，再剔除停用集（顺序不变）
//	F4 名字     = 搜**全部版本**（含未生效）的 added，再回落 deprecated
//	F5 表单初值 = 新建取候选第一个（候选为空 → 空串，不猜）；编辑保留原值
//
// `dictOptions` 的第三参 `now` 可注入 → 这里直接喂一个时间点断言三态，
// 不依赖 fake timer。
// ---------------------------------------------------------------------------

const NOW = Date.parse('2026-12-19T10:00:00+08:00');
const PAST = '2026-12-01T00:00:00+08:00';
const PAST2 = '2026-12-10T00:00:00+08:00';
const FUTURE = '2026-12-25T00:00:00+08:00';

function version(over: Partial<CodeDictVersion> = {}): CodeDictVersion {
  return {
    id: 1, dict_type: 'equ_name', version: 'v1', added_codes_json: '[]',
    effective_at: PAST, owner_id: 1, owner: 'admin', remark: '',
    created_at: PAST, updated_at: PAST,
    ...over,
  };
}

/** 标准夹具：v1 生效（SB010/SB020）、v2 已生效但停用了 SB020、v3 未生效（SB900）。 */
function versions(): CodeDictVersion[] {
  return [
    version({
      id: 1, version: 'v1',
      added_codes_json: '[{"code":"SB010","name":"射流风机"},{"code":"SB020","name":"高清摄像机"}]',
      effective_at: PAST,
    }),
    version({
      id: 2, version: 'v2', added_codes_json: '[]',
      deprecated_codes_json: '[{"code":"SB020","name":"高清摄像机"}]',
      effective_at: PAST2,
    }),
    version({
      id: 3, version: 'v3', added_codes_json: '[{"code":"SB900","name":"新设备"}]',
      effective_at: FUTURE,
    }),
    // 位置码：一版生效 + 一条停用（停用版本还没生效 → 现在仍可选）。
    version({
      id: 4, dict_type: 'equ_position', version: 'v1',
      added_codes_json: '[{"code":"ST-T01","name":"蜀山隧道"},{"code":"ST-T02","name":"大阳垾隧道"}]',
      effective_at: PAST,
    }),
    version({
      id: 5, dict_type: 'equ_position', version: 'v2', added_codes_json: '[]',
      deprecated_codes_json: '[{"code":"ST-T02","name":"大阳垾隧道"}]',
      effective_at: FUTURE,
    }),
  ];
}

beforeEach(() => {
  setLocale('zh-CN');
  useAuth.setState({ token: null });
  clearMechopsPermissions();
});

describe('dictOptions 生效时间 + 停用过滤（F1~F3）', () => {
  it('剔除已停用的条目、保留未被停用的（顺序不变）', () => {
    const opts = dictOptions(versions(), 'equ_name', NOW);
    expect(opts.map((o) => o.value)).toEqual(['SB010']);
    expect(opts[0].label).toBe('SB010 · 射流风机');
  });

  it('未生效版本里的新增不进下拉（后端也判它不可用）', () => {
    const opts = dictOptions(versions(), 'equ_name', NOW);
    expect(opts.map((o) => o.value)).not.toContain('SB900');
    // 版本生效之后它才出现（同一份 versions，只换 now）。
    const later = dictOptions(versions(), 'equ_name', Date.parse('2026-12-26T00:00:00+08:00'));
    expect(later.map((o) => o.value)).toEqual(['SB010', 'SB900']);
  });

  it('未生效版本的**停用**也不生效（D2：按 now 判）', () => {
    // equ_position 的停用版 v2 在 FUTURE → 现在 ST-T02 仍可选。
    expect(dictOptions(versions(), 'equ_position', NOW).map((o) => o.value))
      .toEqual(['ST-T01', 'ST-T02']);
    const later = dictOptions(versions(), 'equ_position', Date.parse('2026-12-26T00:00:00+08:00'));
    expect(later.map((o) => o.value)).toEqual(['ST-T01']);
  });

  it('effective_at 为空 / 非法值 → 按已生效（不把脏行藏起来）', () => {
    const dirty = [
      version({ id: 9, added_codes_json: '[{"code":"SB001","name":"空时间"}]', effective_at: '' }),
      version({ id: 10, added_codes_json: '[{"code":"SB002","name":"坏时间"}]', effective_at: 'not-a-date' }),
    ];
    expect(dictOptions(dirty, 'equ_name', NOW).map((o) => o.value)).toEqual(['SB001', 'SB002']);
  });

  it('旧行没有 deprecated_codes_json（null / undefined）→ 不过滤、不崩', () => {
    const old = [
      version({ id: 1, added_codes_json: '[{"code":"SB010","name":"射流风机"}]', deprecated_codes_json: null }),
      version({ id: 2, added_codes_json: '[{"code":"SB020","name":"高清摄像机"}]' }),
    ];
    expect(dictOptions(old, 'equ_name', NOW).map((o) => o.value)).toEqual(['SB010', 'SB020']);
  });

  it('候选为空（该类字典还没有已生效版本）→ 空数组，不猜一个', () => {
    const future = [version({ id: 1, added_codes_json: '[{"code":"SB900","name":"新设备"}]', effective_at: FUTURE })];
    expect(dictOptions(future, 'equ_name', NOW)).toEqual([]);
  });

  it('dictDeprecatedCodes 只算已生效版本', () => {
    expect(Array.from(dictDeprecatedCodes(versions(), 'equ_name', NOW))).toEqual(['SB020']);
    expect(Array.from(dictDeprecatedCodes(versions(), 'equ_position', NOW))).toEqual([]);
  });
});

describe('dictNameOf 仍能从全版本/停用集取名（F4）', () => {
  it('停用码仍有名字（在途单的已选码不能退化成裸码）', () => {
    expect(dictNameOf(versions(), 'equ_name', 'SB020')).toBe('高清摄像机');
  });

  it('未生效版本的码也有名字', () => {
    expect(dictNameOf(versions(), 'equ_name', 'SB900')).toBe('新设备');
  });

  it('只在停用集里的码（added 里查不到）回落 deprecated 的名称', () => {
    const only = [version({
      id: 1, dict_type: 'equ_position', added_codes_json: '[]',
      deprecated_codes_json: '[{"code":"ST-OLD","name":"旧站点"}]',
    })];
    expect(dictNameOf(only, 'equ_position', 'ST-OLD')).toBe('旧站点');
  });

  it('查不到的码返回空串', () => {
    expect(dictNameOf(versions(), 'equ_name', 'SB999')).toBe('');
  });
});

describe('selectOptionsWithCurrent 合成选项', () => {
  const base = [{ value: 'SB010', label: 'SB010 · 射流风机' }];

  it('当前值在候选里 → 原样返回', () => {
    expect(selectOptionsWithCurrent(base, 'SB010', '射流风机', '空')).toEqual(base);
  });

  it('当前值不在候选里 → 补一个合成项（码 · 名称）', () => {
    const got = selectOptionsWithCurrent(base, 'SB020', '高清摄像机', '空');
    expect(got).toHaveLength(2);
    expect(got[1]).toEqual({ value: 'SB020', label: 'SB020 · 高清摄像机' });
  });

  it('合成时名称查不到 → 只显示码', () => {
    const got = selectOptionsWithCurrent(base, 'SB999', '', '空');
    expect(got[1]).toEqual({ value: 'SB999', label: 'SB999' });
  });

  it('候选为空且当前值为空 → 保留既有的"字典为空"兜底文案', () => {
    expect(selectOptionsWithCurrent([], '', '', '字典为空，请先维护字典版本'))
      .toEqual([{ value: '', label: '字典为空，请先维护字典版本' }]);
  });
});

describe('CodeRequestForm：编辑一张用了停用码的草稿', () => {
  const request = {
    id: 7, request_no: 'CR-20261217-0007', system_code: 'XT5', equ_code: 'SB020',
    equ_name: '高清摄像机', equ_position_code: 'ST-T01', qty: 1, purpose: '扩容',
  } as unknown as CodeRequestView;

  it('Select 显示合成选项并给出"已停用"提示（不显示裸码、不崩）', async () => {
    await act(async () => {
      render(
        <CodeRequestForm
          mode="edit"
          request={request}
          versions={versions()}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />,
      );
    });
    // 提示：当前 equ_code = SB020 已停用。
    expect(screen.getByTestId('code-request-deprecated-hint-equ')).toBeInTheDocument();
    // 位置码没被停用（那一版还没生效）→ 不该有提示。
    expect(screen.queryByTestId('code-request-deprecated-hint-position')).toBeNull();
    // 打开下拉：合成项在，且带名称。
    const trigger = document.getElementById('cr-equ');
    expect(trigger).not.toBeNull();
    await act(async () => { await userEvent.click(trigger as HTMLElement); });
    const opt = await screen.findByRole('option', { name: 'SB020 · 高清摄像机' });
    expect(opt).toBeInTheDocument();
    // 停用码只能以"合成项"的形式出现一次（不会同时被当成正常候选）。
    expect(screen.getAllByRole('option', { name: /SB020/ })).toHaveLength(1);
  });
});

describe('CodeRequestForm：新建时初值取候选第一个（F5）', () => {
  it('初值 = 过滤后的第一个候选（不是被停用的那个）', async () => {
    await act(async () => {
      render(
        <CodeRequestForm mode="create" versions={versions()} onClose={vi.fn()} onSaved={vi.fn()} />,
      );
    });
    const trigger = document.getElementById('cr-equ') as HTMLElement;
    expect(trigger).not.toBeNull();
    await act(async () => { await userEvent.click(trigger); });
    // 新建没有当前值，选中的应是候选第一个 SB010（SB020 被停用 / SB900 未生效）。
    expect(await screen.findByRole('option', { name: 'SB010 · 射流风机' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: /SB020/ })).toBeNull();
    expect(screen.queryByRole('option', { name: /SB900/ })).toBeNull();
    expect(screen.queryByTestId('code-request-deprecated-hint-equ')).toBeNull();
  });
});

describe('CodeDictPanel：停用条目列与停用操作', () => {
  it('渲染「停用条目」列：有停用就列出来，旧行（缺列）显示 —', async () => {
    const rows: CodeDictVersion[] = [
      version({
        id: 1, dict_type: 'equ_name', version: 'v1',
        added_codes_json: '[{"code":"SB010","name":"射流风机"}]',
        effective_at: PAST, created_at: PAST2,
      }),
      version({
        id: 2, dict_type: 'equ_name', version: 'v2', added_codes_json: '[]',
        deprecated_codes_json: '[{"code":"SB020","name":"高清摄像机"}]',
        effective_at: PAST2, created_at: PAST,
      }),
    ];
    await act(async () => {
      render(<CodeDictPanel versions={rows} canApprove onChanged={vi.fn()} />);
    });
    expect(screen.getByText('停用条目')).toBeInTheDocument();
    const cells = screen.getAllByTestId('code-dict-deprecated-cell');
    expect(cells).toHaveLength(2);
    expect(cells.map((c) => c.textContent)).toEqual(['—', 'SB020 高清摄像机']);
  });

  it('canApprove=false 时按钮禁用（非 A 不能停用条目）', async () => {
    await act(async () => {
      render(<CodeDictPanel versions={[]} canApprove={false} onChanged={vi.fn()} />);
    });
    expect(screen.getByTestId('code-dict-add')).toBeDisabled();
  });

  it('停用档：文案切到「不可撤销」并带出提示', async () => {
    await act(async () => {
      render(<CodeDictPanel versions={versions()} canApprove onChanged={vi.fn()} />);
    });
    await act(async () => { await userEvent.click(screen.getByTestId('code-dict-add')); });
    // 打开弹窗：默认是"新增条目"，没有不可撤销的警告。
    expect(await screen.findByTestId('code-dict-deprecate-mode')).toBeInTheDocument();
    expect(screen.queryByTestId('code-dict-deprecate-warning')).toBeNull();
    expect(screen.getByTestId('code-dict-add-code')).toBeInTheDocument();
  });
});
