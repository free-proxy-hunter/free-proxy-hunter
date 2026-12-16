# free-proxy-hunter

免费代理的**发现 → 验证 → 存库 → 对外服务**全链路。

产品核心是**动态隧道代理**：客户端把一个网关当作普通 HTTP/SOCKS5 代理使用，
网关每次请求（或每个会话）从池里实时选一个真实代理，把流量隧道过去。

## 仓库结构（多仓库 monorepo）

本仓库是多仓库的**装配层**，各子系统是独立 git 仓库（`git submodule`）：

| 子仓库 | 职责 | 入口 |
|---|---|---|
| `free-proxy-scanner/` | 扫描公网找代理、按协议准入验证、上报库存 | 扫描器进程 |
| `free-proxy-hunter-api-server/` | 库存管理 + **动态隧道网关** + 对外 API + 计费 | `:53361` (API) / `:53363` (HTTP 网关) / `:53364` (SOCKS5) |
| `free-proxy-hunter-webpage/` | 管理控制台 | `:53362` |
| `goat-server/` | 靶场（真假代理验证对照） | — |
| `dynamic-proxy-server/` | 早期的独立动态代理（已被 api-server 内置网关取代，保留作对照） | — |

本仓库自身只放：部署脚本（`start.sh` / `manage.sh` / `ecosystem.config.js`）、
运维脚本（`scripts/`，含 `scripts/legacy/` 早期手写调试工具）、
跨仓库文档（`docs/`）、验证记录（`goal-evidence/`）。

三个脚本的路径都由**脚本自身位置**推导（`$(dirname ...)` / `__dirname`），
换机器或换目录不用改；`logs/`、`*.out`、本地数据快照均已 gitignore。
**本机进程托管唯一走 pm2**（`ecosystem.config.js` 是唯一配置来源），
`start.sh` 只做「构建缺失二进制 + `pm2 startOrReload`」，不再用 nohup/pid 文件
（见 `docs/adr/0006-process-supervision-one-way.md`）。

### api-server 内部模块划分

见 `free-proxy-hunter-api-server/internal/`：

```
upstream/       协议握手（HTTP CONNECT / SOCKS4a / SOCKS5）+ 半关闭安全转发
channel/        渠道代理（对外交付入口：HTTP / SOCKS5 / 提取）
  access/       并发准入
  credential/   凭据校验与账户快照
  session/      粘性会话租约
  health/       上游健康记忆（hot-skip）
  fee/          扣费适配
pool/           唯一的「条件 → SQL」翻译 + 条件合并（交集）+ 选池
                （filter/conditions/resolver/picker/fixedproxy/poolcache）
probe/          探活（唯一模块，见 docs/ARCHITECTURE-MAP.md §十九）
  availability/ 纯规则：判死/复活/评分/退避（零依赖）
  check/        复验结果写回（唯一）
  verifier/     真假判据（nonce 回显 + 通用目标可达）
  batch/        批量探测（唯一并发骨架）
  scheduler/    周期调度
fixedproxy/     客户托管固定代理（独立表 + 优先派发 + 按天计费）
worker/         周期作业（复验调度、进出池规则、保留期清理等）
```

scanner 侧（`free-proxy-scanner/internal/scanner/`）的发现策略：

```
recheck/        补扫：上一轮命中候选的索引与验证预算（命中率 8~15%）
source/         公开列表源（50 个，含 proxyspace / proxy-list.download / hideip.me）
validator/      发现准入（唯一判据：能不能当通用代理用）
```

> 目录名与 `docs/ARCHITECTURE.md` §7 落位表一一对应；`gateway/`、`poolcheck/`、
> `proxytest/` 是 2026-12-04 前的旧名，已分别改为 `channel/` 与 `probe/{check,verifier}`。

## 快速开始

```bash
./manage.sh build          # 构建 api-server / scanner（前端装依赖）
./start.sh                 # 启动本机服务（api-server / 前端）+ 巡检远程扫描节点
./manage.sh status         # 查看本机 pm2 进程 + 远程扫描节点状态
./manage.sh health         # 健康巡检（api-server + 远程扫描节点 + 本机无 scanner 进程）
./manage.sh deploy:scanner # 构建扫描器并分发到远程节点、重启远端单元
./manage.sh publish:scanner # 交叉编译四平台二进制到 api-server 下载目录（控制台一键接入用）
```

