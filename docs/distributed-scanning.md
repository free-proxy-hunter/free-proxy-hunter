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

> 上图里 scanner 的角色是**供给侧**（找新代理）；对已入库代理的周期复验由
> api-server 内置 prober 完成，不需要额外节点。两者的数据对照见
> `docs/proxy-pool-supply-vs-verification.md`。

- **api-server**：唯一的状态中心。扫描节点首次启动自动注册，服务端下发 token；
  之后节点每 30s 心跳上报 metrics，按需领取任务、上报验证通过的代理。
- **free-proxy-web**：控制台。`/api/v1/scanners`、`/api/v1/scan-tasks`、
  `/api/v1/proxies`、`/api/v1/dashboard/*` 提供集群与代理池视图。
- **scanner 节点**：无共享状态，可水平扩展。节点之间不通信，只与 api-server 通信。

## 2. 节点角色与「验证端」是谁

先分清两件事——这是最常见的误解来源：

- **供给端（scanner `scan`）**：去公网找**新**代理，验证后上报入库。这是唯一能把
  池子里的候选从「变死」拉回来的环节。
- **验证端（api-server 内置 prober）**：对**已入库**代理周期性复验、判死/复活。
  它一直随 api-server 跑，不需要额外部署；`proxy_checks` 的判定来源就是它
  （`source=api-prober`）。数据见 `docs/proxy-pool-supply-vs-verification.md`。

scanner 的 `keepalive` 子命令**不是独立的验证端**：它从同一条保活队列领取、逐条
RPC 给 api-server 判定，与内置 prober 同机部署时收益为零（判据只有一份，§10 锁死）。
把扫描器部署到与 api-server 同机的 VPS 上时，要的是 `scan` 的发现型产出，不是 keepalive。

一个 scanner 进程可以承担两种供给工作，用 flag 明确分工，避免所有节点做同一件事：

| 角色 | 启动参数 | 工作内容 |
|---|---|---|
| 发现型（默认推荐） | `scan --cidr-tasks=false` | 只拉 40 个公开列表源、验证候选。公开列表真实可用率约 3-6%，是当前唯一稳定产出的路径（**供给端**）。 |
| 任务型 | `scan --published-lists=false` | 只消费服务端下发的 CIDR 任务。适合出口 IP 多、带宽独立、愿意承担盲扫成本的节点。 |
| 混合型 | `scan` | 两者都做。任务队列长期非空时公开列表会被挤到任务间隙，不推荐。 |
| 保活型（可选，非必须） | `keepalive` | 领已入库代理的复验队列，判据仍走 api-server。**与 api-server 同机时不要部署**——内置 prober 已覆盖。 |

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

> **🚫 严禁把 scanner 部署到生产服务器（2026-12-08 事故，红线）**。扫描是
> 4.4 万候选的并发拨号，会对生产机的公网声誉/云厂商风控/备案造成真实封禁
> 风险。具体主机清单只在 `scripts/scanner-supervisor.sh` 的 `PROD_HOSTS_RE`
> 一处维护，`deploy/once/check/stop` 命中即 REFUSED、连 SSH 都不发。
> 曾误在一台承载业务的生产机上跑了约 2h38m，已全部停止清除。
>
> **本机也不运行 scanner**（api-server 在本机；家宽后面跑扫描会打满路由 NAT 表、
> 被 `proxy-scan-guard` 杀掉）。扫描节点必须是**专门的、可接受扫描流量的扫描机**，
> 以 `FPH_SCANNER_NODES` 显式声明后才启用——默认没有任何节点。
> 下面是「本地构建、远程部署」的流程；`./manage.sh deploy:scanner` 是它的封装。

### 4.0.1 唯一的生产主机豁免（vps-lax，2026-12-28）

有一条**凭显式开关**的例外：vps-lax（洛杉矶 VPS，只跑本项目 api-server + 前端，
不承载任何第三方业务）可以承载扫描节点。它不是「从黑名单里删掉」——vps-lax 及其
公网 IP 仍在 `PROD_HOSTS_RE` 里、`arch-check §14d` 会核对这一点；放行靠独立开关：

```bash
# 默认关闭。不设这个变量时，supervisor 对所有生产主机（含 vps-lax）一律 REFUSED。
export FPH_SCANNER_PROD_EXEMPT=vps-lax   # 唯一允许值
scripts/scanner-supervisor.sh status     # vps-lax 会显示为「OK（…，已豁免生产主机）」
```

- 豁免白名单硬编码（`EXEMPT_TARGETS="vps-lax 192.238.245.22"`）；写 `aigchub-001` 之类其它生产机**不会**被放行，`arch-check §14d` 也会对此报错。
- 若接口 `configs/config.yaml` 里放了 `/etc/fph-prod-host` 标记，图 4.1.5 的一键
  接入脚本会拒绝执行——需 `export FPH_ALLOW_SCAN_ON_PROD=1` 才能装（脚本自身也认
  受同一套「只有 vps-lax 例外」的语义）。
- 这台机器 1 vCPU / 2GB，同时跑 api-server，发现型并发必须从默认 40 下调。

### 4.1 编译（本机）与服务端起点

```bash
cd free-proxy-scanner
CGO_ENABLED=0 go build -trimpath -o free-proxy-scanner ./cmd/scanner
```

