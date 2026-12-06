# 固定代理：优先派发 + 按天托管计费（2026-11-30）

本轮目标：把「固定代理」从「能增删改查」补齐到「真正参与转发、真正能计费」，
并把上一轮遗留的 `WithFixedProxies` 设计缺陷清掉。

**结论：固定代理优先派发已端到端验证（实际转发出口 5/5、重启后 3/3 命中）；
按天托管计费落地上线（默认免费，price>0 时每小时幂等扣费）；
顺手修了一个 sqlite 测试假绿与 `manage.sh` 构建命令的硬错误。**

## 一、优先派发（数据面）

### 缺陷：`WithFixedProxies` 永远选不到

旧实现把 `Criteria.FixedKeyID` 交给 `proxies` 表按 IP 过滤，但固定代理只存在
`fixed_proxies` 表——两张表没有重叠，条件永远落空。

### 修复：独立表的 `FixedProxyPicker`

- `internal/pool/fixedproxy.go`：`Pick(keyID)`（轮询 + 游标）、`Peek(keyID)`（只读预览）、
  `fixedAsProxy`（转成派发视图，带上游凭据）。
- `internal/gateway/serve.go`：`bindProxy` 在会话复用之后、动态池之前先尝试固定代理。
- `internal/gateway/selfcheck.go`：`proxy.self` 预览用 `Peek`，不推进游标、不绑会话。

### 实测

```
托管：199.116.114.11:4145 socks4（key_id=2，state=active）
直接走该代理:       出口 = 199.116.114.11
经网关 CONNECT x5:  出口 = 199.116.114.11 ×5
删除该记录后 x5:    #1/#2 = 199.116.114.11（动态池里恰好也有同 IP 的 socks4 记录），
                    #3~#5 = 68.71.240.210 / 72.195.34.59 / 72.195.114.169
pm2 重启后 x3:      出口 = 199.116.114.11 ×3
```

> 注：删除后前两次仍出现 `199.116.114.11` 不是固定代理没删干净——
> 该 IP 同时被扫描进过 `proxies` 表（id=3, socks4, available），
> 回落动态池时被选中。核对库表确认 `fixed_proxies` 已为 0 行。

## 二、按天托管计费（账务面）

| 项 | 内容 |
|---|---|
| 计价 | `billing.fixed_host_daily_price`（爬虫币/代理/天），默认 0 = 免费 |
| 模块 | `internal/fixedproxy/billing.go` + `internal/worker/fixedhost_biller.go` |
| 台账 | `fixed_host_charges`，唯一键 `(fixed_proxy_id, billing_date)` |
| 顺序 | 先插台账（冲突=已扣，跳过）→ 扣费 → 回填 `transaction_id` |
| 失败 | 余额不足：删台账、计 Failed，下一轮重试；不影响数据面转发 |
| 口径 | 只对 `active` 计费 |

### 为什么每小时跑

托管费是「按天」的，但幂等由台账保证，所以多跑不会多扣；反而能覆盖
「重启错过零点」「当天充值后补扣」两种情况。漏扣比多跑更贵。

### 单测（`internal/fixedproxy/billing_test.go`，5 个用例全过）

- 免费（price=0）不写台账、不扣费；
- 同一天重复运行只扣一次（余额 100→90，流水恰好 1 条 `fixed_host`）；
- 不同自然日再次扣费；
- 只扣 `active`，`pending`/`broken` 不产生费用；
- 余额不足时**不残留台账**，充值后同一天补扣成功。

## 三、顺手修的两个问题

1. **`TestHeartbeatHandler_Success` 假绿根因**：`setupTestDB` 用 sqlite `:memory:` 但没限制
   连接数，写与读落在不同连接（各自一个内存库）→ 读到空状态。补 `SetMaxOpenConns(1)`。
2. **`manage.sh` 构建命令硬错误**：`go build ... cmd/server/main.go` 只编译入口文件，
   引用不到 `bootstrap_*.go` 里的符号，必然失败。改为 `go build ... ./cmd/server`。

## 四、验收

```
./scripts/check.sh            ✅ 门禁通过（5 项架构约束 + 三仓库 build/vet/imports）
go test ./...                 ✅ 全绿
fixed_host_charges 表          ✅ 已迁移，0 行（price=0，无意外扣费）
```

## 五、遗留

- 固定代理计费默认关闭；要上线收费需把 `billing.fixed_host_daily_price` 设为正数。
- 计费失败目前只记日志，未做「欠费告警/暂停派发」策略，属于产品决策。
- 扫码器侧 Phase C（validator 子包拆分）、D2/D3（精度基线、测试分层）仍未做。
