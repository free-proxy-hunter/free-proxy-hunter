# 代理池：认证状态字段与「可用 / 暂不可用」语义（2026-11-25）

## 问题

原表只有 `require_auth`（布尔）+ `auth_username` / `auth_password`。
布尔只能回答「要不要认证」，回答不了「认证搞定了没有」。后果：

- 爆破成功的代理（能直接用）和「知道要密码但没搞到」的代理，在库里长得一样；
- 后者对下游毫无价值，却可能以 `status=available` 混进可用池，被提取出去后
  调用方才发现全是 407；
- 没有任何字段能按「认证维度」筛选或统计。

## 新增字段

| 字段 | 类型 | 含义 |
|---|---|---|
| `auth_state` | varchar(16), 索引 | `none` / `solved` / `unsolved` |
| `auth_brute_at` | datetime, 索引 | 最近一次爆破尝试时间（NULL = 从未试过） |

`auth_state` 三值：

- **`none`** —— 不需要认证，直接可用。
- **`solved`** —— 需要认证，且已爆破出可用凭据（`auth_username`/`auth_password` 有效）。
- **`unsolved`** —— 需要认证，尚未爆破出凭据。**按「暂不可用」处理**。

## 状态语义

| status | 含义 | 进可用池 | 被提取 |
|---|---|---|---|
| `available` | 已证明可用（免认证，或认证已爆破并复验通过） | ✅ | ✅ |
| `auth_required` | 确认是代理、但没凭据（暂不可用） | ❌ | ❌ |
| `dead` | 已失效 | ❌ | ❌ |

`auth_required` 是**资产留存**而不是可用代理：它留在库里，可以被后续重试爆破、
人工接手。保活**不会**把它判死（否则资产被抹掉）。

## 集中定义，不再散落硬编码

新增 `internal/model/proxy_status.go`：
`StatusAvailable/StatusAuthRequired/StatusDead`、`AuthNone/AuthSolved/AuthUnsolved`、
`IsUsableStatus()`、`AuthStateOf()`、`(*Proxy).IsUsable()`。

此前 `Where("status = ?", "available")` 这类字符串散落在 15+ 处，新增状态时很容易
漏改——漏改的后果通常是「认证代理混进可用池」或「刚记录的认证代理被保活判死」。

## 各处改动

| 位置 | 改动 |
|---|---|
| 上报 `report.go` | 服务端统一推导 `auth_state`（不信 scanner 传的值）；`unsolved` 却标 `available` 的强制降级为 `auth_required`；`auth_required` 不刷新 `last_check_time` / 不复位失败计数 |
| 上报 `report.go` | `auth_required` **免走可用性复验**（复验只针对「声称可用」的条目，用转发能力卡记录会把资产丢掉） |
| 池查询 `pool.go` / `resolver.go` | 可用条件加 `NOT (require_auth=1 AND 凭据为空)` 双保险；新增 `auth_state` 筛选参数 |
| 提取 | `txt` 输出 `http://user:pass@ip:port`（爆破成功的拿到就能用）；`csv` 补三个认证字段 |
| 保活 `keepalive.go` | 任务下发带上凭据（无凭据复验必然 407 会被判死）；`auth_required` 不会被置 dead |
| 保活 scanner 侧 | `RequireAuth` 时用 `ValidateProxyWithAuth` 复验 |
| 数据修复 `integrity.Repair` | 回填历史行 `auth_state`；把「要认证没凭据却标 available」的脏行降级 |

## 顺带修掉的一个既有缺陷（api-server 复验）

`proxytest.Test` 原来用「出口 IP ≠ 服务器 IP」作为转发证据。这与扫描器早已废弃的
判据是同一套，本环境下双重失效：

1. 本机跑 clash TUN，任何「经候选」的流量都被接管，出口必然变化；
2. 部署在本机/NAT 后面的**真代理**，出口本来就等于本机 IP —— 会被全判死。
   （实测：本机真转发代理 7890 被判「没有真正转发」。）

且 `verifyGeneralTarget` 只检查「能拿到一个 IP」，而 TUN 的 sniffer 会按请求行里的
目标自行代答——连**不存在的 1.2.3.4:80** 都能「验证成功」。

已改成与扫描器一致的判据：**目标站必须回显本次随机下发的 nonce**，
并给 api-server 补上绕 TUN 的源绑定（移植 `internal/netdirect`）。

实测（修正后）：

| 候选 | 结果 |
|---|---|
| 认证真转发（本机） | ✅ 通过 |
| 免认证真转发（本机 7890） | ✅ 通过（修复前被判死） |
| Cloudflare 边缘假代理 | ❌ 拒绝（「目标未回显下发标记」） |
| 不存在 IP `1.2.3.4:80` | ❌ 拒绝 |
| `192.0.2.1:80`（TEST-NET） | ❌ 拒绝 |

## 验收（生产库实跑）

```
上报 auth_required/unsolved → 203.0.113.77:28181  status=auth_required  auth_state=unsolved  last_check_time=NULL
上报 available/solved       → 203.0.113.77:28181  status=available      auth_state=solved  admin/password  last_check_time 已刷新
上报 auth_required/unsolved → 203.0.113.77:28182  status=auth_required  auth_state=unsolved
```

提取接口：

```
$ /api/v1/pool/list?format=txt
http://admin:password@203.0.113.77:28181     ← 已爆破，带凭据，拿到即用
（28182 未爆破，不出现）
```

历史数据回填：`auth_state_none: 43343`（其余为 0，因为库里还没有认证代理）。

单元测试：`internal/model/proxy_status_test.go`（状态与可用性语义）、
`internal/proxytest`（不存在的候选必须被拒绝）。全量 `go test ./internal/...` 通过。

## 遗留

- `internal/handler` 有两个**既有失败**用例（`TestReportHandler_RevivesDeadAndRefreshesCheckTime`、
  `TestReportHandler_NewProxyGetsCheckTime`）。已用 `git stash` 验证：去掉本次改动同样失败，
  与本次无关。根因是它们依赖「假代理能通过复验」的前提，现在复验变严了——需要单独修。
- `auth_brute_at` 字段已建好，但爆破冷却逻辑尚未接入（当前每轮命中都会重试爆破）。
