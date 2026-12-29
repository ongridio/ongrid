// A router state value is untrusted; only permit local paths after sign-in.
function localReturn(value: unknown) {
  if (typeof value !== 'string' || !value.startsWith('/') || value.startsWith('//') || /[\\\s]/.test(value)) return null;
  try {
    const target = new URL(value, 'https://ongrid.invalid');
    const path = decodeURIComponent(target.pathname);
    if (target.origin !== 'https://ongrid.invalid' || path.startsWith('//') || /^\/login(?:\/|$)/i.test(path)) return null;
    return { path, href: target.pathname + target.search + target.hash };
  } catch { return null; }
}

export function safeLoginReturn(value: unknown): string {
  return localReturn(value)?.href ?? '/';
}

// The account completing sign-in can differ from the one that opened the page.
// Decide only after authentication, when we have the new platform role.
export function loginDestination(value: unknown, role: string | null): string {
  const target = localReturn(value);
  if (!target) return '/';
  // These legacy aliases lead to the device session list outside AdminLayout.
  if (/^\/(?:admin|settings)\/webshell\/*$/i.test(target.path)) return target.href;
  if (role !== 'admin' && /^\/(?:admin|settings|audit)(?:\/|$)/i.test(target.path)) return '/';
  return target.href;
}
