import { act, fireEvent, render, screen } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { GenerationStatus, useGenerationPhase } from './GenerationStatus';

function TestChat() {
  const [progress, setProgress] = useGenerationPhase();
  return <>
    <button onClick={() => setProgress({ phase: 'reasoning', bytes: 512 })}>Reasoning frame</button>
    <button onClick={() => setProgress({ phase: 'reasoning', bytes: 1024 })}>Reasoning update</button>
    <button onClick={() => setProgress({ phase: 'tool', tool: 'serve_page', bytes: 2048 })}>HTML frame</button>
    <button onClick={() => setProgress(undefined)}>Finish</button>
    {progress && <GenerationStatus progress={progress} />}
  </>;
}

it('counts elapsed seconds without new frames and rolls over to minutes', () => {
  vi.useFakeTimers({ toFake: ['performance', 'setInterval', 'clearInterval'] });
  try {
    render(<TestChat />);
    const reasoning = screen.getByRole('button', { name: 'Reasoning frame' });
    fireEvent.click(reasoning);
    expect(screen.getByRole('timer')).toHaveTextContent('0s');
    act(() => vi.advanceTimersByTime(59_000));
    expect(screen.getByRole('timer')).toHaveTextContent('59s');
    fireEvent.click(screen.getByRole('button', { name: 'Reasoning update' }));
    act(() => vi.advanceTimersByTime(6_000));
    expect(screen.getByRole('timer')).toHaveTextContent('1m 05s');

    fireEvent.click(screen.getByRole('button', { name: 'HTML frame' }));
    expect(screen.getByRole('timer')).toHaveTextContent('0s');
    expect(screen.getByText(/正在生成 HTML|Generating HTML/)).toBeVisible();
    act(() => vi.advanceTimersByTime(1_000));
    expect(screen.getByRole('timer')).toHaveTextContent('1s');

    fireEvent.click(screen.getByRole('button', { name: 'Finish' }));
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    expect(vi.getTimerCount()).toBe(0);
  } finally {
    vi.useRealTimers();
  }
});
