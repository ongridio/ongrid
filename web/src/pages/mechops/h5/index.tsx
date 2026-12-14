// 现场端（H5）路由出口 —— T-24。
//
// 挂在 App.tsx 的 `/mechops/h5/*`，**在全屏位置**（无 Layout、无侧栏、无 AgentSidePanel）。
// 账号侧也不套 RequireAuth：H5 的凭据是 HttpOnly cookie，localStorage 里没有 token，
// 套上 RequireAuth 会立刻跳 /login（PC 的登录页），现场看到的就是"打不开"。

import { Navigate, Route, Routes } from 'react-router-dom';
import H5DeviceCard from './H5DeviceCard';
import H5Entry from './H5Entry';
import H5Gate from './H5Gate';
import H5Inspection from './H5Inspection';
import H5Report from './H5Report';
import H5Spare, { H5SpareOrderList } from './H5Spare';

export default function MeChOpsH5Page() {
  return (
    <Routes>
      {/* H5Gate 是布局路由：身份没换成之前它渲染登录/错误态，换好了才渲染 Outlet。
          path 写绝对形式而不是靠外层 /* 继承 —— pathless layout + index 的组合在
          splat 父路由下解析规则不直观，显式路径让"哪条 URL 进哪个页面"一眼可读。 */}
      <Route path="/mechops/h5" element={<H5Gate />}>
        <Route index element={<H5Entry />} />
        <Route path="devices/:code" element={<H5DeviceCard />} />
        <Route path="devices/:code/report" element={<H5Report />} />
        {/* T-39：巡检与领件。领件**只从工单进入**（`spare/:orderId`），
            没有"自由领件"入口 —— 这是「不存在无单领件」在路由上的表达。 */}
        <Route path="inspection" element={<H5Inspection />} />
        <Route path="spare" element={<H5SpareOrderList />} />
        <Route path="spare/:orderId" element={<H5Spare />} />
      </Route>
      {/* 现场扫到平台链接、或手输多余路径时，回到入口而不是落到 SPA 的 /。 */}
      <Route path="*" element={<Navigate to="/mechops/h5" replace />} />
    </Routes>
  );
}
