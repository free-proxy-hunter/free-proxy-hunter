# legacy

早期手写的调试脚本（2025 年），**已不再维护**：

- `test_proxy.go` — 写死了几个硬编码代理 IP 做 TCP 探测
- `test_proxies.go` — 直连 MySQL 逐条验证（现已由 `internal/proxytest` 取代）

保留它们是为了「当时怎么查的」有迹可循。做真实复验请用：

- `api-server/internal/proxytest`（库）
- `api-server/cmd/probeone`（命令行）
- 网关自检 `http://proxy.self/`
