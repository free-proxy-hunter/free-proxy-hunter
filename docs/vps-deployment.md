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
| **主入口（域名 HTTPS）** | **`https://fph.zhaixingren.cn/`** |
| 控制台（前端，兼容入口） | `http://192.238.245.22:18080/` |
| API（经 nginx 反代） | `https://fph.zhaixingren.cn/api/...` 或 `http://192.238.245.22:18080/api/...` |
| 健康检查 | `https://fph.zhaixingren.cn/health` |
| **动态隧道网关（HTTP 代理）** | `http://<APIKEY>:<条件串>@192.238.245.22:53364` |

> **动态隧道网关（2026-12-23 启用）**。每次请求从池里换一个上游，
> 边转发边复探。用法：
>
> ```bash
> # 不写条件时**固定代理优先**（库里若配了 fixed_proxies，会一直走它，
> # 看起来就像"换 IP 没生效"）。要换 IP 必须带显式条件串：
> curl -x 'http://fph-<KEY>:country=US@192.238.245.22:53364' http://ifconfig.me/ip
> ```
>
> 安全形态（三层）：网关进程只监听 `127.0.0.1:53363`（`gateway.bind_addr`），
> nginx `stream` 在 53364 做 TCP 透传（HTTP 代理协议用 http 模块反代会被改写
> 请求行，必须 stream），鉴权由网关强制（API Key / IP 白名单，未命中回 407），
> 每 key 并发上限 `gateway.concurrency`（超出回 429）。ufw 单独放行 53364。
>
> **HTTPS 目标注意**：部分免费上游会做 TLS 中间人（自签证书），
> `curl -x ... https://...` 会报 `self-signed certificate in certificate chain`。
> 这是**上游行为**，不是网关故障；HTTP 目标正常。

> **域名入口（2026-12-17 新增）**：DNS `fph.zhaixingren.cn → 192.238.245.22`
> （阿里云 alidns，A 记录 `2133233895578557440`），洛杉矶本机 nginx 在 **443**
> 上直出 HTTPS（**同机终点，不是跨机反向代理**），`/etc/nginx/sites-enabled/fph-443.conf`。
> 证书由本机 certbot（webroot）签发：`/etc/letsencrypt/live/fph.zhaixingren.cn/`，
> 有效期至 2027-03-16，`certbot.timer` 自动续期。nginx **直接引用 letsencrypt
> live 路径**（不是拷贝到 `/etc/nginx/ssl/`，否则续期后 nginx 仍用旧文件）；
> `/etc/letsencrypt/renewal-hooks/deploy/10-fph-nginx-reload.sh` 在续期成功后
> `nginx -t && systemctl reload nginx`。`certbot renew --dry-run
> --cert-name fph.zhaixingren.cn --no-random-sleep-on-renew` 已验证通过。
> 80 端口另有 `fph-80.conf` 只做 `301 → https` 并承载 ACME http-01 挑战
> （webroot `/var/www/html`，实测外部可取到挑战文件）。
>
> **证书不是从任何别的机器拷来的**：aigchub-001 的 `acme.sh` 与
> `/etc/letsencrypt/live/` 里都**没有** fph 证书；洛杉矶的证书由本机 certbot 于
> 2026-12-16 16:24:24/16:24:54 现场签发（archive 里 `cert1/cert2` 两版即
> staging 试签 + 正式签），公钥指纹 `b023bdb3…` 与 aigchub 任何证书都不同。
>
> **它与 18080 的关系**：同一个 nginx、同一个 `/opt/fph/web`、同一个 api-server，
> 443 是**新增**的 TLS 入口，18080 原样保留（兼容旧链接）。
>
> **不碰 `*.myaigchub.cn` 的 80/443**：那台机上 80/443 另有
> `admin/agent-email/sso` 三个主站，`server_name` 按主机名分流，fph 只占自己的
> `fph.zhaixingren.cn` 名字，互不干扰。
>
> **旧 IP 的 TLS 兜底（2026-12-17）**：`zhaixingren.cn` 有一条通配 `* → 8.130.35.126`
> （aigchub-001），不能删（几十个既有子域共用）。DNS 切换后，客户端在 TTL(600s) 内
> 可能仍解析到旧 IP，而 aigchub-001 的 443 首个 server（默认）用的是 `aigchub.vip`
> 证书，**已于 2026-08-13 过期** → 落到旧 IP 的 fph 请求会报「证书过期」。已在该机
> 加独立兜底块 `/etc/nginx/conf.d/fph-sni-fallback.conf`（`server_name
> fph.zhaixingren.cn` + 有效 `*.zhaixingren.cn` 证书 2027-03-14 + 静态迁移提示页，
> **不做 302 到同域名以免缓存期循环**）。不改任何既有站点；实测既有站点回环 200。
>
> **历史**：一度存在 `https://fph.zhaixingren.cn:8443`（aigchub-001 上 api-server
> 直出 HTTPS、无反向代理），已在 2026-12-16 拆除，不要按照记忆或旧文档去连它。
>
> **本机出口有透明代理**（路由 `198.18.0.1`）：本机直连洛杉矶的 SSH/TLS 可能被
> 干扰（看到的是代理自身的假证书/假主机指纹）。判定部署是否生效请从干净出口
> （如 aigchub-001）复核，或经 `ssh -A aigchub-001 → ssh vps-lax` 跳板运维。

