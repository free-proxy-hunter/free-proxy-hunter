# ADR-0006 本机进程托管只有一条路径：pm2；`start.sh` 只做「一键部署到 pm2」

- 状态：已采纳（2026-12-13）
- 影响面：`start.sh`、`manage.sh`、`pids/`、`docs/ARCHITECTURE.md` §5 门禁

## 背景

本机的 api-server 与前端同时被**三套机制**争夺：

| 机制 | 行为 | 实际后果（2026-12-13 实测） |
|---|---|---|
| pm2（`ecosystem.config.js`） | 常驻、自动重启 | 真正在跑的是 pm2 的 pid 617870 / 471562 |
| `start.sh` | `nohup` + 自写 `pids/*.pid` | 从未被运行，pid 文件全是**陈旧值**（`pids/api-server.pid` 写着 362085，进程早已不在） |
| `manage.sh health` | 按 `pids/api-server.pid` 判定「在不在」并 `kill` 后重启 | pid 陈旧 → 判「不存在」→ **再拉起一份 api-server 抢 53361**；pm2 那份同时还在，形成双实例 |

另外 `start.sh` 还带着一个 watchdog（同样靠陈旧 pid 判活），`stop` 会
`pkill -f` 把 pm2 拉起的进程一起杀掉。三套并存的结果是：

- 状态查询（`start.sh status`）**永远不准**——它看 pid 文件，不看真正在跑的进程；
- 任何一次 health 自动修复都可能把服务搞成双实例或直接杀掉；
- 运维不知道「重启服务」到底该用 pm2 还是 pid 文件。

根因不是某个脚本写错，而是**同一件事（本机进程托管）有三个主人**。

## 决策

1. **pm2 是本机 api-server 与前端的唯一托管者**。`ecosystem.config.js`
   是进程配置的唯一来源（名字、cwd、重启策略都在这里）。
2. **`start.sh` 降级为「一键部署脚本」**：`start` 只做
   `pm2 startOrReload ecosystem.config.js` + 构建缺失的二进制，不写 pid 文件、
   不跑 watchdog、不再 nohup 任何进程。`stop` 用 `pm2 stop`，
   `status` 用 `pm2 status`。`pids/` 目录**删除**。
3. **`manage.sh` 的 health 自动修复改走 pm2**：`pm2 restart <name>`
   （进程不存在时先 `pm2 start ecosystem.config.js --only <name>`）。
   删除 `restart_api_server` 里的 pidfile 逻辑。
4. **`dynamic-proxy-server`（18000）退出启动链**：它已被 api-server 内置
   网关取代（README 已如此标注），2026-12-13 实测本机 18000 无监听。
   保留代码与 README 中的「历史对照」说明，但 `start.sh` 不再启动它。
5. `scanner` 维持现状：本机不运行，远程节点由 `scripts/scanner-supervisor.sh`
   + 远端 systemd 负责（ADR 与 ARCHITECTURE-MAP §二十·13 已定，不再改）。

## 理由

- pm2 已经在这台机器上管理着二十多个进程（其它项目也在用），本机运维的
  心智模型就是 `pm2 list`；再自建 pid 文件体系等于要求运维同时记两套。
- pm2 的 `autorestart` / `max_restarts` / `min_uptime` 已经在
  ecosystem 里按项目调过（含 2026-12-07 pm2 pid 污染的复盘结论），
  自己写的 watchdog 只是这些参数的低配版。
- 「谁托管」写在 pm2 里可以被 `arch-check` 静态校验（§14 已有
  「ecosystem 与 manage.sh 进程名一致」检查），写在 nohup 里只能靠人记。

## 后果

- **正面**：状态查询唯一（`pm2 list` / `./manage.sh status`）；health 修复
  不会双实例；`pids/` 里的陈旧 pid 文件不再误导任何人。
- **负面**：`start.sh` 的历史用法（`start.sh logs api|web`）需要改为
  `pm2 logs` 或 `./manage.sh logs`。已在脚本里保留等价命令并打印提示。
- **门禁**：arch-check 新增 §15——仓库内不得存在 `pids/` 跟踪文件、
  `start.sh` 不得出现 `nohup`/`pkill`/`watchdog` 拉起本机服务，
  `manage.sh` 不得以 `pids/*.pid` 作为重启依据。
- `dynamic-proxy-server` 的旧二进制曾被提交进 index（33MB，2026-12-13 移除）；
  其子仓库远端仍是旧提交（`b797ede`），本地改动属于延迟推送，不影响本机运行。
