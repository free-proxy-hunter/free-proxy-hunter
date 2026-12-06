# 爬虫币计费体系（2026-11-25）

## 设计目标

产品要「对外提供代理池」，必须能按用量收费。用虚拟货币（爬虫币）模拟完整
计费闭环，不接支付渠道，但**账目必须可审计**——任何一笔扣费都要能回答
「谁、何时、因何、扣多少、余额多少」。

## 数据模型

### 两张新表

| 表 | 作用 |
|---|---|
| `coin_balances` | 每用户一行余额（`balance` / `total_spent` / `total_recharged`） |
| `coin_transactions` | 每一笔流水（带符号 `amount`，正入负出） |

**为什么余额单独一张表**：余额是高频变动的热数据，塞进 `user` 表会让每次
登录/改资料都带上余额行锁。

**为什么必须有流水**：只存余额无法对账。客户来问「为什么扣我这么多」，
没有流水就只能说"不知道"。流水带 `balance_after`，每笔都能独立复现。

### 字段扩展

`users` 新增：
- `product_type_id` —— 关联计费产品（配额/单价都从这里取）
- `trial_ends_at` —— 试用到期
- `suspended_reason` —— 停用原因（欠费/违规）

`product_types` 新增：
- `price_per_ip` / `price_per_request` —— 两种计费维度的单价
- `monthly_grant` —— 每月赠送额度（套餐制）
- `credit_limit` —— 授信额度（允许透支到该下限）

## 计费点

| 动作 | 计费方式 | 实现位置 |
|---|---|---|
| **提取代理** | 按实际派发的 IP 数 × `price_per_ip` | `PoolHandler.chargeExtract` |
| **动态隧道** | 每次请求 × `price_per_request` | `Gateway.chargeRequest` |
| 充值 | 入账 | `POST /account/recharge`（模拟） |
| 管理员赠送/扣减 | 入账 / 扣费 | `POST /admin/users/:id/grant` |

## 最关键的技术点：扣费必须原子

反例是「先 SELECT 余额 → 判断够不够 → 再 UPDATE」。并发提取时两个请求
同时读到余额 100，各扣 80，余额变 **-60**。

正确写法是条件更新：

```sql
UPDATE coin_balances
   SET balance = balance - ?, total_spent = total_spent + ?
 WHERE user_id = ? AND balance - ? >= -?
```

`RowsAffected == 0` 即「余额不足」，不必再查一次。

**用真实 MySQL 验证**（sqlite 是表级锁，并发写直接报错，证不了行锁行为）：

```
50 个并发请求同时从余额 100 各扣 3
→ 成功 33 次（33×3=99）、余额不足 17 次、余额 1
→ 流水求和 1 == 余额 1 ✅
```

## API

```
GET  /api/v1/account                    账户概览（余额/产品/本月用量）
GET  /api/v1/account/transactions       流水（分页）
POST /api/v1/account/recharge           模拟充值（上限 10 万/次）
POST /api/v1/admin/users/:id/grant      管理员赠送/扣减
GET  /api/v1/admin/users/:id/reconcile  对账（流水求和 vs 余额）
```

## 端到端验收（生产库实跑）

**提取扣费**
```
余额 10 → 提取 10 个 IP → 流水 extract -10, quantity=10, 余额 0     ✅
余额 0  → 再提取 → 402「爬虫币余额不足：需要 1，当前 0」，不扣费不建流水 ✅
```

**网关扣费**
```
余额 10 → 网关转发 3 次（origin 分别是 199.116.114.11 / 68.71.240.210）
        → 3 条 gateway 流水各 -1，余额 7                              ✅
余额 0  → 网关转发 → HTTP 402，拒绝                                   ✅
```

**对账**
```
手工把余额改成 0（模拟脏数据）后：
GET /admin/users/1/reconcile → {"balance":0,"consistent":false,"ledger_sum":-3}
正确报出账目不平                                                  ✅
```

## 修掉的一个隐藏 bug

`api_keys.key` 是 **MySQL 保留字**。`WHERE key = ?` 直接报
`Error 1064 ... near 'key = ? AND status = ...'`。

这个 bug 让网关的计费查询静默失败（错误被 `return nil` 吞掉，计费直接跳过）——
网关看起来在用，但一分钱不扣。两处已修（`chargeRequest` 与 pool 参数解析），
统一改成 `` `key` = ? ``。

**教训**：计费失败必须显式处理，不能静默 `return nil` 当成"不计费"。
现在取 key 失败会打日志，不再无声跳过。

## 配置（模拟定价，已写入生产库）

| 产品 | 单次上限 | 单价/IP | 单价/请求 | 月赠 | 授信 |
|---|---|---|---|---|---|
| default | 10 | 1 | 1 | 100 | 0 |
| high-frequency | 20 | 1 | 1 | 2000 | 20 |
| stable | 5 | 2 | 2 | 500 | 50 |
| bulk | 100 | 1 | 1 | 10000 | 100 |

root 用户已配 default 档，余额 100。

## 遗留

1. **充值目前是模拟**：直接入账，不接支付。真实接入时把
   `BillingHandler.Recharge` 换成「创建支付单 → 回调验签后入账」，
   账务结构不用动。
2. **月度赠送未自动发放**：`monthly_grant` 字段已就位，但没有定时任务
   在每月 1 号发放。需要一个 worker。
3. **试用到期未自动停用**：`trial_ends_at` 已记录，但没有检查作业。
4. **余额耗尽只拒绝新请求**，没有主动通知（邮件/站内信）。
