import { describe, expect, it } from 'vitest';
import type { CodeDictVersion } from '@/api/mechops';
import {
  dictDeprecatedCodes, dictNameOf, dictOptions, selectOptionsWithCurrent,
} from './CodeRequestForm';

// ---------------------------------------------------------------------------
// r7 QA 独立验收：前端字典过滤的**纯函数**镜像（docs/22 §4.6 F1~F4）
//
// 与工程师自测（CodeDictDeprecation.test.tsx）互补：那边走"三态 + 组件渲染"，
// 这里只钉**容易被下一次改动悄悄改掉的边界**（不依赖渲染，跑得快）：
//
//	① 同码跨版重复 added → 只出一项，名称保留**先出现**的那个（F3 去重口径）
//	② 字典类型互不影响（equ_name / equ_position / component）
//	③ `effective_at` **恰好等于** now → 算已生效（与后端 `After(now)` 取反一致）
//	④ 脏 JSON / 非数组 JSON → 当空集，不抛（F1 的"脏行不藏起来"）
//	⑤ dictNameOf 优先 added（含未生效版本），再回落 deprecated（F4）
//	⑥ selectOptionsWithCurrent 不制造重复项
// ---------------------------------------------------------------------------

const NOW = Date.parse('2026-12-19T10:00:00+08:00');
const PAST = '2026-12-01T00:00:00+08:00';
const FUTURE = '2026-12-25T00:00:00+08:00';

function qaVer(over: Partial<CodeDictVersion> = {}): CodeDictVersion {
  return {
    id: 1, dict_type: 'equ_name', version: 'v1', added_codes_json: '[]',
    effective_at: PAST, owner_id: 1, owner: 'admin', remark: '',
    created_at: PAST, updated_at: PAST,
    ...over,
  };
}

const valuesOf = (opts: { value: string; label: string }[]) => opts.map((o) => o.value);

describe('qa-r7 dictOptions：去重与跨版剔除（F3）', () => {
  it('同码在两版都 added → 只出一项，名称保留先出现的那个', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '[{"code":"SB006","name":"第一个名字"}]' }),
      qaVer({ id: 2, version: 'v2', added_codes_json: '[{"code":"SB006","name":"第二个名字"},{"code":"SB074","name":"新码"}]' }),
    ];
    const opts = dictOptions(versions, 'equ_name', NOW);
    expect(valuesOf(opts)).toEqual(['SB006', 'SB074']);
    expect(opts[0].label).toContain('第一个名字');
    expect(opts[0].label).not.toContain('第二个名字');
  });

  it('后一版停用前一版新增的码 → 候选剔除，但同版其它新增保留', () => {
    const versions = [
      qaVer({
        id: 1, version: 'v1', dict_type: 'equ_position',
        added_codes_json: '[{"code":"ST-01","name":"合肥西"},{"code":"ST-02","name":"芜湖"}]',
      }),
      qaVer({
        id: 2, version: 'v2', dict_type: 'equ_position',
        added_codes_json: '[{"code":"AZ0199","name":"AZ 位置"}]',
        deprecated_codes_json: '[{"code":"ST-01","name":"合肥西"}]',
      }),
    ];
    expect(valuesOf(dictOptions(versions, 'equ_position', NOW))).toEqual(['ST-02', 'AZ0199']);
  });

  it('字典类型互不影响（component 的停用不动 equ_name）', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '[{"code":"SB002","name":"车道控制器"}]' }),
      qaVer({
        id: 2, version: 'v1', dict_type: 'component',
        added_codes_json: '[]', deprecated_codes_json: '[{"code":"SB002","name":"车道控制器"}]',
      }),
    ];
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW))).toEqual(['SB002']);
    expect(valuesOf(dictOptions(versions, 'equ_position', NOW))).toEqual([]);
  });

  it('旧行（deprecated_codes_json 为 null / undefined）不过滤、不崩', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]', deprecated_codes_json: null }),
      qaVer({ id: 2, version: 'v2', added_codes_json: '[{"code":"SB020","name":"高清摄像机"}]' }),
    ];
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW))).toEqual(['SB010', 'SB020']);
  });
});

