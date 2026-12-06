# 子账号鉴权 + 国家隔离（2026-12-02）

本轮目标：让对客的**代理凭据**支持「一个账号下多个子账号，各自独立计费」，
并打通「按国家隔离的代理池」。

结论：三个需求全部落地并实测——
① 子账号子系统（新表 + 管理 API + 双模式认证）；
② 对外可访问已确认；
③ 国家隔离 100% 命中（用可信的 `X-Proxy-IP` 头验证）。

## 一、是否对外可访问：是

`ss -lntp` 显示网关监听 `*:53363`/`*:53364`，即监听所有网卡，
局域网 `192.168.1.83` 可直连。无需改动。

## 二、代理鉴权：双模式（旧兼容 + 新子账号）

### 为什么不能直接把 API Key 当用户名

单凭据只够「一个账号一条链路」。真实客户是一个公司账号下多条业务线，
每条要独立限流/计费/吊销。所以引入**代理子账号**（新表 `proxy_accounts`）。

### 两种模式并存（旧模式完全不受影响）

| 模式 | 用户名 | 密码 | 条件在哪 |
|---|---|---|---|
| 旧（API Key） | `fph-xxxx` | 条件串（`session=job1&country=US`） | 密码位 |
| 新（子账号） | `crawler-a`（可带后缀） | **真密码** | **用户名后缀** |

判定：先查 `api_keys` 命中即旧模式（API Key 都是 `fph-` 前缀的随机串，
创建子账号时禁止该前缀，不会撞车）；否则查 `proxy_accounts`。

### 条件走用户名后缀（业内标准做法）

```
crawler-a-country-US-session-job1   →  子账号 crawler-a，country=US，session=job1
```

解析规则：**只在「某段恰好是已知 key」时才能作分隔点**，且取最靠左的合法
位置。这样 `my-crawler-country-US` 会正确拆成账号 `my-crawler` + 条件
`country=US`（账号名与条件值都可含 `-`）。值里若出现 key 名（如池名
`us-pool`）无法与「新 key」区分，保守地整体当账号名——宁可解析不出条件，
也不误拆。

### 计费：子账号独立覆盖

- 子账号 `price_per_request > 0` → 用**它自己的**单价与授信；
- 留空 → **继承**父账号的产品档位；
- 父账号停用/欠费 → 子账号一并 `Suspended`。

### 管理 API（JWT 登录用户，按 user_id 隔离）

```
GET    /api/v1/user/proxy-accounts            列表
POST   /api/v1/user/proxy-accounts            创建（用户名必填，密码可自动生成）
POST   /api/v1/user/proxy-accounts/:id        更新名称/计费/限流
POST   /api/v1/user/proxy-accounts/:id/status 启停
POST   /api/v1/user/proxy-accounts/:id/rotate 重置密码
DELETE /api/v1/user/proxy-accounts/:id        删除
```

创建时校验用户名：小写字母/数字/连字符、≤48 字符、不以 `fph-` 开头、
不能含条件关键字（防后缀解析歧义）。

### 实测

```
旧模式（API Key）    3/3 200，不受影响
新子账号 crawler-a   3/3 200（创建 → 认证 → 转发全链路）
新子账号 + country-US 5/5，X-Proxy-IP 全部 US
```

## 三、国家代码与按国家隔离

- 代理已有 `country` 字段，338 条可用代理**全部有国家**（30 个国家）。
- 选池链路（`country IN ?`）本就支持，本轮补的是**写池时校验**：
  `IsValidCountryCode` 拒绝 `USA`/`en`/中文 这类非法码——否则池会**静默变空**，
  客户看到「没有可用代理」却不知道为什么。

### 实测国家隔离（用 `X-Proxy-IP` 头，不用出口 IP）

```
CN 4/4  US 5/5  NL 5/5  HK 4/4
```

100% 命中。

> **排查教训**：一开始用「出口 IP 反查 DB 国家」验证，得到 CN 2/5 的假失败。
> 出口 IP ≠ 上游代理 IP（上游会级联/透明转发），这个方法不可信。
> 改用网关自己写的 `X-Proxy-IP` 响应头（就是真实选中的上游地址），一次对齐。

## 四、验证

```
go test -race ./...     ✅ 全绿
./scripts/check.sh      ✅ 门禁通过
```

新增测试 15 个：
- `authn/proxy_user_test.go`（后缀解析 13 组边界）
- `authn/proxy_auth_test.go`（双模式 8 组，含旧模式回归、错误密码不泄露存在性、
  计费继承/覆盖、父账号停用）
- `channel/session_dispatch_test.go`（国家隔离 2 组）

## 五、遗留

- 子账号鉴权缓存 30s：停用/改密最多 30 秒生效（已记录的既定取舍）。
- `proxy_accounts.password` 明文存：这是按量凭据不是登录密码；若要更强，
  后续可改为哈希 + 独立的密码校验端点。
- 国家隔离只作用于动态池；固定代理是客户自有资产，**不按国家过滤**（正确）。