> **🚫 严禁把 scanner 部署到生产服务器（2026-12-08 事故，红线）**。扫描是对
> 公网约 4.4 万候选的并发拨号，会对生产机的公网声誉/云厂商风控/备案造成真实
> 封禁风险。曾误在一台承载业务的生产机上跑了约 2h38m，已全部停止清除。
> 主机黑名单只在 `scripts/scanner-supervisor.sh` 的 `PROD_HOSTS_RE` 维护，
> `deploy/once/check/stop` 命中即 REFUSED、连 SSH 都不发；门禁 §14d 拦截回潮。
>
> **🚫 严禁把本服务部署到 `vps-lax` 以外的主机（2026-12-16 事故，红线）**：
> 本服务的 prod 只有一台，洛杉矶 `vps-lax`（`192.238.245.22:18080`）。事故经过：
> 一次生产事故曾把整站（api-server + 容器 MySQL + 前端）错放到阿里云既有业务机，
> 抢占了 `fph.zhaixingren.cn:8443` 公网入口——那台机承载几十个站点与业务容器。
> 该部署已全量拆除（systemd/容器/目录/安全组/DNS），详见 `docs/vps-deployment.md` §7。
> `scripts/deploy-vps.sh` 顶部的白名单 `ALLOWED_HOSTS` 只放行 prod 那一台，
> 其它目标一律禁止、直接 exit 1 且不发 SSH；门禁 §14e 拦截回潮；aigchub-001 严禁再部署。
>
> **本机也不运行 scanner**。放在家宽后面会吃满路由器 NAT 表、本机内存与出口
> 带宽（历史上两次整机 TCP 卡死都源于此），本机 `proxy-scan-guard` 也会在
> SYN-SENT>800 时直接杀进程。扫描节点必须是**专门的、可接受扫描流量的扫描机**，
> 由远端 systemd（`Restart=always`）常驻；本仓库只负责「本地构建、远程分发、
> 跨机巡检」。**默认不配置任何节点**，未设 `FPH_SCANNER_NODES` 时不外发扫描。
> 详见 `docs/ARCHITECTURE-MAP.md` §二十·13。

```bash
scripts/scanner-supervisor.sh status|check|once|start|stop|deploy [节点名]
```

启用节点时用 `FPH_SCANNER_NODES` 显式声明（默认空），格式
`名字|SSH 主机|systemd 单元|远端健康地址|安装目录`，主机必须是专用扫描机。

## 使用隧道代理

```bash
KEY=<your-api-key>

# 上线前自检（返回分配的出口 IP、余额、鉴权结果）
curl -x "http://$KEY@127.0.0.1:53363" http://proxy.self/

# 每次请求换 IP（HTTPS / CONNECT）
curl -k -x "http://$KEY@127.0.0.1:53363" https://example.com/

# 同一 IP 保持 5 分钟（登录 / 分页）
curl -k -x "http://$KEY:session=job-1@127.0.0.1:53363" https://example.com/

# 按条件筛选（写在密码位）
curl -k -x "http://$KEY:country=CN&protocol=socks5@127.0.0.1:53363" https://example.com/

# SOCKS5 入口（同一套条件语法）
curl -k -x "socks5h://$KEY:country=CN@127.0.0.1:53364" https://example.com/
```

**注意**：条件必须写在**代理 URL 的密码位**或 `X-Proxy-*` 请求头；
挂在目标 URL 的 query（`https://target?a=1&country=US`）**不会**被当成选池条件。

## 文档与回归

- `docs/` — 架构与历史计划（规则是 `ARCHITECTURE.md`，决策在 `docs/adr/`）
- `goal-evidence/` — 每轮改动的实测证据（推荐先看 `tunnel-gateway-audit-2026-11-29.md`）
- `tests/e2e/` — 对客池 API 黑盒回归：`tests/e2e/run.sh`（改 pool/channel 后必跑）
