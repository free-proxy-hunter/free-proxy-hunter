# T4 隧道档案随扫描上报回填 —— 落地报告

日期：2027-01-02 · 任务：T4（risk=high / gate=strict）· 设计稿：[design/2027-01-02-t4-tunnel-archive-backfill.md](../design/2027-01-02-t4-tunnel-archive-backfill.md)

## 结论

scanner 的准入链在「完整准入通过」之后顺手跑一次隧道能力探针（口径直接调 `shared/liveness.ProbeTunnel`），
结论随上报体带给 api-server；api-server 侧按「只接受本轮实测、新鲜度窗口内才覆盖、未知永不写成 false」
三条规则并进库里的隧道档案。全链路已跑通构建 + 单测，`arch-check.sh --strict` 无违规。

未部署 prod（本轮无授权），只做本地验证。

## 改动清单

### scanner（子仓库 `free-proxy-scanner`，分支 main）

| 文件 | 改动 |
| --- | --- |
| `pkg/api/client.go:168-173` | `api.Proxy` 新增 `TunnelOK *bool` / `TunnelError string` / `TunnelKind string`（`omitempty`，nil 时字段整体缺席） |
| `internal/config/config.go:67-73, 186` | `ScanConfig.TunnelProbeTimeout`（默认 `4s`；`<=0` 关闭）+ `viper.SetDefault("scan.tunnel_probe_timeout", "4s")` |
| `internal/scanner/ip_scanner_main.go:75-83, 134-137` | `tunnelProbe func(...)` 注入点（默认为 `liveness.ProbeTunnel` 闭包）、`tunnelProbeTimeout`、`tunnelProbed/tunnelOK` 原子计数；`NewIPScanner` 里读取配置并只在 >0 时装配探针 |
| `internal/scanner/ip_scanner_funnel.go:62-110` | `attachTunnelVerdict`（三态映射 + 记账）、`tunnelCapable`（读 `liveness.TunnelCapableProtocols`，不另抄协议表）、`boolPtr` |
| `internal/scanner/ip_scanner_task.go:197` | `reportProxy` 改为构造 entry → `attachTunnelVerdict(entry)` → 上报（两条准入路径共用此函数，故一处改动全覆盖） |
| `internal/scanner/ip_scanner_auth.go:78` | 爆破命中后的带凭据上报同样过 `attachTunnelVerdict`（`Candidate` 带同一份 `AuthUsername/AuthPassword`） |
| `internal/scanner/metrics/funnel.go:50-55` | `RoundFunnel.TunnelProbed` / `TunnelOK` |
| `internal/scanner/ip_scanner_list.go:239, 368, 386-387` | 轮开始取基线、日志与 `funnel.Store` 填轮内差值 |

### api-server（子仓库 `free-proxy-hunter-api-server`，分支 master）

| 文件 | 改动 |
| --- | --- |
| `internal/probe/check/scanarchive.go`（新增 147 行；入口 `MergeScanTunnel:65`、窗口判定 `tunnelArchiveFresh:129-137`） | `ScanTunnel` + `MergeScanTunnel`（三态合并规则唯一实现）；`tunnelArchiveFresh` 直接用 `model.TunnelProbeFreshness` |
| `internal/probe/check/scanarchive_test.go`（新增） | 8 条表驱动用例 |
| `internal/probe/probe.go:147-156` | 门面导出 `type ScanTunnel = check.ScanTunnel` + `func MergeScanTunnel(...)` |
| `internal/handler/report.go:49-54, 286, 326-346` | `ProxyEntry` 三字段；upsert 循环里先 `h.mergeTunnelArchive(...)` 再 `Assign(updates).FirstOrCreate`；方法内先 `Limit(1).Find(&cur)` 读现值（读失败按无档案降级） |
| `internal/handler/report_test.go`（追加 3 条） | 端到端落库/冲突保护/unknown 不写 false |

## 验收标准逐条证据

