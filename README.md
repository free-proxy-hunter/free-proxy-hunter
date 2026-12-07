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
换机器或换目录不用改；`logs/`、`pids/`、`*.out`、本地数据快照均已 gitignore。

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
pool/           唯一的「条件 → SQL」翻译 + 选池（filter/picker/resolver）
probe/          探活（唯一模块，见 docs/ARCHITECTURE-MAP.md §十九）
  availability/ 纯规则：判死/复活/评分/退避（零依赖）
  check/        复验结果写回（唯一）
  verifier/     真假判据（nonce 回显 + 通用目标可达）
  batch/        批量探测（唯一并发骨架）
  scheduler/    周期调度
fixedproxy/     客户托管固定代理（独立表 + 优先派发 + 按天计费）
worker/         周期作业（复验调度、进出池规则、保留期清理等）
```

> 目录名与 `docs/ARCHITECTURE.md` §7 落位表一一对应；`gateway/`、`poolcheck/`、
> `proxytest/` 是 2026-12-04 前的旧名，已分别改为 `channel/` 与 `probe/{check,verifier}`。

## 快速开始

```bash
./manage.sh build     # 构建 api-server / scanner（前端依赖）
./start.sh            # 启动全部服务（pm2）+ scanner 监督器
./manage.sh status    # 查看状态
./manage.sh health    # 健康巡检（探测 api-server / scanner 端点）
```

> **扫描节点不由 pm2 托管**。2026-12-07 实测 pm2 v7 daemon 的 pid 状态污染会
> 反复停掉正常运行的 scanner（且波及同机其它项目），扫描节点改由
> `scripts/scanner-supervisor.sh` 独立监督（15s 轮询、pid 文件、优雅拉起）。
> 详见 `docs/ARCHITECTURE-MAP.md` §二十·12。

```bash
scripts/scanner-supervisor.sh start|stop|status|once
```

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

## 文档

- `docs/` — 架构与历史计划
- `goal-evidence/` — 每轮改动的实测证据（推荐先看 `tunnel-gateway-audit-2026-11-29.md`）
