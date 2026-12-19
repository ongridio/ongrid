// 现场端（H5，T-24）页面导出。
//
// 路由表已提升到 App.tsx 的顶层 <Routes>（扁平声明）：此前本文件在
// MeChOpsH5Page 内再套一层 <Routes>，后代路由的绝对路径在父级基址
// /mechops/h5 下匹配不到，浏览器里表现为整页空白（2026-12-15 浏览器复测
// 发现）。这里只保留组件再导出，供测试与外部引用使用。
export { default as H5Gate } from './H5Gate';
export { default as H5Entry } from './H5Entry';
export { default as H5DeviceCard } from './H5DeviceCard';
export { default as H5Report } from './H5Report';
export { default as H5Inspection } from './H5Inspection';
export { default as H5SparePage, H5SpareOrderList } from './H5Spare';
