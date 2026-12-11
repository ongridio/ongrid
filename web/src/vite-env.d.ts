/// <reference types="vite/client" />

// T-24 现场端（H5）用到的构建期变量。Vite 的 ImportMetaEnv 有索引签名，不声明
// 也能过 tsc；写出来是为了让"这个构建依赖哪些 env"在代码里可见，而不是散在部署
// 脚本和口头交接里。
interface ImportMetaEnv {
  /** 企微 corp_id，OAuth2 静默授权（snsapi_base）的 appid。缺失时 H5 入口页会给配置提示。 */
  readonly VITE_WECOM_CORP_ID?: string;
}
