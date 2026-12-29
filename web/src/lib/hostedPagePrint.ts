// Browser-menu printing slices the whole iframe as a single box and
// ignores break-inside within the frame. The viewer button prints the
// document directly, so it does not need any of these adjustments.
// A4, minus the 12 mm margins in styles/index.css, in CSS pixels.
const pageHeight = (297 - 2 * 12) * 96 / 25.4;

function keepRowsTogether(doc: Document, saved: Map<HTMLElement, string | null>) {
  const win = doc.defaultView!;
  const changes = new Map<HTMLElement, number>();
  const scrollTop = win.scrollY;
  let added = 0;
  // Read layout in one pass. Only adjust short in-flow blocks that cross
  // a page edge. Table rows get their spacing from the cells.
  for (const row of doc.querySelectorAll<HTMLElement>('p, li, tr, h1, h2, h3, h4, h5, h6')) {
    const box = row.getBoundingClientRect();
    if (!box.height || box.height > pageHeight / 2) continue;
    const top = box.top + scrollTop + added;
    const remaining = pageHeight - top % pageHeight;
    if (box.height <= remaining) continue;
    const position = win.getComputedStyle(row).position;
    if (position === 'absolute' || position === 'fixed') continue;
    // Leave a small inset for rounding between CSS and printer units.
    const gap = Math.ceil(remaining) + 8;
    const cells = row.tagName === 'TR' ? (row as HTMLTableRowElement).cells : [row];
    for (const cell of cells) {
      changes.set(cell, parseFloat(win.getComputedStyle(cell).paddingTop) + gap);
    }
    added += gap;
  }
  for (const [cell, padding] of changes) {
    saved.set(cell, cell.getAttribute('style'));
    cell.style.setProperty('padding-top', padding + 'px', 'important');
  }
}

// beforeprint runs while the report still uses its screen layout. Measure
// with the report's own print rules (including print-only overflow and font
// changes), then let the browser apply them normally during printing.
function printHeight(doc: Document, saved: Map<HTMLElement, string | null>): number {
  const changed = new Map<MediaList, string>();
  function switchMedia(media: MediaList) {
    const original = media.mediaText;
    const swapped = original.replace(/(^|,)(\s*(?:(?:only|not)\s+)?)(screen|print)\b/gi,
      (_, comma, prefix, type: string) => comma + prefix + (type.toLowerCase() === 'print' ? 'screen' : 'print'));
    if (original === swapped) return;
    changed.set(media, original);
    media.mediaText = swapped;
  }
  function visit(rules: CSSRuleList) {
    for (const rule of rules) {
      if (rule.type === CSSRule.MEDIA_RULE) switchMedia((rule as CSSMediaRule).media);
      if ('cssRules' in rule) visit((rule as CSSGroupingRule).cssRules);
    }
  }
  try {
    if (!doc.defaultView?.matchMedia('print').matches) {
      for (const sheet of doc.styleSheets) {
        switchMedia(sheet.media);
        // Browsers restrict CSSOM access to cross-origin stylesheets.
        let rules: CSSRuleList;
        try {
          rules = sheet.cssRules;
        } catch {
          continue;
        }
        visit(rules);
      }
    }
    keepRowsTogether(doc, saved);
    return doc.documentElement.scrollHeight;
  } finally {
    for (const [media, original] of changed) media.mediaText = original;
  }
}

export function bindHostedPagePrint(frame: HTMLIFrameElement, doc: Document, signal: AbortSignal) {
  const saved = new Map<HTMLElement, string | null>();
  function restore() {
    for (const [node, style] of saved) {
      if (style === null) node.removeAttribute('style');
      else node.setAttribute('style', style);
    }
    saved.clear();
  }
  function expand() {
    if (frame.contentDocument !== doc) return;
    restore();
    saved.set(frame, frame.getAttribute('style'));
    frame.style.width = '186mm';
    frame.style.flex = 'none';
    frame.style.height = '1px';
    try {
      frame.style.height = printHeight(doc, saved) + 'px';
    } catch (error) {
      // Never leave a one-pixel frame if a browser rejects a CSSOM edit.
      restore();
      throw error;
    }
  }
  window.addEventListener('beforeprint', expand, { signal });
  window.addEventListener('afterprint', restore, { signal });
  signal.addEventListener('abort', restore, { once: true });
}
