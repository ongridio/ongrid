import { afterEach, expect, it, vi } from 'vitest';
import { modelSelectionForCatalog, createSession, postMessage, streamMessage, updateSessionModel } from './chat';
import { request } from './client';

vi.mock('./client', () => ({ ApiError: class extends Error {}, request: vi.fn() }));
vi.mock('@/store/auth', () => ({ getToken: () => null }));
afterEach(() => { vi.clearAllMocks(); vi.unstubAllGlobals(); });

it.each([
  { effort: 'none', expected: '' },
  { effort: '', expected: '' },
  { effort: 'high', expected: 'high' },
  { effort: undefined, expected: undefined },
])('sends $effort as $expected consistently across chat requests', async ({ effort, expected }) => {
  const selection = { provider: 'openai', model: 'gpt-6.1-terra', reasoning_effort: effort };
  await createSession({ title: 'test', ...selection });
  expect(vi.mocked(request).mock.lastCall?.[2]).toMatchObject({ reasoning_effort: expected });

  await updateSessionModel('test', selection.provider, selection.model, effort);
  expect(vi.mocked(request).mock.lastCall?.[2]).toMatchObject({ reasoning_effort: expected ?? '' });

  await postMessage('test', 'hello', selection);
  expect((vi.mocked(request).mock.lastCall?.[2] as Record<string, unknown>).reasoning_effort).toBe(expected);

  const fetchMock = vi.fn().mockResolvedValue(new Response(''));
  vi.stubGlobal('fetch', fetchMock);
  await streamMessage('test', 'hello', {}, selection);
  expect(JSON.parse(fetchMock.mock.lastCall?.[1].body).reasoning_effort).toBe(expected);
});

it('drops stale effort for models whose capability no longer supports it', () => {
  const selection = { provider: 'openai', model: 'gpt-4o', reasoning_effort: 'high' };
  const provider = { id: 'openai', label: 'OpenAI', models: ['gpt-4o'], reasoning_capabilities: { 'gpt-4o': { levels: [], mode: 'effort', source: 'builtin' as const } } };
  expect(modelSelectionForCatalog(selection, [provider])).toEqual({ ...selection, reasoning_effort: '' });
  expect(modelSelectionForCatalog(selection, [])).toEqual(selection);
});

it('delivers generation progress while the assistant response is still open', async () => {
  let stream!: ReadableStreamDefaultController<Uint8Array>;
  const body = new ReadableStream<Uint8Array>({ start(c) { stream = c; } });
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body)));
  const progress = vi.fn();
  const assistant = vi.fn();
  const completion = streamMessage('test', 'report', { onProgress: progress, onAssistant: assistant });
  const frame = (event: string, data: object) =>
    stream.enqueue(new TextEncoder().encode(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`));
  frame('generation_progress', { phase: 'text', text: 'hello', bytes: 5 });
  frame('generation_progress', { phase: 'tool', tool: 'serve_page', bytes: 2048 });
  await vi.waitFor(() => expect(progress).toHaveBeenCalledTimes(2));
  expect(assistant).not.toHaveBeenCalled();
  expect(progress.mock.calls[1][0]).toEqual({ phase: 'tool', tool: 'serve_page', bytes: 2048 });
  frame('assistant', { content: 'hello', message_id: 'a' });
  frame('done', {});
  stream.close();
  await completion;
  expect(assistant).toHaveBeenCalledTimes(1);
});
