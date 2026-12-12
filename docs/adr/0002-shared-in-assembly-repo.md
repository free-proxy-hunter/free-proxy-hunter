# ADR-0002 跨仓库共享库放在装配仓库内（`shared/`）

- 状态：已采纳（2026-12-04）；本文是**补记**（决策当时的记录遗失，
  依据 `ARCHITECTURE.md` §3 与各子仓库 `go.mod` 的实际形态回填）
- 影响面：装配仓库 `shared/`、scanner 与 api-server 的 `go.mod` / `go.work`

## 背景

`netdirect`（绕 TUN 的源地址绑定拨号）曾在 scanner 与 api-server **各存一份
完全相同**的实现（各 201 行）；`ipcheck`（从回显响应提取出口 IP）同样两份，
并且已经**实际漂移**（scanner 那份有响应形态校验、api-server 那份没有，
也不排除内网 IP）。两份一旦分叉就是 bug 温床——同一个代理在 scanner 判活、
在 server 判死，2026-12-07 实测上报复验拒绝率 61.5% 就有一部分来源于此。

## 决策

建立独立 Go module `github.com/free-proxy-hunter/free-proxy-shared`，**物理位置
放在装配仓库内的 `shared/` 目录**，各子仓库通过 `replace ../shared` 引用；
装配仓库根 `go.work` 把 api-server / scanner / shared 放进同一 workspace。

收录条件（三条同时满足才放进来，见 `ARCHITECTURE.md` §3）：

1. **≥2 个仓库在用**（或确定马上会用）；
2. **不含任何业务语义**（不知道「代理」「池」「扫描任务」是什么）；
3. **有独立测试**，API 稳定（改动要 bump 版本）。

## 为什么不独立建仓库

- 用户全局约定：不在仓库同级目录新建 worktree / 检出目录，共享库需要与
  两个子仓库保持同步引用，放装配仓库内是最短的同步路径；
- 当前只有两个消费方，独立仓库会引入 tag 版本矩阵与 CI 同步成本；
- `replace ../shared` 是开发期零成本同步，需要正式发布时把 `shared/` 原样
  推到独立仓库、再把 `replace` 换成 tag 版本即可，成本可控。

## 后果

- **正面**：同一能力只有一份，漂移不可能发生；`arch-check` §4/§9/§11 拦截
  「同内容出现在两个子仓库」与「各维护一份回显站清单」。
- **负面**：`shared/` 的改动对所有消费方**立即可见**（workspace 内），
  API 破坏性变更必须在同一轮把两个消费方一起改完；跨仓库原子提交做不到，
  因此顺序上先改 shared、再改消费方、最后 bump 子模块指针。
- 已知例外：`internal/util`、`internal/handler/httpx` 这类「单仓库内 ≥2 包
  共用、有业务语境的解析」**不进 shared**，留在各自仓库。
