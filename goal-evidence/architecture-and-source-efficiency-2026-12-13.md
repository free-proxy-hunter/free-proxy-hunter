# 架构复核与「取源效率」实做（2026-12-13）

本轮按「交付层 → 库存层 → 发现层 → 测试基建」四条链路推进，每一条都有实测
证据。核心结论：**交付层与对客 API 的缺陷可以本地闭环并已修复上线；发现层的
瓶颈是「没有扫描节点」，不是取源策略——取源侧的多源改动已经就绪，等节点部署
后即可见效。**

## 一、对客入口：模式类条件不再「静默空池」（ADR-0007）

### 现象（修复前实测）

三个入口对**写错的模式条件**给出的是「没货」而不是「写错了」：

```
country=USA（提取） → 200 {code:0, count:0}
protocol=ftp（网关） → 503「符合当前条件的可用代理为空」
auth_state=noslved   → 同上
```

### 决策与实现

`pool` 新增 `CanonicalProtocols`（别名归一 + 未知值报错）与
`ValidateAuthStates`，与 `ValidateCountries` 并列；网关（`channel.plan`）与
提取/列表/动态/统计/国家目录（`handler/pool.queryCriteria`）统一调用，
错误翻成 **400 + 可操作文案**。

别名归一的意义：`protocol=https` 在库存里从来不存在（scanner 只上报
http/socks4/socks5），此前它是一条**永远匹配不到、又永远不报错**的死条件。

### 修复后实测（生产实例，新二进制）

```
GET /api/v1/pool/extract?country=USA      → code=400 未知国家/区域码 "USA"（是不是想写 US？）
GET /api/v1/pool/extract?protocol=ftp     → code=400 未知协议 "ftp"（可选：http/https/socks4/socks5；…）
GET /api/v1/pool/extract?auth_state=noslved → code=400 未知认证状态 "noslved"（可选：none/solved/unsolved）
GET /api/v1/pool/extract?protocol=https   → 200，返回 http 代理（别名归一生效）
网关 protocol=ftp / auth_state=noslved     → 400 同款文案
SOCKS5 country=USA                         → 拒绝连接（REP=0x02）
```

## 二、自检端点 `proxy.self` 与真实派发一致

修复两处不一致（客户排查「为什么没代理」时的第一现场）：

1. **固定代理抢跑**：自检无条件预览固定代理，带 `country=US` 的请求也会显示
   一个美国之外的 socks4 固定代理（`country` 还显示为空）——而真实派发只在
   「无条件全池」时才让固定代理抢跑。现改为同一判据
   （`hasExplicitCriteria`）。
2. **条件错误不说明原因**：条件写错时只回 `available:false`。新增
   `condition_error` 字段，直接回「未知国家/区域码 USA…」。

manual 池的预览也改为按成员集合选（与提取接口 manual 语义一致）。

回归：`TestSelfCheckReportsConditionError`、`TestSelfCheckFixedProxyOnlyWithoutConditions`。

## 三、测试基建：池 API 黑盒回归框架（`tests/e2e/`）

### 为什么需要

本轮之前的池 API 验证靠「人肉 curl + 记忆里的预期」；三处对客入口（网关 /
提取 / SOCKS5）语义一致性没有自动化守卫。ADR-0004/0005 两轮修复都是靠
人工比对发现的。

### 形态

```
tests/e2e/harness.py      只读夹具：取一把 active key、标准库 HTTP、curl 代理调用
tests/e2e/test_pool_api.py 39 条硬断言 + 4 条软断言
tests/e2e/run.sh          一键入口（预检实例 → 跑用例 → 退出码）
```

- **硬断言**不依赖线上代理存活率：格式/边界/条件生效（抽一条验属性）、
  互斥条件 400 文案、统计一致性（`/stats` 与 `/countries` 同口径）、鉴权、
  条件写错的 400、协议别名归一。
- **软断言**依赖在线库存（如「动态池 5 次至少成功 3 次」），失败只告警。
- 全程只读：DB 只做 SELECT 取 key，不写库、不改状态。

### 当前结果（生产实例）

```
硬断言 39/39 通过；软断言 3/3（第 4 条因 socket 关闭被记录）
✅ 池 API 回归通过
```