## 2. 运行时布局

```
浏览器 ──https 443 (fph.zhaixingren.cn)──┐
浏览器 ──http  18080（兼容）────────────┤
                                        ▼
                              nginx（同机终点，非跨机代理）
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
- **扫描节点**（2026-12-28 起）：`/opt/fph/scanner/`，systemd 单元 `fph-scanner`
  （`Restart=always`、`MemoryMax=800M`、`CPUWeight=20`），`ExecStart`
  `scan -c config.yaml --api-server http://127.0.0.1:53361 --cidr-tasks=false`。
  健康端点 `127.0.0.1:2112/healthz`（只监听回环）；日志
  `/opt/fph/logs/scanner.log` + journald。发现型专跑公开列表，为池子恢复供给；
  撤销 = `systemctl disable --now fph-scanner`（不影响 api-server）。

### 隧道网关默认关闭

`configs/config.yaml` 中 `gateway.enabled=false`、`prober.enabled=false`。
原因：模板里的 53363/53364 若网关监听 `0.0.0.0`，等于把免费代理池白送公网；
且 1 核机器带不动 40 并发复验。要开启见 §5。

## 2.5 账号与口令（prod 严禁简单密码）

- **唯一账号 `root`（admin）**。早期从本机导库时带过来的是写死的旧密码
  （`123456` 一类），2026-12-18 已重置为 20 位强随机口令，落地在服务器
  `/opt/fph/secure/initial-admin-password.txt`（目录 700、文件 600、root:root），
  **不打印到终端/日志**。取用：跳板登录后 `sudo cat`；登录后立即在「修改密码」处
  更换并删掉该文件。
- **策略**：`internal/password` 要求 ≥12 位、非全同字符、非短纯数字/纯字母、
  不在常见弱口令清单。建号/改密/种子账号都走同一套。
- **强制改密（2026-12-18 上线）**：登录成功时后端用明文跑一次策略校验，不满足
  就返回 `must_change_password: true`，前端随即弹出**不可关闭**的改密框，改完才能
  继续用；改密接口额外禁止「新密码 = 旧密码」。这样即使库里有残留弱口令账号，
  下一次登录就会被强制纠正。
- 登录失败返回 **HTTP 200 + `body.code=401`**（项目统一信封），看 HTTP 状态码会误判，
  须看 `code`；成功返回扁平 `{token, must_change_password, user}`。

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
`scripts/arch-check.sh` 的 `PROD` 黑名单里——**默认不能跑 scanner**（对公网
4.4 万候选并发拨号会伤及该机公网声誉/备案）。

**唯一例外（2026-12-28，用户授权）**：vps-lax 是只跑本项目 api-server + 前端的
独立 VPS，不是承载第三方业务的共享机，故允许在其上跑**发现型**扫描节点，靠显式
开关放行（`FPH_SCANNER_PROD_EXEMPT=vps-lax`，白名单硬编码，其它生产主机不可豁免）。
落地形态：`systemd fph-scanner`，`/opt/fph/scanner/`，`--cidr-tasks=false`，
并发压到 12（1 vCPU / 2GB 与 api-server 同机），`MemoryMax=800M`、`CPUWeight=20`。
机制见 `docs/distributed-scanning.md` §4.0.1；撤销方式 = `systemctl disable --now fph-scanner`。
其它任何主机仍适用原红线。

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
