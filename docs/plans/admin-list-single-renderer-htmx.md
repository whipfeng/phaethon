# Admin 列表单一渲染：服务端模板 + htmx partial

| | |
|---|---|
| 版本 | v0.1 |
| 状态 | rules / proxies / groups / subscriptions 已落地；mappings/resolvers 无客户端行渲染，无需迁移 |
| 日期 | 2026-12-24 |
| 关联 | `docs/plans/rule-publish-own-route.md`（触发本次重构的功能） |

## 1. 问题

规则页曾同时存在两套行渲染：

- 首屏：`admin/templates/rules.html` 的 Go 模板
- 实时更新：`admin/static/app.js:updateRules()` 的 JS 字符串模板

保存规则或 SSE 版本变化后走 JS 重渲染，导致只在服务端模板里存在的按钮/列/i18n 属性被覆盖。同类问题适用于 proxies、groups、subscriptions、mappings 等列表。

## 2. 决策

**每个列表只保留一份服务端模板；htmx partial 是唯一更新路径；客户端不再拼行 HTML。**

### 2.1 rules 实现（样板）

- 行模板抽成命名模板 `rules-rows`
- 首屏：`<tbody id="rules-tbody">{{template "rules-rows" .}}</tbody>`
- 更新：`GET /partials/rules-rows` 执行同一个 `rules-rows`，由 htmx swap 到 `#rules-tbody`
- 计数：partial 响应带 `hx-swap-oob="innerHTML"` 的 `#rules-count`
- 行上加 `data-rule`，`getRuleString()` 优先读 DOM，避免 `rulesData` 过期
- `app.js` 删除 `updateRules()`；`fetchRules()` 只触发 `htmx.ajax`
- 无 htmx 时退化为整页 `reloadPage()`，不再维护第二套渲染
- `htmx:afterSettle` 对所有 swap 重新应用 i18n（不再只限 `main-content`）

### 2.2 约束

1. 禁止在 `app.js` 里新增/保留列表行 HTML 模板
2. 列表变更只改服务端模板 + 对应 partial handler
3. partial 必须返回与首屏完全相同的行模板
4. 行内动作所需数据优先放 DOM（`data-*`），不要依赖可能过期的首屏 JSON
5. 每次列表改动必须补模板回归测试（按钮/列存在）

## 3. 迁移计划

1. rules（完成）
2. proxies rows / groups（完成）
3. subscriptions 页 + proxies 页订阅摘要（完成）
4. `app.js` 中 rules/proxies/groups/subscriptions 的 `updateXxx` 字符串渲染已删除
5. mappings / resolvers 当前没有客户端行渲染，无需迁移
6. 剩余：加检查，`app.js` 出现列表行模板即 CI/人工评审拒绝

例外：proxies 的 P2P 单元格是运行时小部件（从 `/api/proxies` 数据重绘 cell），不是整行 HTML；行本身仍只由服务端模板渲染。

## 4. 测试

- `admin/rules_rows_template_test.go`：
  - DOMAIN-SUFFIX 行包含 `publishRuleDomainRoute` 与按钮文案
  - IP-CIDR 行包含 `publishRulePrefixRoute`
  - MATCH 行不渲染两个按钮
  - partial response 包含 `rules-count` OOB
- 保存规则后刷新：按钮、列、计数保持不变（灰度验证）

## 5. 风险

| 风险 | 缓解 |
|---|---|
| htmx swap 导致输入框/焦点丢失 | 只 swap `#rules-tbody`；弹窗在表外 |
| 无 htmx 环境 | 退化为整页 reload |
| i18n 漏应用 | `afterSettle` 统一应用 |
| partial 与首屏模板漂移 | 同一命名模板，禁止复制 |