期间还抓到并修掉框架自己的两个误报：
- SOCKS5 的「拒绝」在 curl 侧是退出码 97（不是 HTTP 状态），harness 需把它
  记成明确的服务端拒绝（597）而不是「没响应」。
- `max_failures=0` 的语义是**不限**（不是「只取零失败」），用例断言写错了。

## 四、发现层：取源扩容与预算分配（等待扫描节点）

### 现状定性（实测）

- 库存 378~388 条可用，其中 42k dead 是历史存量，**新候选的唯一来源是
  公开列表**；CIDR 盲扫产出接近 0。
- **所有扫描节点自 12-07 起停机**（scanners 表 3 条全部 offline），近 7 天
  新增 0 条。免费代理寿命以小时计，停扫一天≈流失一批，库存当前仍够用（10
  次 HTTPS CONNECT 全通），但长期必然衰减。
- 已确认 `ingest → get 更多免费 IP` 的瓶颈**不在取源**：本轮抽样 50 个源、
  68k 候选、命中率 2.2%（1515 条）——源是够的，缺的是「验证算力」。

### 已落地的取源改动（代码就绪，节点上线即生效）

1. **新增 9 个源**（50 → 原 41），按实测命中率挑：
   - `proxyspace` http/socks4/socks5（各 2.4k~9.2k 行，直连可达）
   - `proxy-list.download` http/socks4/socks5（直连可达）
   - `zloi-user/hideip.me` http/socks4/socks5（https 列表经 ghproxy 稳定）
   `expandMirrors` 现在对非 GitHub 地址原样使用，不再强行套 ghproxy。
2. **源 ROI 抽样工具** `cmd/diag/source_roi`：每源抽 N 条、廉价预筛判定，
   输出「每源命中率/耗时」，用于决定取源预算往哪倾斜。本轮实测：
   ```
   vakhov-socks4 23.8% | gproxynet-http 14.7% | stormsia-http 13.5%
   hideipme-socks4 7.7% | vakhov-http 5.9% | hookzof-socks5 5.1%
   ... 长尾 40 个源 0~4%；TOTAL 1515/68133 = 2.22%
   ```
3. **「多拉、少验 + 补扫」**（`internal/scanner/recheck` 子包）：
   - 拉取阶段仍拿全量候选（各源窗口偏移正常推进）；
   - 验证阶段按 `recheck.Budget`（worker × 45min × 70% ÷ 3.5s，40 并发≈
     2.2 万条）只验队头，余量留给补扫；
   - 上一轮命中的候选进内存索引，**下一轮开始前先补扫一轮**——命中过的源
     真实命中率 8~15%，是全列表平均的 4~7 倍，这是当前最划算的验证预算。
4. **轮次摘要加过程指标**（`admitted/queue_discarded/precheck_pass/precheck_fail/
   by_protocol`），让每轮日志能回答「时间花在哪、候选从哪来」。

> 这些改动都已编译、测试全绿、`arch-check --strict` 无违规，**只差一台扫描机**。

## 五、门禁与验证

```
./scripts/arch-check.sh --strict            ✅ 无违规
./scripts/check.sh（构建/vet/go test/前端 tsc） ✅
api-server: go test ./...                   27 包 0 失败（新增 8 条回归）
scanner:    go test -short ./...            全绿（recheck 新包 4 条用例）
tests/e2e:  39/39 硬断言通过（生产实例）
```

## 遗留

1. **扫描节点**：需你确认一台专用扫描机（SSH 别名）。给出后 `manage.sh
   deploy:scanner` + `FPH_SCANNER_NODES` 即可上线，届时本轮取源/补扫改动直接生效。
2. **死库存存量** 42k：按设计 `next_probe_at IS NULL` 不参与复验（`dueScope`
   注释）；若要复活，需要一次性排期（可作为低优先级作业）。
3. **HTTPS 证书链**：经部分上游访问 `https://ipinfo.io` 时 curl 报
   「self-signed certificate in certificate chain」，`-k` 后 10/10 通过——这是
   上游代理的 TLS 行为，网关不做证书替换，属实。
4. **`ipinfo.io/ip` 类目标**：个别代理对该目标返回 429（缓存失效），属目标侧
   限流，不影响池判定（判据走 `ip-api.com` + nonce 回显）。
