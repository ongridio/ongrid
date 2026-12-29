import { useCallback, useEffect, useRef, useState } from 'react';

// Keep the last successful result for this exact query while refreshing.
// A slow poll must never overwrite a new scope, search, or explicit reload.
export function useTopologyData<T>(load: () => Promise<T>) {
  const [result, setResult] = useState<{ query: typeof load; data?: T; error?: string }>();
  const [loading, setLoading] = useState(true);
  const pending = useRef<symbol | null>(null);
  const refresh = useCallback(async () => {
    const id = Symbol();
    pending.current = id;
    setLoading(true);
    try {
      const data = await load();
      if (pending.current === id) setResult({ query: load, data });
    } catch (e) {
      if (pending.current === id) {
        setResult(previous => ({
          query: load, error: (e as Error).message,
          data: previous?.query === load ? previous.data : undefined,
        }));
      }
    } finally {
      if (pending.current === id) {
        pending.current = null;
        setLoading(false);
      }
    }
  }, [load]);

  useEffect(() => {
    void refresh();
    const poll = () => {
      if (!document.hidden && !pending.current) void refresh();
    };
    const timer = window.setInterval(poll, 30_000);
    document.addEventListener('visibilitychange', poll);
    return () => {
      pending.current = null;
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', poll);
    };
  }, [refresh]);

  const current = result?.query === load ? result : undefined;
  return { data: current?.data, err: current?.error, loading: !current || loading, refresh };
}
