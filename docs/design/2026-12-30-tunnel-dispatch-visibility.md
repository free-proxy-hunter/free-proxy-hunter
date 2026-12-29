# 隧道能力分级：落库、派发约束与统计可见

日期：2026-12-30　关联任务：T4（隧道能力分级与派发对接）

## 1. 现状（prod 实测，vps-lax）

免费 socks 代理大面积返回 **2021-06-20 过期的 MITM 证书**（`failed-chain`）。
判据侧已把隧道探针压成四档（`shared/liveness/tunnel.go:121-132`）：

| 档位 | 含义 | 是否写 `tunnel_ok` |
|---|---|---|
| `ok` | 隧道建立且证书链可验证 | 1 |
| `unsupported` | 代理拒绝 CONNECT / 隧道未建立 | 0 |
| `failed-chain` | TLS 链不可验证（自签/主机名/过期/中间人） | 0 |
| `unknown` | 探针跑过但超时/没拿到结论 | **不动**（保持原值，下一轮重探） |

落库在 `internal/probe/check/poolcheck.go:202-225`：探过就写 `tunnel_kind` + `tunnel_probed_at`，
只有拿到结论（`TunnelOK != nil`）时才写 `tunnel_ok`；通过时清空 `tunnel_error`。

prod `status='available'` 实测分布（读数时刻）：

```
failed-chain  226  (tunnel_ok=1 的 0 条)
unsupported   137  (0)
ok             75  (75)
unknown        67  (24)
```

即：**可派发库存里只有 75/505 真的能过隧道**；`unknown` 里 24 条 `tunnel_ok=1` 是
`tunnel_kind` 字段上线前的历史行（探过且通过、但没记档位），不影响派发（派发看 `tunnel_ok`），
只影响统计口径的解释，文档里标注即可。

## 2. 派发约束（已有，单测锁住）

`internal/pool/picker.go` 的隧道三阶段策略：

1. `verifiedTwin`：`tunnel_ok=1` **且** `tunnel_probed_at` 在 `DispatchFreshness`（30 分钟）窗口内；
2. `onlyTunnel` / `healthyOnly` 逐级放宽；
3. 兜底全条件。

硬约束（`picker.go` 注释「2026-12-29 T3#4」）：`VerifyTunnel` 时**任何阶段**都追加
`(tunnel_ok IS NULL OR tunnel_ok = 1)`——已知不可用的候选永不被派给 HTTPS 客户；
`NULL`（没探过）必须留着，否则 85% 没结论的库存会被一次性挡掉、验证池枯竭变 503。
`picker_sample.go` 的取样路径同口径。

覆盖用例（共 15 条，全绿）：

- `internal/pool/picker_tunnel_dispatch_test.go`：显式协议仍优先 verified、显式协议不扩协议、
  陈旧结论不算已验证、`never dispatches known bad`、`still dispatches unknown`、取样子集与兜底排除已知坏。
- `internal/pool/picker_tunnel_test.go`：优先 verified、NULL 不排除、非隧道场景保持旧策略。
- `internal/probe/check/poolcheck_tunnel_test.go`：`tunnel_ok=0` 落库、`nil` 不覆盖旧结论、
  `failed-chain` 与 `unsupported` 可区分、`unknown` 不写 0 只记档位与探针时间。

## 3. 本轮改动：让档位在统计侧可见

此前档位只能靠 SQL（`scripts/funnel-report.sh` 的 `tunnel_available` / `dispatchable_tunnel`）
读到，对客统计页完全看不到「库存里多少能过隧道」。

- `internal/handler/stats/stats_inventory.go` 新增 `tunnelDist()`：
  - 只统计 `status='available'`（与派发口径一致，dead/auth_required 不计）；
  - `COALESCE(NULLIF(tunnel_kind,''),'unknown')` 归一空串；
  - `available` 列在本维度里是 **`tunnel_ok=1` 的条数**，不是 status 计数。
- `internal/handler/stats/stats_handler.go` 的 `Inventory` 增 `tunnel_kinds` 字段。

响应示例（prod 同一段 SQL 的只读复跑）：

```json
"tunnel_kinds": [
  {"name":"failed-chain","total":226,"available":0},
  {"name":"unsupported","total":137,"available":0},
  {"name":"ok","total":75,"available":75},
  {"name":"unknown","total":67,"available":24}
]
```

边界：

- 空库存 → 空数组（`Scan` 对空结果给 nil slice，JSON 里是 `null`，前端按空处理）；
- `unknown` 双义：空串（没探过）与 `'unknown'`（探过没结论）在库存侧合并，这是有意的——
  两者对派发等价（都不排除），对客户都表示「未确证」；
- 只读端点加字段，旧客户端忽略未知字段，无兼容风险。

反证：删掉 `status='available'` 过滤 → `TestInsightsOverviewAndInventory` 红
（`auth_required` 的 7.7.7.7 会以 `unknown` 混进来，档位数从 2 变 3）。

验证：

```
cd free-proxy-hunter-api-server && go build ./... && go test -count=1 ./internal/handler/...
cd free-proxy-hunter-api-server && go test -count=1 ./internal/pool/... ./internal/probe/check/...
./scripts/arch-check.sh --strict   # 无违规
```

## 4. 遗留

- `unknown` 中 24 条历史 `tunnel_ok=1` 行没有档位，等下一轮复验自然补齐（探针每分钟都在跑）。
- 前端统计页尚未渲染 `tunnel_kinds`（本轮只到 API；页面展示走 T6 部署后按需追加）。
