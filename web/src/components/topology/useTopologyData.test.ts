import { act, renderHook, waitFor } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { useTopologyData } from './useTopologyData';

it('ignores a late response from the old scope and retains good data on a failed refresh', async () => {
  let complete!: (value: string) => void;
  const all = () => new Promise<string>(resolve => { complete = resolve; });
  const recent = vi.fn().mockResolvedValueOnce('new').mockRejectedValueOnce(new Error('unavailable'));
  const { result, rerender } = renderHook(load => useTopologyData(load), { initialProps: all });
  rerender(recent);
  await waitFor(() => expect(result.current.data).toBe('new'));
  await act(async () => complete('old'));
  expect(result.current.data).toBe('new');
  await act(async () => { await result.current.refresh(); });
  expect(result.current.err).toBe('unavailable');
  expect(result.current.data).toBe('new');
});

it('uses the reconcile cadence and stops after unmount', async () => {
  vi.useFakeTimers();
  try {
    const load = vi.fn().mockResolvedValue('current');
    const { unmount } = renderHook(() => useTopologyData(load));
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
    expect(load).toHaveBeenCalledTimes(2);
    unmount();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(load).toHaveBeenCalledTimes(2);
  } finally {
    vi.useRealTimers();
  }
});