| # | 标准 | 证据 |
| --- | --- | --- |
| 1 | 上报体带 tunnel 字段，路由解析并在新鲜度内落库 | `pkg/api/client_tunnel_test.go` 三态 JSON（nil 时 `"tunnel_` 片段整体缺席、true/false 各自出现）；`internal/handler/report_test.go` `TestReportHandler_PersistsScanTunnelVerdict` 断言 `tunnel_ok=true` / `tunnel_kind=ok` / `tunnel_error=""` / `tunnel_probed_at` 非空 |
| 2 | 冲突保护：fresh 结论不被更旧或未知的 reported 覆盖 | `TestReportHandler_FreshArchiveBlocksOppositeScanVerdict`（库里 2 分钟前 `true`，上报 `false`，断言仍是 `true` 且 `tunnel_probed_at` 未被刷新）；`scanarchive_test.go` `TestMergeScanTunnel_FreshOppositeVerdictIsNotOverwritten` / `_UnknownKeepsFreshArchive` |
| 3 | 探测失败不写 `tunnel_ok=false`（区分不支持与没探到） | `TestReportHandler_UnknownScanVerdictDoesNotWriteFalse`（上报 `kind=unknown` → 库里 `TunnelOK` 仍为 NULL，只有 kind/error/probed_at）；`TestAttachTunnelVerdict_ThreeState` 的 unknown 用例断言 `TunnelOK == nil`；`TestMergeScanTunnel_UnknownWritesKindOnStaleArchive` 断言 `upd` 里没有 `tunnel_ok` 键 |
| 4 | 单测覆盖写入门槛/冲突保护/失败不落 false；漏斗增 `tunnel_probed`/`tunnel_ok` | 上述 8+3+4 条用例；`TestFunnelTunnelCountersAreRoundDelta` 断言 `snap.TunnelProbed == 本轮累计` 且 `0 < TunnelOK <= TunnelProbed`；`TestAttachTunnelVerdict_SkipsHTTPStyleProtocols`（http 不探、不进分母）与 `_DisabledByZeroTimeout`（配置关闭时字段全缺席） |

## 验证命令与输出

```
cd free-proxy-scanner && go test ./internal/scanner/validator/... ./pkg/api/... -count=1
  ok  .../internal/scanner/validator  56.8s            ok  .../pkg/api  0.068s
cd ../free-proxy-hunter-api-server && go test ./internal/handler/... -count=1
  ok  .../internal/handler  10.25s
cd .. && bash scripts/arch-check.sh --strict
  ✅ 无违规。   （report.go 400 行、handler 生产文件 15/15 未破、scanner 生产文件 15/15 未破）
```

全量（非只跑 validate 指定包）：

```
go test ./internal/scanner/... ./pkg/api/...      → 全部 ok（scanner 46.7s / validator 57.0s / probe 18.1s …）
go test ./internal/probe/... ./internal/handler/... → 全部 ok（check 0.127s）
```

## 关键决策

1. **http 系不探**。`liveness` 的 `callTimeoutFor` 对非 socks 协议直接报错，该错误会被 `classifyTunnelErr`
   归成 `unknown`——硬探 http 等于每条都产出一次「没结论」，既白耗预算又把 `tunnel_kind` 搅脏。
   scanner 侧用 `liveness.TunnelCapableProtocols` 做集合判定（不在 scanner 里再抄一份协议表）。
2. **冲突窗口用 30 分钟**（`model.TunnelProbeFreshness`），不是固定代理档的 2h。任务描述里写的「≤2h」
   与「与固定代理派发门一致」两个口径互相冲突，这里跟 `probe/check/poolcheck.go` 既有的隧道写回
   （30 分钟）对齐，理由是同一个字段 `tunnel_probed_at` 的解释权在隧道判据这一侧。
3. **`tunnel_ok` 三态而非布尔**。库里 NULL 表示「没探过」，如果上报的 unknown 折成 false，
   会让一次「没跑」覆盖上一轮实测——这是验收 #3 的核心。
4. **探针方法放在 `ip_scanner_funnel.go`**：`internal/scanner` 生产文件已 15/15 顶格，不能新增文件；
   与漏斗计数同处也便于对照 `tunnel_probed` 与 `tunnel_ok`。

## 遗留风险

- 探针串行于单候选，最坏 +3s/条。每轮只对通过完整准入的数十条生效，量级上可忽略；出问题用
  `scan.tunnel_probe_timeout: 0` 一键关。
- 30 分钟窗口内，真实的能力翻转（原本能隧道、后来不行）不会被扫描侧结论覆盖，要等 prober 那一路
  或窗口过期。被挡的次数打了日志 `隧道档案保留库里更新结论`，可据此调窗口。
- 未部署 prod，因此「池子里 tunnel 档实际涨了多少」尚无实测数字；T5 的端到端测量会给出。