`CGO_ENABLED=0` 产出静态二进制，可直接拷到没有 Go 工具链的节点。

api-server 监听 `0.0.0.0:53361`；远程节点要能 reach 到它，推荐经 WireGuard
回连 `http://10.13.0.1:53361`（不把 API 暴露到公网）。

### 4.1.5 一键接入（推荐，免 scp / 免登录目标机的账号上下文）

控制台「扫描器管理」页点「一键接入节点」→ 选角色（发现型/任务型/混合型）与
分片 → 生成一条命令，把它**粘贴到任意一台专用扫描机**上执行：

```bash
curl -fsSL "https://<api-server>/api/v1/scanner/install.sh?token=<一次性令牌>&role=discovery&shard=0/3" | bash
```

它做四件事：按 `uname` 选平台下载二进制（`GET /api/v1/scanner/bin/<os>/<arch>/free-proxy-scanner`）、
写最小配置（`$HOME/.fph-scanner/config.yaml`）、用一次性令牌完成首次注册、前台启动。
节点自动归属于生成命令的控制台账号。

- 一次性令牌 30 分钟有效、**注册即作废**；已用令牌只在同一 `scanner_id` 的重复注册
  时回发原有长期 token（重启自愈），换节点一律 401。
- 长期 token 落到目标机的 `~/.free-proxy-hunter/config.yml`，之后重启不再需要接入命令。
- 二进制由 `scripts/publish-scanner.sh` 发布到 `server.bin_dir`（4 个平台静态编译）。
- 外网接入必须在 `configs/config.yaml` 设 `server.public_url`（否则命令里是内网 Host）。
- 脚本开头自检 `/etc/fph-prod-host` / `FPH_PROD_HOST`，命中即拒绝启动（红线在 §4 顶部）。

### 4.2 分发到远程节点（手工 / 批量更新）

```bash
# 推荐：一条命令完成 构建 → scp → rename → 重启远端单元
./manage.sh deploy:scanner            # 全部节点
./manage.sh deploy:scanner <节点名>              # 单个节点
```

手工等价步骤：

```bash
scp free-proxy-scanner <host>:/root/fph-node/free-proxy-scanner.new
ssh <host> "chmod +x /root/fph-node/free-proxy-scanner.new && \
            mv -f /root/fph-node/free-proxy-scanner.new /root/fph-node/free-proxy-scanner && \
            systemctl restart fph-scanner"
```

> 必须「写新文件再 `mv` 覆盖」：正在运行的进程持有旧 inode，直接 `scp` 覆盖会
> 得到 `Text file busy`。

### 4.3 首次注册与常驻（远端 systemd）

节点第一次启动带 `--api-server`，服务端下发 token 并写入远端
`$HOME/.free-proxy-hunter/config.yml`，之后可省略。远端用 systemd 常驻：

```ini
[Unit]
Description=Free Proxy Hunter scanner node (public-list discovery)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/root/fph-node
Environment=HOME=/root
ExecStart=/root/fph-node/free-proxy-scanner scan -c /root/fph-node/config.yaml \
  --api-server http://10.13.0.1:53361 --cidr-tasks=false --shard 0/1
Restart=always
RestartSec=10
KillSignal=SIGTERM
TimeoutStopSec=30
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
```

健康端点只监听节点回环（`scanner.health_port`，默认 2112，多实例需错开），
巡检从 001 经 WireGuard SSH 进去查 `curl 127.0.0.1:<port>/healthz`。

### 4.4 多节点 / 多实例

- **多主机**：每台各起一个单元，`--shard i/N` 按节点数切（见 §3）。每台都
  必须是**专用扫描机**，且要单独加进 `FPH_SCANNER_NODES`。
- **同一台跑多个实例**（仅用于验证分片或压满该机出口；同样只能是专用扫描机）：
  必须隔离 `HOME`，否则复用同一个 scanner ID：

```bash
mkdir -p /root/.fph-node2
cp -a /root/.free-proxy-hunter /root/.fph-node2/
# 独立配置，避免健康端口 2112 冲突
sed -i 's/^  health_port: .*/  health_port: 2113/' /root/.fph-node2/config.yaml
HOME=/root/.fph-node2 ./free-proxy-scanner scan \
  -c /root/.fph-node2/config.yaml --cidr-tasks=false --shard 1/2
```

节点清单里加一行 `名字|host|单元名|http://127.0.0.1:2113/healthz|安装目录`。

### 4.5 节点前置条件

- **必须有可直连公网的出口**。预筛要求扫描器能经代理请求回显站，并拿到一个
  “与自己不同的公网 IP”。出口被透明代理拦截、或节点本身无法出公网的，会在
  日志里表现为 `scanner_ip` 为空 / `precheck_pass=0` / `ports_open` 很高但
  `proxies_validated=0`，这类节点不会产生有效产出，不要部署。
- **并发按出口能力配置**。默认 40（`scan.published_list_concurrency`）。**家宽
  共享出口不要部署扫描节点**——100 并发会打出 1600+ SYN-SENT，打满路由 NAT 表
  （这是「本机不运行 scanner」的根因）；专线/独立带宽的扫描机按出口能力调。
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
