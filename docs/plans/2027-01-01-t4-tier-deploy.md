# T4 部署计划：档位派发上线 + 固定代理派发门（三处缺陷）

日期：2027-01-01（T4）
前置：[2027-01-01-availability-tiers.md](2027-01-01-availability-tiers.md)

## 目标

把 T3 的档位派发部署到 vps-lax，并在网关侧做端到端验证，附可执行回滚。

## 部署前实测发现的两个阻塞缺陷（本次必须先修）

部署前用 20 轮网关 CONNECT 探测，**首发成功 0/20**，全部停在
`curl: (60) SSL certificate problem: self-signed certificate in certificate chain`。
5 次连续请求抓 `X-Proxy-IP` 响应头，**全部是同一对上游**：
`199.116.114.11:4145 socks4`。查库：

- `proxies` 里该 IP 的 socks4 记录 `status=dead`、`consecutive_failures=3`、
  `tunnel_ok=0`、`tunnel_kind=failed-chain`（socks5 同 IP 记录也是 dead）；
- `fixed_proxies` 里有 `id=9, key_id=2, user_id=1, state=active` 指向同一地址，
  且 `last_check_at = NULL`（**从未验证过**）。

也就是说：客户（user_id=1，正是唯一那个 active API key 的所属用户）名下挂了
一条**从未通过验证、库里已判死的固定代理**，网关 `pickNoSession` 第一优先级
无条件取它，把 100% 的客户流量都导向这条死代理。

两个独立缺陷：

1. **固定代理没有陈旧门**（缺陷 A）：`advancedproxy.Pool.Pick` 只按
   `state=active` 过滤。`model.FixedStatePending` 的注释写着
   「尚未验证（或验证结果过期）」，但代码里**没有任何地方**用这个语义——
   新建代理写 `pending`，客户手动 verify 成功后 `MarkResult` 改 `active`，
   之后**永久 active**。
2. **`MarkResult` 不写 `last_check_at`**（缺陷 B）：模型有 `LastCheckAt`
   字段，注释支撑「结果过期 → pending」，但写回语句只更新
   `state` / `last_check_error` / `last_latency_ms`。于是「过期」无从判断，
   缺陷 A 也就无法靠时间戳补救。

两个缺陷合起来意味着：**客户托管资产一旦验活一次，之后即使彻底死亡，
也会被无限期当作可用并且顶在全池最前面**。这比随机派发到死代理更糟——
它是确定性的、100% 的失败。

### 部署后第二次实测发现的第三个缺陷（真因）

上面两处修完、部署到 vps-lax 之后，网关端到端**仍然 0/20**，失败形态一字未变
（同一个上游 `199.116.114.11:4145`、同一条 SSL 证书错误）。继续挖：

用判据本身（`probe.Test`，8s 预算）在 VPS 上直接对这条上游跑一次：

```
alive=true  tunnel_ok=false
tunnel_err="[failed-chain] 证书内容无效（reason=1）：x509: certificate has expired
   or is not yet valid: current time 2027-01-01T13:29:23Z is after 2021-06-20T14:48:58Z"
```

也就是说 **判据自己早就给出了决定性结论**——这条上游是一个中间人伪隧道
（证书 2021-06-20 就过期了），它能把明文中转出去（所以 `Alive=true`），
但拿它打 HTTPS 必然失败。

而 `fixedproxy.Verifier` 只读 `res.Alive`：

```go
msg := util.TruncateBytes(res.Error, 255)
_ = store.MarkResult(fp, res.Alive, int(res.LatencyMS), msg)   // 旧实现
```

于是外包了三层（陈旧门、`last_check_at`、后台巡检）之后，这条资产仍被
巡检**亲自验成 active**（日志 `[fixed-proxy-verify] 本轮=1 通过=1`），
继续优先于整个扫描池派发。

**缺陷 C：固定代理的派发门槛漏掉了隧道能力。** 网关（`internal/channel`）
只跑 CONNECT/SOCKS 隧道，客户付费买的也是 HTTPS 出口，
所以「能被拿来打 HTTPS」不是加分项，而是**能否派发的必要条件**。
判据三步里前两步证明的只是明文中转，第三步（`verifyTunnelCapability`）
才是这条门槛，而派发侧从来没读它。

这条比 A/B 更值得记住：**判据早就知道，是消费侧没问**。修判据不会解决它，
必须修消费侧。

### 修复方案

#### 缺陷 C：派发门槛必须读隧道结论

`fixedproxy/verify.go` 新增纯函数 `dispatchableResult(res probe.Result) (bool, string)`：

| 判据结果 | 可派发 | 原因 |
|---|---|---|
| `Alive=false` | 否 | 照抄 `res.Error` |
| `Alive=true` 且 `TunnelOK != nil && !*TunnelOK` | 否 | 「不能建立可验证的 HTTPS 隧道」+ `TunnelErr` |
| `Alive=true` 且 `TunnelOK == nil`（探针没结论） | **是** | 空 |

第三行是刻意的：`TunnelOK=nil` 表示「没测出来」（超时/预算不足），
**不是**「不过」。一次没结论就摘客户资产，与「客户资产不判死」的既定语义冲突。

