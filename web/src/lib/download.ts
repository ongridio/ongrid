import { download } from '@/api/client';

/**
 * saveBlob triggers a browser download for a blob.
 *
 * Kept in its own module so the authenticated-download helper and the DOM
 * side effect can be mocked independently in Vitest (jsdom has no
 * URL.createObjectURL).
 */
export function saveBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  anchor.style.display = 'none';
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/** downloadFile fetches an authenticated CSV/file endpoint and saves it. */
export async function downloadFile(path: string, fallbackName: string): Promise<void> {
  const { blob, filename } = await download(path, fallbackName);
  saveBlob(blob, filename);
}
