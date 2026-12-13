# ADR-0007 请求里的「模式」类条件（protocol / auth-state）必须显式校验

- 状态：已采纳（2026-12-13）
- 影响面：api-server `internal/pool`（新的校验函数）、`internal/channel`
  （网关入口）、`internal/handler/pool`（提取/列表/动态/统计/国家目录）、
  `internal/pool/filter.go` 的 SQL 翻译

## 背景

2026-12-13 用黑盒回归（`tests/e2e/`）扫四个对客入口时发现：国家码写错会在
网关回 400「未知国家/区域码」，但**协议**写错不会——`protocol=ftp`、
`protocol=unknown` 在网关、提取、列表、动态四处一律**静默返回空**：

```
curl -x 'http://<key>:protocol=ftp@host:53363' http://example.com/
  → 503「符合当前条件的可用代理为空」
GET /api/v1/pool/extract?protocol=ftp   → 200 {code:0, count:0}
GET /api/v1/pool/dynamic?protocol=ftp  → 503
```

同样的问题在 `auth_state` 维度：合法值是 `none/solved/unsolved` 三个，客户写
`auth-state=noslved`（拼错）得到的是同一个「没货」回答。

这不是新问题，而是**校验覆盖面不完整**：ADR-0004 把国家码校验收敛到
`pool.ValidateCountries` 时只处理了「取值空间可枚举、写错会静默空池」的一类
维度中的国家码，协议与认证状态两个同性质维度漏在了外面。

## 为什么必须区分「无货」与「写错」

客户看到「没有可用代理」的第一反应是**调库存**（等待、放宽条件、换国家），
但真正的问题是**写错了**。两类错误的处理路径完全不同：

| 事实 | 客户应做的 | 我们应回的 |
|---|---|---|
| 池里此刻确实没有这个条件的代理 | 等复验/换条件/放宽 | 200/503 + 空（历史行为） |
| 条件本身不可能成立（ftp / 拼错） | 改写法（立刻可修正） | **400 + 可操作文案** |

后者如果回「空」，客户可能花几小时排查库存，而答案就在他的条件串里。
国家码维度已经按这个原则做了（ADR-0004），协议维度必须一致。

## 决策

在 `internal/pool` 增加两个校验函数，与 `ValidateCountries` 并列，使**所有**
入口共用同一份校验与文案：

```go
// CanonicalProtocols 把别名归一并校验：http/https/http_proxy → http，
// socks4a → socks4；未知值返回错误。
func CanonicalProtocols(raw []string) ([]string, error)

// ValidateAuthStates 校验 none / solved / unsolved。
func ValidateAuthStates(raw []string) error
```

落点：

1. `channel.resolvePlan`（HTTP 与 SOCKS5 共用）：在 `ValidateCountries` 之后
   调用两者，失败即 400/拒绝连接。协议在进入 `Criteria` **之前**归一，
   这样 `protocol=https` 不再是一条永远匹配不到、却又不报错的死条件。
2. `handler/pool.queryFilter`（提取/列表/动态/统计/国家目录共用）：国家码
   校验在 `queryCriteria` 里一并做（此前提取接口完全没校验国家码）；
   协议/认证状态在 `queryFilter` 解析处归一 + 校验，失败由
   `writeCriteriaError` 翻成 400。
3. `handler/pool` 的池表单（`CreatePool`/`UpdatePool`）：协议字段同样归一，
   写错的池在创建时就会被拒，而不是变成一个「永远空」的池。

## 影响与取舍

- **行为变更（对客）**：此前静默空列表的非法协议/认证状态条件，现在返回
  400。这是**修正**：这两个值本来就不可能是候选的真实属性，回空等于骗客户
  「有库存但条件不满足」。
- **别名归一**：`https` / `http-proxy` 在库存里从来不存在（scanner 只上报
  `http`/`socks4`/`socks5`），但业内客户习惯写 `https`。归一后它等于 `http`
  而不是报错——这是**有意义的兼容**，不是猜测。
- **不改变**：合法条件但没有候选时仍按空集处理（历史对客行为，
  `errPoolUnavailable` 同路径）。

## 回归

- `pool.conditions_test.go`：`CanonicalProtocols` 别名归一 / 未知值报错 /
  `ValidateAuthStates`。
- `channel.plan_protocol_validate_test.go`：网关入口对 `ftp` / `https` 的行为
  （前者报错、后者归一为 `http`）。
- `handler/pool`：提取接口非法协议返回 400；`tests/e2e/test_pool_api.py`
  的两条 SOFT 用例升级为 HARD（两入口文案一致）。
