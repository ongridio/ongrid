/*
 * Ongrid H5 Service Worker —— FR-801「离线可看最近 7 天缓存」的应用壳缓存。
 *
 * 只做应用壳（/mechops/h5* 的 HTML 入口 + /assets 静态资源）的离线兜底：
 *  - 页面导航（navigate，/mechops/h5 前缀）：网络优先；成功时把 index.html 写入
 *    壳缓存（键固定为 /mechops/h5，因为后端 nginx 对所有 /mechops/* 都回同一份
 *    index.html）；断网/网络失败时回退到缓存的壳 → 整页刷新/冷启动可打开。
 *  - 静态资源（/assets/*、/favicon.svg）：网络优先、失败回缓存（按 URL 精确匹配，
 *    忽略 query）；离线补传所需的数据缓存在页面层（h5DeviceCache / h5TasksCache
 *    的 7 天 TTL），SW 不缓存任何 API 响应。
 *  - 其它请求（/api/、/v1/ 等）完全不拦截，避免把业务数据或鉴权响应放进缓存。
 */
const CACHE = 'ongrid-h5-shell-v1';
const SHELL_KEY = '/mechops/h5';
const PRECACHE = [SHELL_KEY, '/favicon.svg'];

self.addEventListener('install', (event) => {
  event.waitUntil(
    (async () => {
      const cache = await caches.open(CACHE);
      try {
        await cache.addAll(PRECACHE);
      } catch (err) {
        /* 预缓存失败不阻塞安装：首次在线访问时 fetch 会补写 */
      }
      await self.skipWaiting();
    })(),
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    (async () => {
      const keys = await caches.keys();
      await Promise.all(
        keys
          .filter((k) => k.startsWith('ongrid-h5-shell-') && k !== CACHE)
          .map((k) => caches.delete(k)),
      );
      await self.clients.claim();
    })(),
  );
});

function isStaticAsset(pathname) {
  return pathname.startsWith('/assets/') || pathname === '/favicon.svg';
}

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;
  const isNav = req.mode === 'navigate' && url.pathname.startsWith('/mechops/h5');
  const isStatic = isStaticAsset(url.pathname);
  if (!isNav && !isStatic) return;

  event.respondWith(
    (async () => {
      const cache = await caches.open(CACHE);
      try {
        const res = await fetch(req);
        if (res && res.ok) {
          if (isNav) {
            await cache.put(SHELL_KEY, res.clone());
          } else {
            await cache.put(req, res.clone());
          }
        }
        return res;
      } catch (err) {
        if (isNav) {
          const cached = (await cache.match(SHELL_KEY)) || (await cache.match('/mechops/h5/'));
          if (cached) return cached;
          throw err;
        }
        const cached = (await cache.match(req)) || (await cache.match(req, { ignoreSearch: true }));
        if (cached) return cached;
        throw err;
      }
    })(),
  );
});
