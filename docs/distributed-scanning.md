# 分布式扫描部署

本文说明 free-proxy-hunter 的分布式扫描架构、节点角色划分与部署步骤。

## 1. 架构

```
┌─────────────────────┐        ┌──────────────────────┐
│  api-server         │◄──────►│  MySQL               │
│  注册 / 任务 / 上报  │        │  proxies / scan_tasks│
└─────────┬───────────┘        └──────────────────────┘
          │  REST（注册、心跳、领任务、上报代理）
          │
   ┌──────┴───────┬──────────────┬──────────────┐
   ▼              ▼              ▼              ▼
scanner A      scanner B      scanner C     free-proxy-web
(discovery)    (discovery)    (task)        (控制台 53362)
   │              │              │
   └── 各自直连公网，验证公开列表 / CIDR 候选 ──┘
```

- **api-server**：唯一的状态中心。扫描节点首次启动自动注册，服务端下发 token；
  之后节点每 30s 心跳上报 metrics，按需领取任务、上报验证通过的代理。
- **free-proxy-web**：控制台。`/api/v1/scanners`、`/api/v1/scan-tasks`、
  `/api/v1/proxies`、`/api/v1/dashboard/*` 提供集群与代理池视图。
- **scanner 节点**：无共享状态，可水平扩展。节点之间不通信，只与 api-server 通信。

## 2. 节点角色

一个 scanner 进程可以承担两种工作，用 flag 明确分工，避免所有节点做同一件事：

| 角色 | 启动参数 | 工作内容 |
|---|---|---|
| 发现型（默认推荐） | `scan --cidr-tasks=false` | 只拉 40 个公开列表源、验证候选。公开列表真实可用率约 3-6%，是当前唯一稳定产出的路径。 |
| 任务型 | `scan --published-lists=false` | 只消费服务端下发的 CIDR 任务。适合出口 IP 多、带宽独立、愿意承担盲扫成本的节点。 |
| 混合型 | `scan` | 两者都做。任务队列长期非空时公开列表会被挤到任务间隙，不推荐。 |

## 3. 分片（多发现节点必配）

每个发现节点都会拉到同一份约 4.4 万条候选。不分片时 N 个节点重复验证同一批地址，
总吞吐和总产出都不会增加。用 `--shard i/N` 把候选按序号取模切片：

```bash
# 3 个发现节点
node0: scan --cidr-tasks=false --shard 0/3
node1: scan --cidr-tasks=false --shard 1/3
node2: scan --cidr-tasks=false --shard 2/3
```

- `i` 从 0 开始，必须满足 `0 <= i < N`；参数非法时进程直接退出，避免静默跑全量。
- 不传 `--shard` 等价于 `0/1`（全量），单节点部署不需要配置。
- 分片只影响公开列表路径，不影响 CIDR 任务（任务由服务端原子领取）。

## 4. 部署步骤

### 4.1 编译

```bash
cd free-proxy-scanner
CGO_ENABLED=0 go build -trimpath -o free-proxy-scanner ./cmd/scanner
```

`CGO_ENABLED=0` 产出静态二进制，可直接拷到没有 Go 工具链的节点。

### 4.2 首次注册

节点第一次启动需要指定 api-server；服务端会下发 token 并写入本地配置，
后续启动可以省略：

```bash
./free-proxy-scanner scan --api-server http://<api-server>:53361 --cidr-tasks=false
```

### 4.3 常驻（pm2 示例）

```bash
pm2 start ./free-proxy-scanner --name free-proxy-scanner \
  --cwd "$PWD" -- scan --cidr-tasks=false --shard 1/3
pm2 save
```

### 4.4 同一台机器跑多个客户端（验证分片 / 压满本机出口）

scanner 的节点身份和 token 存在 `$HOME/.free-proxy-hunter/config.yml`，同一台
机器上再起一个实例必须隔离 HOME，否则会复用同一个 scanner ID：

```bash
mkdir -p /home/me/.fph-node2
cp -a /home/me/.free-proxy-hunter /home/me/.fph-node2/
# 第二实例用独立配置，避免健康检查端口 2112 冲突
cp configs/config.yaml /home/me/.fph-node2/config.yaml
sed -i 's/^  id: .*/  id: test-scanner-02\n  health_port: 2113/' /home/me/.fph-node2/config.yaml

HOME=/home/me/.fph-node2 ./free-proxy-scanner scan \
  -c /home/me/.fph-node2/config.yaml --cidr-tasks=false --shard 1/2
```

两个实例共享同一个外部出口时，分片仍然有效（各自验证不同候选、上报后由
服务端按 ip:port 去重），但并不增加出口带宽；它主要用于验证分片逻辑或用
多进程压满本机拨号预算。

### 4.5 节点前置条件

- **必须有可直连公网的出口**。预筛要求扫描器能经代理请求回显站，并拿到一个
  “与自己不同的公网 IP”。出口被透明代理拦截、或节点本身无法出公网的，会在
  日志里表现为 `scanner_ip` 为空 / `precheck_pass=0` / `ports_open` 很高但
  `proxies_validated=0`，这类节点不会产生有效产出，不要部署。
- **并发按出口能力配置**。默认 40（`scan.published_list_concurrency`）。家宽
  共享出口上 100 并发会打出 1600+ SYN-SENT，可能触发本机 `proxy-scan-guard`
  杀进程；独立带宽节点可以调高。
- **出口 IP 不能被 NAT 成同一个**。如果节点与目标代理在同一个 NAT 后面，
  出口 IP 比对会失效。

## 5. 观测

```bash
# 节点列表（在线状态、心跳时间、最近一次心跳的累计指标）
# 每项带 ports_scanned / ips_scanned / proxies_validated / uptime_seconds，
# 控制台的「扫描器管理」页直接展示「已产出代理」「已扫描候选」两列。
curl -H "X-API-Key: <key>" http://<api-server>:53361/api/v1/scanners
curl -H "X-API-Key: <key>" http://<api-server>:53361/api/v1/scanners/stats

# 任务队列
curl -H "X-API-Key: <key>" http://<api-server>:53361/api/v1/scan-tasks

# 代理池
curl -H "X-API-Key: <key>" "http://<api-server>:53361/api/v1/proxies?status=available&page=1&page_size=20"
```

节点日志里每轮公开列表结束会打印一行摘要，重点字段：

| 字段 | 含义 |
|---|---|
| `scanner_ip` | 扫描器自身公网 IP。为空说明出口探测失败，整轮会 fail-fast 取消。 |
| `precheck_pass` / `precheck_fail` | 廉价出口预筛通过/失败数。pass 接近 0 且 `scanner_ip` 正常，通常意味着代理候选整体失效或回显站被墙。 |
| `found_proxies` | 完整准入通过、已上报的代理数。 |
| `elapsed` | 轮次耗时。3s 预筛超时 + 40 并发下，4.4 万候选约 1 小时。 |

## 6. 常见问题

- **进程被反复杀掉**：`proxy-scan-guard` 在 SYN-SENT > 800 或 TIME-WAIT > 15000
  时杀扫描进程，保护共享出口的 NAT 表。降低 `published_list_concurrency`，
  或给节点独立出口。
- **节点在但零产出**：先看 `scanner_ip` 是否为空，再看 `precheck_pass`。
  两者都正常但 `found_proxies=0`，检查节点出口是否被运营商/透明代理劫持
  （用 `curl` 经一个已知可用代理请求回显站验证）。
- **重复扫同一批候选**：多发现节点未配 `--shard`。按 3. 节切成互不重叠的分片。
