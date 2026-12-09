# 控制台源码和许可

界面采用 Sat Naing 的 shadcn-admin 2.2.1，固定提交为 `de00d9aecf83d50a2aba9770fdf25c4811b39281`。[上游源代码](https://github.com/satnaing/shadcn-admin/tree/de00d9aecf83d50a2aba9770fdf25c4811b39281) · [MIT 许可](shadcn-admin-LICENSE)

## 原版文件

`legal/upstream-files.json` 列出逐字复制的每个文件及其 SHA-256。运行 `npm run verify:upstream` 即可离线核验。生产构建自动执行这项检查。也可从上述提交下载文件，按清单路径与本地逐一对比。

原版文件包含默认全局样式和深浅主题、认证与登录布局、Sidebar、AppSidebar、NavGroup、TopNav、Header、Main、搜索命令面板、主题切换、布局与主题上下文，以及 Button、Card、Table、Dialog、Select、Checkbox、Tabs、AlertDialog 等基础组件。[原版样式](https://github.com/satnaing/shadcn-admin/tree/de00d9aecf83d50a2aba9770fdf25c4811b39281/src/styles)

## 网关业务

`src/features` 下的网关页面实现概览、账号创建及授权、任务、事件、调度设置和密钥登录。`src/features/auth/auth-layout.tsx` 是清单中的上游登录布局。业务界面直接使用原版基础组件与主题变量。网关通过 ThemeProvider 的公开参数设置默认深色，首屏沿用已保存的浅色或系统偏好。`src/lib/api.ts` 负责与管理 API 通信。

`src/business` 包含网关菜单数据、侧栏服务身份和真实退出操作。Vite 与 TypeScript 优先解析 `.gateway.ts[x]`，以三个独立入口接入网关业务。TeamSwitcher、NavUser 和 sidebar-data 的上游原文件仍位于各自原路径，已包含于校验清单。原版 AppSidebar 与命令面板直接消费业务入口。

上游基础组件另依 [shadcn/ui MIT 许可](shadcn-ui-LICENSE) 分发。网关在本地提供 Inter 的拉丁字体子集，使用 [SIL Open Font License](inter-LICENSE)。
