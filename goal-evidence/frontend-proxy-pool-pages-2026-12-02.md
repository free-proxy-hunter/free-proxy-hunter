# 前端：代理池对客页面（2026-12-02）

目标：把后端已有的代理池对客能力（子账号鉴权、固定 IP、国别/会话条件）在前端
补齐，让客户能自助管理。

## 交付内容

| 页面 | 路径 | 能力 |
|---|---|---|
| 代理子账号（新） | `/user/proxy-accounts` | 创建/启停/重置密码/删除；独立限流与计费；建好后直接给连接串 |
| 固定代理（新） | `/proxy-fixed` | 添加/验证/删除客户托管 IP；状态区分 待验证/可用/已失效 |
| 代理池服务（增强） | `/proxy-service` | 新增「鉴权方式」页签：子账号 vs API Key 双模式 + 条件后缀说明 |

API 层新增：`src/api/proxyAccount.ts`（JWT 鉴权）、`src/api/fixedProxy.ts`（X-API-Key 鉴权）。

## 设计要点

1. **子账号页「建好即可用」**：创建成功/查看参数时，直接列出
   ```
   HTTP:   http://crawler-a:secret123@host:53363
   SOCKS5: socks5://crawler-a:secret123@host:53364
   国家示例: http://crawler-a-country-US:secret123@host:53363
   会话示例: http://crawler-a-session-job1-time-600:secret123@host:53363
   组合示例: http://crawler-a-country-US-session-job1:secret123@host:53363
   ```
   每行带复制按钮，客户不需要翻文档。

2. **固定代理页显式区分「删除」与「失效」**：文案说明验证失败只标记 broken、
   记录保留、修复后可恢复——防止客户误以为「代理没了」。

3. **鉴权方式页签**并列两种模式，并给出 `fph-` 前缀判定规则，避免客户混用。

## 顺带修复（既有问题）

1. `ProxyService` 页端口写错：代码里是旧的 `18000`（dynamic-proxy-server 进程），
   实际网关是 `53363`(HTTP) / `53364`(SOCKS5)，已改正。
2. `ProxyService` 的「固定代理」页签实际展示的是 `/pool/list` 全量列表，
   名称与内容不符——改名为「代理列表」并写清 `total`/`truncated` 语义。
3. Dashboard 的 DOM 嵌套告警：`ScanTasksPanel` / `ScannersPanel` 的
   `ListItemText` 默认渲染 `<p>`，其 `primary`/`secondary` 里又是 `<div>`；
   给 `primaryTypographyProps` / `secondaryTypographyProps` 都设
   `component: 'div'` 后清零。

## 验证

| 项 | 结果 |
|---|---|
| `tsc --noEmit` | 通过 |
| `vite build` | 通过（9s） |
| Playwright 逐页加载（登录后） | `/user/proxy-accounts` 0 错误、`/proxy-fixed` 0 错误、`/proxy-service` 0 错误、`/` 0 错误 |
| 截图 | 三页渲染正常，菜单项齐全 |
| 后端接口联通 | `GET /api/v1/user/proxy-accounts` 无 token→401、有 token→返回 crawler-a |
| `./scripts/check.sh` | 通过 |
| `go test ./...` | 全绿 |

## 第二轮补强（同一轮追加）

1. **固定代理页不再手填 API Key**：改为从「我的 API 密钥」列表下拉选择，
   自动选中（优先 localStorage 里记录的，否则第一个 active），选中即加载。
   无密钥时给出「先去创建」的引导。实测自动选中 `pool-service` 并加载出 1/30 条记录。
2. **`/proxy-pool` 残留告警修掉**：真因不是 DOM 嵌套，而是 `renderConditions`
   推送的 `<Chip>` 缺 `key`（React 列表 key 警告）。`poolChip` 改为用 label 作 key。
3. **子账号页加固定 IP 引导**：说明子账号负责认证计费、固定 IP 在「固定代理」页
   托管并优先派发，两者配合使用。

### 全页面零错误验证（登录后逐页，独立 page 避免状态串扰）

```
/                        0 错误
/proxy-pool              0 错误
/user/api-keys           0 错误
/user/proxy-accounts     0 错误
/proxy-fixed             0 错误
/proxy-service           0 错误
```

## 遗留

- 固定代理页的 API Key 选好后写入 `localStorage.api_key`，与「代理池服务」页共用
  同一个键——这是有意的（两处都需要 X-API-Key，共用一个选择减少重复输入）。