回归测试 `internal/fixedproxy/verify_test.go`：四个表驱动分支 +
两个端到端（隧道不可验证 → 置 broken；隧道没结论 → 保持 active）。

#### 缺陷 B：`MarkResult` 补写 `last_check_at`

`fixedproxy/store.go` 的 `MarkResult` 增加 `"last_check_at": time.Now()`。
这是数据基础，必须先补——否则任何荒废判定都没有时间基准。

#### 缺陷 A：`Pick` 增加陈旧门

`advancedproxy/pool.go` 的 `Pick` 在 `state=active` 之外增加：

```sql
AND last_check_at IS NOT NULL
AND last_check_at >= ? -- now - FixedProxyFreshness
```

新增常量 `model.FixedProxyFreshness = 2 * time.Hour`，理由：

- 固定代理是**客户资产**，判据比扫描池宽松（那侧是 30 分钟）；
- 2 小时意味着任一托管资产至少每 2 小时要被验证一次才能持续派发；
- 从未验证（`last_check_at IS NULL`）立即不派发——这正是 prod 那条的形态。

配套：**后台巡检**。当前 `fixedproxy.Verifier` 只被 HTTP handler 调用
（客户手动点验证），没有定时任务，所以「每 2 小时验证一次」没有执行者。
在 `cmd/server` 的 bootstrap 里加一个固定代理巡检 worker：
对 `state IN (active, pending)` 且（`last_check_at IS NULL` 或已过
`FixedProxyFreshness`）的记录，按批跑 `Verifier.Verify`。

不选「放宽到只看 last_check_error 非空」：那会把「验证失败过但客户已修好、
还没重新验证」的资产永久卡在 broken，与「客户资产不自动删除」的既定语义冲突。
用时间戳做荒废判定，语义最直白：**多久没验证过就不能再派发**。

### 与档位派发的关系

档位派发（T3）解决**扫描池**内部该发给谁；固定代理是**另一条取池路径**
（`pickNoSession` 第一优先级，在选池之前），档位根本走不到。两条路径都要
有「真实可用」的门，本次一起补。

## 部署与结果（已执行）

### 实际执行的步骤

```bash
# 1) 回滚锚点（部署前，二进制 md5 与线上运行值一致）
ssh vps-lax 'sudo -n cp -a /opt/fph/api-server/api-server \
                /root/fph-deploy-backup/api-server.pre-tier-20270101 &&
              sudo -n md5sum /opt/fph/api-server/api-server'
#   → 17495f69e8546f0688a9c6905a018206

# 2) 本机构建 linux/amd64 静态二进制
cd free-proxy-hunter-api-server
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /tmp/api-server-tier2 ./cmd/server

# 3) 上传 + 安装 + 重启
scp /tmp/api-server-tier2 vps-lax:/tmp/
ssh vps-lax 'sudo -n install -m755 /tmp/api-server-tier2 /opt/fph/api-server/api-server
             sudo -n systemctl restart fph-api
             sleep 6 && sudo -n systemctl is-active fph-api'

# 4) 健康检查（本机监听，不经 nginx）
ssh vps-lax 'curl -s -m5 http://127.0.0.1:53361/health'   # → {"status":"ok"}
```

部署后的线上二进制 md5：`42d512dd001890ba4ca62a05fe0ddf3d`
（中间还部署过一版只含陈旧门的 `28c52b4f...`，被后续版本覆盖）。

### 数据迁移：把旧口径得出的结论作废

缺陷 C 修复改的是**判据的消费方式**，库里那条 `state=active` 是旧口径
（只看 `Alive`）得出的结论。巡检不会立刻重验它——它的
`last_check_at` 还在 2 小时窗口内。所以部署后必须显式作废一次：

```bash
# 把「结论作废 / 待复验」，等同于从未验证
mysql free_proxy_hunter -e "update fixed_proxies set last_check_at=NULL where id=9"
ssh vps-lax 'sudo -n systemctl restart fph-api'   # 巡检启动即跑一轮
```

日志随即印证新口径生效：

```
13:23:53 [fixed-proxy-verify] 本轮=1 通过=1 失败=0   ← 旧版（只看 Alive）
13:32:02 [fixed-proxy-verify] 本轮=1 通过=0 失败=1   ← 新版（读隧道结论）
库内终态：state=broken, last_check_at=2027-01-01 13:32:02.793
```

### 端到端对比

脚本 `goal-evidence/2027-01-01-gateway-e2e.sh`（走 `127.0.0.1:53363` 网关、
同一 API Key、同一目标 `https://api.ipify.org/`）。原始输出见
`goal-evidence/2027-01-01-gateway-e2e-result.txt`。

| 版本 | 轮数 | 首发成功 | 成功率 |
|---|---|---|---|
| 部署前（旧二进制） | 20 | 0 | **0.0%** |
| 只含陈旧门（`28c52b4f`） | 20 | 0 | **0.0%** |
| 含隧道必要条件（`42d512dd`） | 20 + 30 + 20 | 19 + 22 + 18 = 59 | **84.3%** |
| 其中 HTTP 目标（`ip-api.com`） | 20 | 18 | 90.0%（2 个 429 是目标站限流） |

