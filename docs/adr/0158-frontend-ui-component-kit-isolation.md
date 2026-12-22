# ADR 0158: 前端组件库（Zeron / `ui-kit` 与存量 `antd`）的隔离不变量与退出条件

日期：2026-12-21 · 状态：已接受

## 背景

控制台 Web UI（`ui/`）基于 React 19、Tailwind 4 与 Zeron 设计系统构建，同时在页面逐个迁移期间仍与存量 Ant Design（`antd` 5）并存（完整开发约束见 [UI 开发指南](../dev/ui.md)）。

组件库迁移历史上容易陷入两类失控：

1. **新旧混写回流**：已有页面或新功能为了省事直接引入 `antd` 组件、`@ant-design/icons` 或 `.ant-*` 样式覆盖，导致迁移进度停滞甚至反弹。
2. **测试与组件库内部 DOM 强耦合**：单元测试与浏览器检查通过 `.ant-select-item`、`ant-btn-loading`、`.ant-table-tbody` 等第三方内部类名定位元素或断言状态；一旦某页面从 `antd` 迁到 Zeron/`ui-kit`（或升级底层组件库版本），大量与业务语义无关的测试选择器随之大面积破碎。

为确保 `antd` 可按计划清零，且未来任何底层组件库升级或替换都只影响薄封装层，需要将隔离不变量、测试选择器门禁和退出条件明确固化。

## 决策

1. **新界面统一使用 Zeron 与项目 `ui-kit/` 封装层**，不再新增对 `antd` 的依赖；存量页面按既定迁移路径逐页退场 `antd`。
2. **所有组件库适配收敛在封装层**，业务页面不修改 Zeron CLI 托管目录（`ui/src/components/ui/`），产品级交互与视觉适配放在 `ui/src/ui-kit/` 及共享页面骨架（`PageHeader`、`ResourceTable`、`DetailDrawer`、`EmptyState`）。
3. **测试按用户可见语义定位，禁止新增 `ant-` 类名选择器**：单元测试与浏览器测试统一通过可见文本、ARIA 角色、无障碍名称、表单标签或显式 `data-testid` 编写；存量测试中的 `ant-` 类名引用纳入硬性棘轮 `ui_test_ant_selectors`，只降不升。

## 必须守住的不变量

- **前端不做业务判断**：资格、上下限、默认值、优先级与派生状态均由服务端经 DTO 或字典接口下发，前端组件只负责展示、交互与本地化，不把业务规则写死在组件或组件库回调里。
- **`antd` 生产引用只降不升**：
  - `ui_antd_import_files`（`max` 棘轮）限制全仓引用 `antd` 的源文件数只减不增；
  - `ui/antd-inventory.json` 逐文件硬检查（`scripts/ui_antd_inventory.mjs --check`）阻止任何已有文件新增 `antd` 符号、新增 `@ant-design/icons` 引入或新增 `.ant-*` CSS 规则，也阻止任何新文件引入 `antd`；
  - 图标统一走 `ui/src/ui-kit/consoleIcons.ts`（`ui_antd_icon_import_files` 监控退场）。
- **测试选择器与组件库内部实现解耦**：`ui_test_ant_selectors`（`max` 棘轮）统计 `ui/tests/` 与 `ui/src/**/*.test.*` 中对 `ant-` 类名的引用行数，防止测试继续绑定 `antd` 内部 DOM 结构；每个共享 UI 构件必须有独立单元测试（`ui_untested_shared_files = 0`）。
- **托管源码与扩展覆盖层隔离**：Zeron 托管源码通过 `ui/src/theme/zeron/source.json` 钉住版本并由 `scripts/zeron-registry.sh check` 校验哈希，不手工改动；控制台扩展覆盖层只能通过 `ui/src/extensions/sdk.ts` 访问宿主能力（`ee_ui_internal_imports = 0`），不直接依赖底层组件库细节。
- **浏览器底线一致**：所有共享样式与封装组件持续满足 Chrome 121 / Firefox 123 浏览器底线，并由 `ui-check`（1440/1024、中英双语、深浅主题）做回归验证。

## 退出条件

本 ADR 对应的两类退出条件分别如下：

1. **结束 `antd` 并存阶段（迁出完成）**：当 `ui_antd_import_files`、`ui/antd-inventory.json` 与 `ui_test_ant_selectors` 全部归零，且全部菜单页通过 `ui-check` 验收后，执行 [UI 开发指南](../dev/ui.md#迁移收尾清单) 的收尾步骤——移除 `antd`、`@ant-design/*`、React 19 兼容补丁与临时适配代码，删除本并存过渡规则，并启用 `ui_raw_color` / `ui_raw_radius` 门禁。
2. **替换或接管底层基础组件库（Zeron）**：仅当出现以下情形之一时，才在 `ui-kit/` 封装边界内评估替换或自有化底层基础组件：
   - 上游 Zeron / Base UI 停止维护或无法兼容受支持的 React 主版本；
   - 出现无法通过 `ui-kit/` 封装或有限补丁修复的无障碍（a11y）缺陷或 Chrome 121 / Firefox 123 浏览器底线不兼容；
   - 底层组件引起无法在局部隔离的产物体积或渲染性能回退。

## 不采用的方案

- **一次性大爆炸式重写全部前端页面**：在多条产品线并发迭代期间停顿数周重写风险极高，容易引入功能回归；逐页迁移加逐文件棘轮（`ui/antd-inventory.json`）能在不阻断交付的前提下保证单向收敛。
- **在测试中继续允许 `.ant-*` 类名选择器直到全部页面迁完**：页面迁移期间如果没有测试选择器棘轮，新写测试仍会继续依赖 `antd` 内部 DOM，放大后续每页迁移的返工量。
- **长期双组件库并存、不设退场门禁**：双设计系统并存会持续增加包体积、叠层管理复杂度（`src/theme/layers.css`）以及双主题维护成本。

## 后果

- 新增 `ui_test_ant_selectors` 架构棘轮，把前端测试与 `antd` 内部类名的耦合数量锁定在当前基线，随页面与测试改造单向下降。
- `ui_antd_import_files`、`ui/antd-inventory.json`、`ui_test_ant_selectors`、`ui_untested_shared_files` 与 `ee_ui_internal_imports` 共同构成组件库隔离的机械守护。
- 未来不论是彻底移除 `antd`，还是在 `ui-kit/` 下升级/更换基础组件，改动面都可控制在封装层与少量未迁移页面内。
