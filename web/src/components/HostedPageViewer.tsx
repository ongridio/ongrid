import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { Printer } from 'lucide-react';
import { Button } from '@/components/ui';
import { bindHostedPagePrint } from '@/lib/hostedPagePrint';
import { useI18n } from '@/i18n/locale';

// srcdoc is a new document. The sandbox CSP on the fetched HTTP response
// does not follow its text here. Keep scripts disabled at both layers.
const printHead = `<!doctype html><meta http-equiv="Content-Security-Policy"
  content="script-src 'none'; object-src 'none'; frame-src 'none'; base-uri 'none'">
<style>@media print { [data-ongrid-print] { display: none !important } }</style>`;

// Older reports may contain inline print handlers or script-bound buttons.
// Recognize their intent only. Never execute or copy a generated handler.
function isPrintControl(el: Element) {
  if (el.hasAttribute('download')) return false;
  const href = el.getAttribute('href')?.trim();
  const action = el.getAttribute('onclick') || href || '';
  if (/^\s*(?:javascript:\s*)?(?:window\.)?print(?:Report)?\s*\(\s*\)\s*(?:;\s*return\s+false)?;?\s*$/i.test(action)) return true;
  if (href && href !== '#') return false;
  const label = el.getAttribute('aria-label') || el.textContent?.trim() || el.getAttribute('value') || el.getAttribute('title') || '';
  const normalized = label.replace(/[\s\p{Extended_Pictographic}\uFE0F\u200D]/gu, '');
  return /^(?:打印(?:[/／或并]?导出)?(?:PDF)?|导出PDF|print(?:\/export(?:pdf)?)?|exportpdf)$/i.test(normalized);
}

type Props = { html: string; title: string; previewId?: string; children?: ReactNode };

export function HostedPageViewer({ html, title, previewId, children }: Props) {
  const { tr } = useI18n();
  const frame = useRef<HTMLIFrameElement>(null);
  const [phase, setPhase] = useState<DocumentReadyState>('loading');
  const ready = phase !== 'loading';
  const [failed, setFailed] = useState(false);

  const print = useCallback(() => {
    const doc = frame.current?.contentDocument;
    if (!doc?.defaultView) {
      setFailed(true);
      return;
    }
    try {
      setFailed(false);
      // A child window defers print() until every image finishes. The
      // already-loaded viewer can print the visible report immediately.
      if (doc.readyState === 'complete') doc.defaultView.print();
      else window.print();
    } catch {
      setFailed(true);
    }
  }, []);

  // Print the report as its own document so the browser paginates text
  // and tables, even when focus is in the viewer toolbar.
  const onPrintKey = useCallback((event: KeyboardEvent) => {
    if (event.defaultPrevented || event.altKey || event.shiftKey) return;
    if (!(event.ctrlKey || event.metaKey) || event.key.toLowerCase() !== 'p') return;
    event.preventDefault();
    event.stopPropagation(); // Do not also open the app's command palette.
    if (!event.repeat) print();
  }, [print]);

  // srcdoc navigation is asynchronous. Enable the controls as soon as the
  // DOM is interactive, even if the frame's load event is waiting for images.
  useEffect(() => {
    if (ready || failed) return;
    let raf: number;
    const check = () => {
      const doc = frame.current?.contentDocument;
      if (doc?.URL.split('#')[0] === 'about:srcdoc' && doc.readyState !== 'loading') {
        setPhase(doc.readyState);
      } else {
        raf = requestAnimationFrame(check);
      }
    };
    raf = requestAnimationFrame(check);
    return () => cancelAnimationFrame(raf);
  }, [failed, ready]);

  function onLoad() {
    const loaded = frame.current?.contentDocument?.URL.split('#')[0] === 'about:srcdoc';
    setPhase(loaded ? 'complete' : 'loading');
    setFailed(!loaded);
  }

  useEffect(() => {
    const el = frame.current;
    const doc = el?.contentDocument;
    if (!ready || !el || !doc?.defaultView) return;
    const controller = new doc.defaultView.AbortController();
    const { signal } = controller;
    doc.addEventListener('keydown', onPrintKey, { signal });
    for (const control of doc.querySelectorAll('button, input[type=button], input[type=submit], a, [role=button], [onclick]')) {
      if (!isPrintControl(control)) continue;
      control.removeAttribute('onclick');
      control.setAttribute('data-ongrid-print', '');
      control.addEventListener('click', event => {
        event.preventDefault();
        event.stopImmediatePropagation();
        print();
      }, { capture: true, signal });
    }

    bindHostedPagePrint(el, doc, signal);
    const scope = el.closest<HTMLElement>('[role="dialog"]') ?? document.body;
    scope.addEventListener('keydown', onPrintKey, { signal });
    return () => controller.abort();
  }, [ready, onPrintKey, print]);

  return (
    <div className={previewId ? 'space-y-2' : 'flex h-screen w-full flex-col'}>
      <div className={previewId ? 'flex flex-wrap items-center gap-2' : 'flex justify-end border-b border-border bg-card px-4 py-2'}>
        {previewId && <span className="mr-auto basis-full truncate font-mono text-[11px] text-text-muted sm:basis-auto">{previewId}</span>}
        <Button variant={previewId ? 'subtle' : 'outline'} size="sm" onClick={print} disabled={!ready}>
          <Printer size={13} /> {tr('打印 / 导出 PDF', 'Print / Export PDF')}
        </Button>
        {children}
      </div>
      {phase === 'interactive' && <div role="status" className="px-4 py-1 text-xs text-text-muted">
        {tr('部分资源仍在加载，现在打印只包含已加载的内容。', 'Some resources are still loading. Printing now includes only loaded content.')}
      </div>}
      {failed && <div role="alert" className="px-4 text-xs text-danger">
        {tr('无法打印，请重新打开报告后重试。', 'Unable to print. Reopen the report and try again.')}
      </div>}
      {/* Only the parent can wire controls and invoke print on the frame.
          Never combine allow-same-origin with allow-scripts. */}
      <iframe
        ref={frame}
        title={title}
        srcDoc={printHead + html.replace(/^\s*<!doctype html>/i, '')}
        sandbox={previewId ? 'allow-same-origin allow-modals' : 'allow-same-origin allow-modals allow-popups allow-downloads'}
        onLoad={onLoad}
        className={'hosted-page-frame w-full bg-white ' + (previewId ? 'h-[60vh] rounded-md border border-border' : 'min-h-0 flex-1 border-0')}
      />
    </div>
  );
}
