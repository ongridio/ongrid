import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render } from '@testing-library/react';
import { LevelChip, blockState, emptyReasonFor, isForbidden, relativeTime } from './_shared';

// relativeTime feeds the alert feeds on /mechops/alerts, /mechops/overview and
// /mechops/screen. The units used to be hard-coded Chinese, so switching the UI
// to English left "3 分钟前" in place (AGENTS.md: user-facing copy must go through
// tr('中文','English')). These assertions pin both locales for every branch.

const NOW = new Date('2026-12-06T12:00:00Z').getTime();
const MINUTE = 60_000;

/** ago returns an ISO timestamp `minutes` before the frozen clock. */
function ago(minutes: number): string {
  return new Date(NOW - minutes * MINUTE).toISOString();
}

describe('mechops relativeTime', () => {
  beforeEach(() => {
    // Freeze the clock: the function measures against Date.now(), so a real
    // clock would make every expectation time-dependent.
    vi.useFakeTimers({ now: NOW, toFake: ['Date'] });
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('returns placeholders unchanged', () => {
    expect(relativeTime(undefined)).toBe('—');
    expect(relativeTime('')).toBe('—');
    expect(relativeTime('not-a-date')).toBe('not-a-date');
  });

  it('renders Chinese units in zh-CN', () => {
    expect(relativeTime(ago(0.5))).toBe('刚刚');
    expect(relativeTime(ago(3))).toBe('3 分钟前');
    expect(relativeTime(ago(5 * 60))).toBe('5 小时前');
    expect(relativeTime(ago(3 * 24 * 60))).toBe('3 天前');
  });

  it('renders English units through the standalone translator in en-US', () => {
    localStorage.setItem('ongrid-locale', 'en-US');
    expect(relativeTime(ago(0.5))).toBe('Just now');
    expect(relativeTime(ago(3))).toBe('3 min ago');
    expect(relativeTime(ago(5 * 60))).toBe('5 h ago');
    expect(relativeTime(ago(3 * 24 * 60))).toBe('3 d ago');
  });

  it('uses the translator passed by the component', () => {
    // Simulates useI18n().tr from an en-US render: the injected translator wins
    // over the stored locale, which is what keeps the label in sync when the
    // operator flips the language switcher without remounting the page.
    const en = (zh: string, e: string) => e;
    expect(relativeTime(ago(3), en)).toBe('3 min ago');
    expect(relativeTime(ago(0.5), en)).toBe('Just now');
    expect(relativeTime(ago(3))).toBe('3 分钟前');
  });
});

// The four HLD 8.5 states are decided by these two pure helpers, so the page
// components only have to render what they return. Keeping the decision here is
// what stops the ten pages from drifting (one of them used to show "暂无数据"
// under a 500 banner).
describe('mechops block-state helpers', () => {
  const forbidden = { status: 403, code: 'mechops.forbidden', message: 'HTTP 403' };
  const serverError = { status: 500, message: 'HTTP 500' };

  it('recognises the mechops 403 by status or by code', () => {
    expect(isForbidden(forbidden)).toBe(true);
    expect(isForbidden({ status: 403 })).toBe(true);
    expect(isForbidden({ code: 'mechops.forbidden' })).toBe(true);
    expect(isForbidden(serverError)).toBe(false);
    expect(isForbidden(null)).toBe(false);
    expect(isForbidden(undefined)).toBe(false);
  });

  it('lets an error win over the empty copy', () => {
    expect(emptyReasonFor(forbidden)).toBe('forbidden');
    expect(emptyReasonFor(serverError)).toBe('error');
    // Even with a filter active, a failure is never reported as "no matches".
    expect(emptyReasonFor(serverError, true)).toBe('error');
    expect(emptyReasonFor(null, true)).toBe('no-result');
    expect(emptyReasonFor(null, false)).toBe('empty');
    expect(emptyReasonFor(undefined)).toBe('empty');
  });

  it('collapses rows/error/loading/filters into one state', () => {
    // Rows win: a stale table stays visible when a poll refresh fails.
    expect(blockState({ error: serverError, rowCount: 3 })).toBe('ready');
    expect(blockState({ error: null, rowCount: 3, loading: true })).toBe('ready');
    // No rows: error, then loading, then empty/no-result.
    expect(blockState({ error: forbidden, rowCount: 0 })).toBe('forbidden');
    expect(blockState({ error: serverError, rowCount: 0 })).toBe('error');
    expect(blockState({ error: null, rowCount: 0, loading: true })).toBe('loading');
    expect(blockState({ error: null, rowCount: 0, loading: false })).toBe('empty');
    expect(blockState({ error: null, rowCount: 0, hasFilters: true })).toBe('no-result');
    // A first load that has not finished yet must not be labelled "no matches",
    // which is what `rows.length === 0 && !loading` used to do on the table.
    expect(blockState({ error: null, rowCount: 0, loading: true, hasFilters: true })).toBe('loading');
  });
});

// LevelChip's `compact` mode exists for the nine-column rule-template table:
// at 1280px the English chip «P1 Critical» is ~37px wider than the Chinese one
// and that alone decided whether the table fitted. Compact keeps the code and
// the colour and moves the word into the title, so nothing is lost on hover.
describe('mechops LevelChip', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  it('keeps the full label by default so other pages are unchanged', () => {
    localStorage.setItem('ongrid-locale', 'zh-CN');
    const { container } = render(<LevelChip level="P2" />);
    const chip = container.firstElementChild as HTMLElement;
    expect(chip.textContent).toBe('P2 严重');
    expect(chip.getAttribute('title')).toBeNull();
  });

  it('shows only the code plus the full label as title when compact', () => {
    localStorage.setItem('ongrid-locale', 'en-US');
    const { container } = render(<LevelChip level="P1" compact />);
    const chip = container.firstElementChild as HTMLElement;
    expect(chip.textContent).toBe('P1');
    // The word is still available, just not as width.
    expect(chip.getAttribute('title')).toBe('P1 Critical');
  });
});