describe('qa-r7 dictOptions：生效时间边界（F1/F2）', () => {
  it('effective_at 恰好等于 now → 已生效（含它的新增、也认它的停用）', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]' }),
      qaVer({
        id: 2, version: 'v2', added_codes_json: '[{"code":"SB020","name":"高清摄像机"}]',
        deprecated_codes_json: '[{"code":"SB010","name":"射流风机"}]',
        effective_at: new Date(NOW).toISOString(),
      }),
    ];
    // 恰好等于 now：这一版算已生效 → SB010 被剔除、SB020 进来。
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW))).toEqual(['SB020']);
    // 比 now 早 1ms：这一版还没生效 → SB010 仍在、SB020 不在。
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW - 1))).toEqual(['SB010']);
  });

  it('未生效版本里的停用不算（D2 的前端镜像）', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]' }),
      qaVer({
        id: 2, version: 'v2', added_codes_json: '[]',
        deprecated_codes_json: '[{"code":"SB010","name":"射流风机"}]',
        effective_at: FUTURE,
      }),
    ];
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW))).toEqual(['SB010']);
    expect(dictDeprecatedCodes(versions, 'equ_name', NOW).size).toBe(0);
    expect(dictDeprecatedCodes(versions, 'equ_name', Date.parse(FUTURE)).has('SB010')).toBe(true);
  });
});

describe('qa-r7 脏数据容忍', () => {
  it('坏 JSON / 非数组 JSON → 当空集，不抛', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '{not json', deprecated_codes_json: 'garbage' }),
      qaVer({ id: 2, version: 'v2', added_codes_json: '{"a":1}', deprecated_codes_json: '"[]"' }),
      qaVer({ id: 3, version: 'v3', added_codes_json: '[{"code":"SB010","name":"射流风机"}]' }),
    ];
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW))).toEqual(['SB010']);
    expect(dictDeprecatedCodes(versions, 'equ_name', NOW).size).toBe(0);
  });

  it('deprecated_codes_json 里缺 code 的条目被丢弃（不会拿 undefined 当码）', () => {
    const versions = [
      qaVer({ id: 1, version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]' }),
      qaVer({
        id: 2, version: 'v2', added_codes_json: '[]',
        deprecated_codes_json: '[{"name":"没有 code"},{"code":"SB010","name":"射流风机"}]',
        effective_at: PAST,
      }),
    ];
    const stopped = dictDeprecatedCodes(versions, 'equ_name', NOW);
    expect(Array.from(stopped)).toEqual(['SB010']);
    expect(valuesOf(dictOptions(versions, 'equ_name', NOW))).toEqual([]);
  });
});

describe('qa-r7 dictNameOf：added 优先、再回落 deprecated（F4）', () => {
  it('同码既在 added（未生效版本）又被 deprecated → 名字取 added 的', () => {
    const versions = [
      qaVer({
        id: 1, version: 'v1', added_codes_json: '[]',
        deprecated_codes_json: '[{"code":"SB010","name":"停用时的名字"}]',
      }),
      qaVer({ id: 2, version: 'v2', added_codes_json: '[{"code":"SB010","name":"added 里的名字"}]', effective_at: FUTURE }),
    ];
    expect(dictNameOf(versions, 'equ_name', 'SB010')).toBe('added 里的名字');
  });

  it('只在停用集里 → 仍返回停用当时的名字；查不到的码返回空串', () => {
    const versions = [
      qaVer({
        id: 1, version: 'v1', added_codes_json: '[]',
        deprecated_codes_json: '[{"code":"SB002","name":"车道控制器"}]',
      }),
    ];
    expect(dictNameOf(versions, 'equ_name', 'SB002')).toBe('车道控制器');
    expect(dictNameOf(versions, 'equ_name', 'SB999')).toBe('');
    // 字典类型不匹配 → 不串台。
    expect(dictNameOf(versions, 'equ_position', 'SB002')).toBe('');
  });
});

describe('qa-r7 selectOptionsWithCurrent 不制造重复项', () => {
  const options = [
    { value: 'SB010', label: 'SB010 · 射流风机' },
    { value: 'SB020', label: 'SB020 · 高清摄像机' },
  ];

  it('当前值已在候选里 → 原样返回（不补合成项、不改顺序）', () => {
    expect(selectOptionsWithCurrent(options, 'SB020', '高清摄像机', '字典为空')).toEqual(options);
  });

  it('当前值为空但候选非空 → 原样返回（不回退到兜底文案）', () => {
    expect(selectOptionsWithCurrent(options, '', '', '字典为空')).toEqual(options);
  });

  it('当前值为空且候选为空 → 保留既有兜底文案', () => {
    expect(selectOptionsWithCurrent([], '', '', '字典为空'))
      .toEqual([{ value: '', label: '字典为空' }]);
  });
});
