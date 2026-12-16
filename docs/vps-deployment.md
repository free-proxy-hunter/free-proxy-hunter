# 生产部署（vps-lax）

> **本服务的 prod 环境只有一台：洛杉矶 `vps-lax`（`192.238.245.22`）。**
> 2026-12-16 曾发生过一次真实生产事故：整站（api-server + MySQL + 前端）被错放到
> 阿里云 `aigchub-001` 上，抢占了 `fph.zhaixingren.cn:8443` 公网入口。该部署已于
> 同日全量拆除（systemd 单元、docker 容器、`/opt/fph`、安全组 8443 放行、DNS
> 记录全部清理）。**`aigchub-001` 是承载几十个既有站点的业务机，永远不得再部署
> 本服务**；`scripts/deploy-vps.sh` 已加主机白名单，`VPS_HOST` 不是 `vps-lax`
> 会直接退出且不发 SSH（见 §7）。

本文记录 free-proxy-hunter 整站部署到**国外 VPS**（`vps-lax`，洛杉矶
`192.238.245.22`）的形态、步骤与红线。与 `distributed-scanning.md` 的
「扫描节点跨机部署」是两回事：**这里部署的是应用本体（控制台 + API + 数据库），
不部署 scanner**。

## 1. 访问入口

| 入口 | 地址 |
|---|---|
| 控制台（前端） | `http://192.238.245.22:18080/` |
| API（经 nginx 反代） | `http://192.238.245.22:18080/api/...` |
| 健康检查 | `http://192.238.245.22:18080/health` |

> **不走 80/443**：该机上 80/443 是 `*.myaigchub.cn` 的 TLS 主站（nginx 走
> `proxy_protocol`，admin/agent-email/sso 三个站点），改动会影响别的业务。
> 本应用统一在 **18080** 独立 `server` 块里，互不干扰。
>
> 当前形态按「公网 IP + 高位端口、不开 TLS」部署。明文 HTTP 下登录 token
> 走明文传输，**仅适合自用**；对外分享前应套 TLS（见 §5）。
>
> **没有带域名的高位端口入口**。历史上一度存在 `https://fph.zhaixingren.cn:8443`
> （aigchub-001 上 api-server 直出 HTTPS、无反向代理），已在 2026-12-16 拆除，
> 不要按照记忆或旧文档去连它。

## 2. 运行时布局

```
浏览器 ──http 18080──► nginx（server_name _）
                          ├─ location /        → /opt/fph/web（vite 构建的静态站）
                          ├─ location /api/    → 127.0.0.1:53361 (api-server)
                          └─ location /health  → 127.0.0.1:53361
                                                     │
                                   api-server（systemd fph-api，:53361）
                                                     │
                                         MySQL 8.0（127.0.0.1:3306，库 free_proxy_hunter）
```

- **数据库**：VPS 本地 MySQL，只监听回环。库从本机 K8s MySQL
  (`local-server-002:30306`) 一次性导出导入，当前约 4.4 万代理 / 83MB。
  内存压到 `innodb_buffer_pool_size=256M`（1 核 1.9G 小机器）。
- **api-server**：`/opt/fph/api-server/api-server`，配置
  `/opt/fph/api-server/configs/config.yaml`（含独立随机 `jwt_secret`）。
  systemd 单元 `fph-api`，`Restart=always`、`MemoryMax=700M`，开机自启。
- **前端**：`/opt/fph/web`，nginx 直接托管；SPA 路由回退到 `index.html`。

### 隧道网关默认关闭

`configs/config.yaml` 中 `gateway.enabled=false`、`prober.enabled=false`。
原因：模板里的 53363/53364 若网关监听 `0.0.0.0`，等于把免费代理池白送公网；
且 1 核机器带不动 40 并发复验。要开启见 §5。

## 3. 部署 / 更新

仓库内 `scripts/deploy-vps.sh` 封装了「本地构建 → 分发 → 远端安装 → 健康检查」：

```bash
scripts/deploy-vps.sh              # api-server + 前端 全量
scripts/deploy-vps.sh --web-only   # 只更新前端
scripts/deploy-vps.sh --api-only   # 只更新 api-server 二进制
scripts/deploy-vps.sh --dump-db    # 额外用本机 MySQL 覆盖远端库（谨慎！）
```

脚本假设远端已完成**首次装机**（见 §4），只负责日常迭代。

## 4. 首次装机（一次性）

1. `sudo apt install -y mysql-server`；`/etc/mysql/mysql.conf.d/zz-fph.cnf`
   写入 `innodb_buffer_pool_size=256M`、`performance_schema=OFF`、
   `skip-name-resolve=1` 后重启。
