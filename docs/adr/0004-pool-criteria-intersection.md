# ADR-0004 条件池与请求条件是「交集」，不是覆盖

- 状态：已采纳（2026-12-08）
- 影响面：api-server `internal/pool`（conditions/resolver/picker）、
  `internal/channel`（plan）、`internal/handler/pool`（提取接口）

## 背景

客户可以同时在**代理 URL 的密码位**写条件、在池名上挂条件池：

```
curl -x 'http://<key>:pool=socks4-usable&country=CN@host:53363' https://target
```

2026-12-08 实测这条请求返回的是**美国**出口。根因是 `resolvePlan` 里
`p.criteria = cp` —— 用池的 Criteria **整个替换**了请求条件，客户写的
`country=CN` 被静默丢弃。同类问题在提取接口也存在（`?pool=x&country=JP`）。

这是对客事故级缺陷：客户付钱买的是「按条件选」，条件却悄悄不生效，而且
返回结果看起来「正常」（200 + 一个代理），客户很难察觉。

## 决策

条件池与请求条件一律取**交集**，合并逻辑收敛到 `pool.Intersect`：

| 维度 | 合并规则 |
|---|---|
| 协议 / 国家 / 城市 / 州 / 匿名度 / 认证状态 | 两侧都有值时取**交集**；只有一侧有值时取那一侧 |
| 延迟上限 / 连续失败 / 新鲜度 | 取**更严**的一侧（数值更小或更严格） |
| 排除 IP（本次已失败 / 其它会话已租） | 取**并集**（是请求侧的分配约束，不是客户声明） |
| 多个来源池之间 | 取**并集**（来源池是候选范围） |

**交集为空**（如池限定 socks4、请求要 socks5）时明确返回 400 并说明原因，
而不是回「没有可用代理」——后者会诱导客户去调库存，而真正的问题在写法。

## 实现要点

1. `pool.CriteriaForPool` 把池实体（自身条件 + 成员模式 + 来源池嵌套）
   一次性转成**自洽的** Criteria；`pool.Query` 只按这一套条件出 SQL，
   **不再**在 Query 里按 PoolID 二次调 `EffectiveQuery`。
2. `pool.Intersect(a, b) (Filter, bool)`：第二个返回值 false 表示
   「两边都声明了但交集为空」，调用方据此直接按空集处理，不发注定返回空的 SQL。
3. `pool.Criteria.HasMemberScope()` 统一「有没有范围约束」的判据，固定代理
   抢跑（`hasExplicitCriteria`）也用它——以前手写字段清单，新增维度必漏。
4. 原先「一致但分散」的两份国家码校验（channel / handler/pool）合并为
   `pool.ValidateCountries` + `pool.CountryHint`；此前两份不接受区域别名 EU，
   客户在网关能用的 `country=EU` 写进池里却被拒。

## 后果

- **正面**：同一条件在网关、提取接口、池预览三处语义一致；客户条件不再丢。
- **负面/代价**：`pool.Query` 的契约收紧为「Criteria 必须自洽」，
  新调用方必须先走 `CriteriaForPool`（或 `CriteriaFromFilter`），
  `arch-check` 未拦截这一类误用，靠包注释与测试约束。
- 已知不影响：池不存在/停用仍按空集处理（`errPoolUnavailable`），
  与「交集为空」的 400 区分开——前者是对客 API 的历史行为。
