# 扫描运维排查清单（2026-12-07 实战提炼）

> 来源：本轮在活系统上查出的 11 个真实缺陷。每条给出**症状 → 根因 → 快查命令**。
> 症状描述都取自实际日志/数据库观测。
>
> **2026-12-08 起 scanner 不再跑在本机**：api-server 在 001，扫描节点只允许是
> **专门的扫描机**。**不要再把 `aigchub-001` 当成扫描节点**——那台机在
> `PROD_HOSTS_RE` 黑名单里，`deploy/once` 会直接 REFUSED；本段此前写的「当前
> `aigchub-001`」属已清理的事故现场（见 `docs/ARCHITECTURE-MAP.md` §二十·13 与
> `docs/vps-deployment.md` §7）。下文里 `pm2 list`/`~/.pm2/logs` 的快查命令属于
> **旧的本机托管形态**，在远程节点上对应换成 `systemctl status <单元>` 与
> `journalctl -u <单元> -f`；本机的对应巡检是 `./manage.sh health` 与
> `scripts/scanner-supervisor.sh status`。
> 背景见 `docs/ARCHITECTURE-MAP.md` §二十·13。

---

## 零、本机纪律（先看这条）

- 本机**不应有任何** `free-proxy-scanner` 进程；`./manage.sh health` 会直接报出来。
- 远程节点巡检：`scripts/scanner-supervisor.sh status|check|once`。
- 更新节点二进制：`./manage.sh deploy:scanner`（构建 → scp → rename → restart）。

## 一、进程/退出类

### 1. scanner 反复重启、每轮从头重扫
- **症状**：`pm2 list` 里 restarts 快速上涨；日志反复出现「扫描服务已启动」；
  同一轮公开列表被扫了 3-4 遍。
- **根因**：`scanCandidates` 用 `WaitForCompletion()` 无条件等全部候选（约 20 分钟）
  且不监听 ctx → pm2 `kill_timeout`(10s) 到点 SIGKILL → `stop_exit_codes:[0,1]`
  把它当正常退出 → 拉起 → 又从零开始。
- **快查**：
  ```bash
  pm2 jlist | python3 -c 'import json,sys
  for p in json.load(sys.stdin):
      if "scanner" in p["name"]: print(p["name"], p["pm2_env"]["restart_time"])'
  grep -c "扫描服务已启动" ~/.pm2/logs/free-proxy-scanner-out.log
  ```
- **已修**：`waitDone(tp,ctx)` 可取消 + 退出宽限 30s→8s（必须 < kill_timeout）。

### 2. SIGTERM 后不退出 / 退出要 10s
- **症状**：`pm2 stop` 卡约 10s；日志里「接收到退出信号」后仍有聚合/分片/开始扫描。
- **根因**：聚合阶段、扫描阶段都没检查 ctx。
- **快查**：`time pm2 stop free-proxy-scanner`（正常应 < 3s）。
- **已修**：聚合后加 `ctx.Err()` 检查 + 扫描阶段 `waitDone`。

### 3. 健康端点监听在 :0
- **症状**：日志 `健康检查端点已启动: :0/healthz`；`ss -ltnp` 看不到该端口。
- **根因**：`config.Load` 只在**配置文件不存在**时铺默认值；部署了 config.yaml
  但没写 `health_port` 时该键为 0。
- **快查**：`curl -m3 http://127.0.0.1:2112/healthz`（不通且进程在 → 先看端口）。
- **已修**：`setDefaults()` 无条件调用（Viper 默认值只在键缺失时生效）。

---

## 二、任务队列类

### 4. 补充器不再创建新任务（队列冻结）
- **症状**：`scan_tasks` 里大量 pending 长期不动、`created_at` 是几天前。
- **根因**：补充器按 `outstanding(pending+running)` 计数，僵尸 pending 恒占配额。
- **快查**：
  ```sql
  SELECT status, COUNT(*), MIN(created_at) FROM scan_tasks GROUP BY status;
  SELECT COUNT(*) FROM scan_tasks WHERE status='pending' AND claimed_by='' AND created_at < NOW()-INTERVAL 7 DAY;
  ```
