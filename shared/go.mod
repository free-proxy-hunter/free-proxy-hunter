// 跨仓库共享的底层能力。
//
// 为什么放在装配仓库内部而不是独立仓库：
//   - 用户全局约定「不在仓库同级目录新建 worktree/检出目录」，共享库需要
//     与各子仓库保持同步引用；
//   - 各子仓库通过 go.mod 的 replace 指向 ../shared，开发期零额外成本；
//     需要发布时把 shared/ 原样推到独立仓库，再把 replace 换成 tag 版本。
//
// 收录标准见 docs/ARCHITECTURE.md §3：≥2 个仓库在用 + 无业务语义 + 有测试。
module github.com/free-proxy-hunter/free-proxy-shared

go 1.26.0

require golang.org/x/net v0.63.0
