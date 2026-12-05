import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { relativeTime } from './_shared';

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