- **已修**：`retireStalePending` 把「从未领取且 >7 天」的 auto 任务归档为 completed
  （阈值须 > 冷却期 24h；用 `completed` 不用无语义的 `paused`）。

### 5. 公共源网段只增不减（已整体退出 CIDR 盲扫）
- **快查**：
  ```sql
  SELECT COUNT(*), SUM(fetched_at > NOW()-INTERVAL 7 DAY) FROM public_source_ranges WHERE enabled=1;
  ```
  比值很低（如 797/11997）即中招。
- **已修**：整套移除——`allRanges` 不再纳入公共源段，`PublicSourceFetcher` 与
  写入逻辑一并删除（写完没人读）。依据：CIDR 路径 17/17 可用代理全在公共源段内，
  盲扫没发现任何列表之外的代理。`public_source_ranges` 表清空（已备份）。

### 6. 动态网段把孤点 /24 扩成整段扫
- **快查**：
  ```sql
  SELECT n, COUNT(*) FROM (SELECT SUBSTRING_INDEX(ip,'.',3) s, COUNT(*) n
  FROM proxies WHERE status='available' GROUP BY s) t GROUP BY n;
  ```
  n=1 的段很多即中招（254 个 IP 换 1 个代理）。
- **已修**：只保留同段 ≥2 个可用代理的 /24（`dynamicRangeMinDensity=2`）。

---

## 三、判据/误杀类

### 7. 上报被服务端复验拒绝率高
- **症状**：api-server 日志 `上报复验拒绝 N/M 条`，比例很高（曾 61.5%）。
- **根因**：① 回显站按本机直连排序、国内站放首位（海外代理上慢 3-4s）；
  ② `fetchEgress` 吃光 8s 预算，挤死通用目标验证。
- **快查**：同一批代理用 scanner `verify_proxies` 与 `/api/v1/scanner/probe` 对测，
  两侧结论差异大即判据不一致。
- **已修**：`shared/ipcheck.EchoURLs` 按海外可达性重排 + `egressPhaseCap=4s`。

### 8. 慢代理被预筛误杀
- **症状**：被判死的代理用完整准入复测能过，耗时 >3s。
- **根因**：预筛 http 分支 `DialContext` 传 `v.timeout`(10s)，无视 ctx 的 3s deadline。
- **已修**：`dialBudget(ctx, cap)` 取两者较小值。

---

## 四、数据/卫生类

### 9. 代理来源失真
- **快查**：`SELECT source, COUNT(*) FROM proxies GROUP BY source;` 大量 NULL →
  历史上报没带 source，公开列表虚拟任务号被误判成 scan-cidr。
- **已修**：扫描器显式下发 source；服务端识别虚拟号 900000。

### 10. goroutine 泄漏
- **症状**：healthz 的 goroutines 单调增长。
- **根因**：monitorProgress 每轮启动，却 select 在 `s.taskPool.stopCh`（每轮替换）。
- **已修**：`monitorProgressFor(pool, stopCh)` 钉死本轮 pool。

### 11. 二进制/日志进版本库
- **快查**：`git ls-files | grep -E 'logs/|pids/|^free-proxy-scanner$'`
- **已修**：移出跟踪 + .gitignore。

---

## 五、日常巡检命令

```bash
./manage.sh health              # 端点健康（api + 各 scanner）
./manage.sh health FPH_HEALTH_FIX=1   # 失败自动重启（cron 用）
./scripts/check.sh              # 架构门禁（含 --strict）

# 产出与队列
mysql -e "SELECT source,COUNT(*),SUM(status='available') FROM proxies GROUP BY source;"
mysql -e "SELECT status,COUNT(*) FROM scan_tasks GROUP BY status;"
```

**cron**：`*/10 * * * * cd <repo> && FPH_HEALTH_FIX=1 ./manage.sh health >> logs/health-cron.log 2>&1`