2. 建库与账号：
   ```sql
   CREATE DATABASE free_proxy_hunter CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
   CREATE USER 'fph'@'127.0.0.1' IDENTIFIED BY '<password>';
   GRANT ALL PRIVILEGES ON free_proxy_hunter.* TO 'fph'@'127.0.0.1';
   ```
3. 导入本机库：`mysqldump ... | gzip | zcat | sudo mysql free_proxy_hunter`。
4. `sudo useradd -r ... fph`；`/opt/fph/{api-server/configs,web,logs}`。
5. 写 `/opt/fph/api-server/configs/config.yaml`（`database.host=127.0.0.1`、
   `gateway.enabled=false`、随机 `auth.jwt_secret`）。
6. systemd 单元 `fph-api`（见 §2 的 Restart/MemoryMax）。
7. nginx `sites-available/fph-18080.conf` 监听 18080，`ufw allow 18080/tcp`。

## 5. 可选增强

- **开 TLS**：现有 `*.myaigchub.cn` 通配证书；另加一个域名（如
  `fph.myaigchub.cn`）在 443 的 stream 分流里多接一个回环 TLS 端口即可，
  与现有 SNI 分流机制一致。
- **开隧道网关**：`gateway.enabled=true` + 在 upstream 拨号处绑定 VPS 公网
  源地址，再开 53363/53364；否则请勿开启（会把代理池裸奔到公网）。
- **GeoIP**：放 DB-IP City Lite 的 `.mmdb` 到 VPS，填 `geoip.db_path`。

## 6. 红线（继承 scanner 的约束）

vps-lax 在 `scripts/scanner-supervisor.sh` 的 `PROD_HOSTS_RE`、
`scripts/arch-check.sh` 的 `PROD` 黑名单里——**它不能跑 scanner**（对公网
4.4 万候选并发拨号会伤及该机公网声誉/备案）。本文部署的应用本体不受此限，
但**不要把 scanner 进程搬上这台机**。

## 7. 生产环境唯一性（2026-12-16 事故纪）

**事故**：2026-12-14，整站（api-server + 容器 MySQL + 前端静态）被部署到了
阿里云 `aigchub-001`（乌兰察布，公网 `8.130.35.126`），并以
`https://fph.zhaixingren.cn:8443` 对外。那台机同时承载几十个站点（nginx 80/443
上的 `*.aigchub.vip` / `*.myaigchub.cn` / `*.zhaixingren.cn` 业务）与一堆业务
容器；FPH 在其上属于「挤占生产机资源 + 占用公网入口 + 埋下扫描误伤/备案风险」
三重事故。找到时的实证：`fph-api` systemd 单元、`fph-mysql` 容器、`/opt/fph`
（340M 库数据）、8443 安全组放行、`fph` A 记录指向 8.130.35.126。

**处置（2026-12-16，已全部完成并复核）**：

| 对象 | 处置 | 复核结果 |
|---|---|---|
| `fph-api.service` | stop + disable + 删 unit + `daemon-reload` | `list-unit-files \| grep fph` = 0 |
| `fph-mysql` 容器 | stop + rm | `docker ps -a \| grep fph` = 0 |
| `/opt/fph` | `rm -rf`（库里 43850 条代理先 dump 到本机留档） | 目录不存在 |
| 安全组 8443 放行 | `RevokeSecurityGroup`（规则 `sgr-0jl65vi5w5gyc1950ma8`） | 8443 规则 0 条 |
| DNS `fph.zhaixingren.cn` | `alidns DeleteDomainRecord`（`2132475038803864576`） | 显式记录已删；名字仍会经 zone 里的通配 `* → 8.130.35.126`（服务于 `www`/`origin-*` 等既有站点，**不能删**）解析到该机，但 8443 端口已无监听且安全组已撤，外网实测不可达 |

**现行纪律**：

- **prod 唯一**：`vps-lax` 一台。`scripts/deploy-vps.sh` 顶部 `ALLOWED_HOSTS='vps-lax'`，
  `VPS_HOST` 不匹配立即 exit 1（实测 `VPS_HOST=aigchub-001` → 拒绝，未发 SSH）。
- **aigchub-001 / aigchub-wg / landui-001 / leetcode-001 / local-server-00x**
  在 scanner 黑名单里（见 §6），业务部署同样不得落上去。
- 以后任何「找台机器先跑起来看看」的临时部署，一律先确认目标不在上述名单内；
  **宁可先在本机 53361/53362 联调，也不要碰既有业务机**。