失败形态的变化最能说明问题：

- 部署前 20 轮**全部**是 `000`，`X-Proxy-IP` 恒为 `199.116.114.11:4145`，
  `curl: (60) SSL certificate problem`——**确定性**的死路。
- 部署后剩余失败是**随机抖动**（上游是免费扫描池，单次成功率本就 50~70%），
  连续 12 轮抓取失败样本时 0 次失败；30 轮那组 73.3% 属同批样本的正常波动。

### 部署后连续运行观察

部署时钟：`ActiveEnterTimestamp=2027-01-01 13:32:01 UTC`。复核时点为
`2027-01-01 13:48 UTC`（≈16 分钟），现场命令与输出：

```text
$ systemctl is-active fph-api                 → active
$ systemctl show fph-api -p NRestarts         → NRestarts=0
$ curl -s http://127.0.0.1:53361/health       → {"status":"ok"}
$ curl -s http://127.0.0.1:18080/health       → {"status":"ok"}
$ md5sum /opt/fph/api-server/api-server       → 42d512dd001890ba4ca62a05fe0ddf3d
$ journalctl -u fph-api --since "2027-01-01 13:15:00" | grep -c "panic:"   → 0
$ journalctl ... | grep -v "[GIN]" | grep -cE "ERROR|CRITICAL"            → 0
```

`grep -ciE "panic|ERROR"` 会得到 11 行，**逐行核对后全部是外部噪声**，不是
本次改动引入的告警：

- 9 行是 `[GIN] ... | 404 |` 的**互联网扫描请求**（`192.255.143.141`、`23.238.1.218`
  在探 `/api/v1/db/auth/password/reset/nuclei</script>...`、`onerror=alert(...)`），
  属公网 IP 的常规指纹/漏洞探测，部署前就一直在刷；
- 1 行是真上游失败：`上游 165.154.162.73:8888 失败(... 拒绝 CONNECT: 502)，换代理重试`——
  这正是**新加的重试链路在工作**（旧二进制在固定代理死路上是 `000` 直接失败，不重试）；
- 1 行是 `上报复验拒绝 16/16 条`：scanner 上报的候选被判据拒绝，属漏斗正常输出。

结论：应用级 panic / ERROR 计数为 0，无重启，健康检查双入口均 ok。

部署后 20 分钟（13:52 UTC）再跑一轮端到端复核，成功率未回落：

```text
$ bash /root/gateway-e2e.sh 5
api_key_len=52
rounds=5 target=https://api.ipify.org/ utc=2027-01-01T13:52:19Z
first_attempt_ok=5/5
pct_ok=100.0
per_round:200(0.405595) 200(4.183424) 200(3.098273) 200(0.733646) 200(2.903062)
```

## 回滚命令

```bash
ssh vps-lax '
  sudo -n install -m755 /root/fph-deploy-backup/api-server.pre-tier-20270101 \
       /opt/fph/api-server/api-server
  sudo -n systemctl restart fph-api
  sleep 4
  sudo -n systemctl is-active fph-api'
```

回滚后校验 md5 应回到 `17495f69e8546f0688a9c6905a018206`。

## 验收

1. `bash scripts/arch-check.sh --strict` 通过（连续 3 轮，T4 是 strict 门控）；
2. `go test ./... -count=1` 全量通过（新增 8 条回归测试）；
3. 网关端到端：同一脚本、同一目标、同一 Key，部署前 0/20 → 部署后 59/70（84.3%）；
4. 对比数据可复核：`goal-evidence/2027-01-01-gateway-e2e-result.txt`；
5. 线上连续运行无新告警：`systemctl is-active fph-api` = active、
   journalctl 无 panic / ERROR 级新增（复核记录见「部署后连续运行观察」段，
   部署后 16 分钟：`NRestarts=0`、panic 0、非 GIN 的 ERROR 0）。

## 回滚触发条件

- 健康检查失败；
- 网关端到端成功率**低于部署前**；
- journalctl 出现新 ERROR（panic / 反复重启）。

本次未触发回滚：健康检查 ok、成功率 0% → 84.3%、无新告警。

## 已知限制

1. prod 那条死固定代理**需要客户自己在控制台改或删**，本次修复只是让它
   `broken`（不再被派发），不会删除客户资产（既定语义）。实测已自动转
   `broken`，网关回落到扫描池档位派发。
2. 部署后仍有约 15% 的随机失败——那是**扫描池上游本身的质量**（免费代理
   单次成功率 50~70%），不是固定代理路径的缺陷。要压到付费级还需继续提升
   池质量（T1~T3 的档位派发已在做这件事）。
3. 隧道判据里的 `failed-chain` 是**决定性**结论，但也可能误伤「证书合法但
   中间设备做了 SNI 分流」的少数情况；这类出现时会在
   `last_check_error` 里明确写 `failed-chain` 与证书原因，便于追查。
