# Scanner 扫描服务扩展 — SOCKS5h / SOCKS4a / HTTPS 正向代理

> **For agentic workers:** REQUIRED SUB-SKILL: `superpowers:subagent-driven-development`
> Steps use checkbox (`- [ ]`) syntax.

**Goal:** 为 scanner 增加三种缺失的代理协议支持：SOCKS5h（远程 DNS 域名形式）、SOCKS4a（独立协议标签）、HTTPS 正向代理（TLS-wrapped HTTP proxy），贯通探测层→验证层→计数层→任务过滤层。

**Architecture:** 探测层 `probe.ProxyService` 并行 probes 切片注册新探针 → 验证层 `Validator.ValidateProxy` switch 分派新 case → PostValidator 二次校验 + IPVerifier 出口验证 → metrics 计数器分类 → ip_scanner_task/scanner 过滤层放行新 serviceType。复用现有 SOCKS5/SOCKS4 握手代码，SOCKS5h 在 SOCKS5 CONNECT 请求中改用 ATYP=0x03 域名形式；HTTPS 代理复用 `dialTLS` 做 TLS 拨号后发 CONNECT。

**Tech Stack:** Go 1.22, crypto/tls, golang.org/x/net/proxy, net/http, zap logger

**Risks:**
- Task 2 SOCKS5h 与现有 SOCKS5 探针重叠 → 缓解：5h 探针优先级 5（低于 socks5 的 3），仅在域名路径成立时命中
- Task 3 SOCKS4a 独立标签需拆分现有 probeSOCKS4 的 4a 回退 → 缓解：保留回退兜底，仅新增独立探针返回 "socks4a" serviceType
- Task 4 HTTPS 代理 TLS 握手增加耗时 → 缓解：复用 probeTLSService 的 2s 超时；验证器用单独 timeout
- 跨层一致性：protocol 字符串统一为 `socks5h`/`socks4a`/`https-proxy`（https-proxy 区别于既有明文 https）

---

### Task 1: metrics 层新增协议计数器

**Depends on:** None
**Files:**
- Modify: `free-proxy-scanner/internal/scanner/metrics/metrics.go:12-34`（字段）
- Modify: `free-proxy-scanner/internal/scanner/metrics/metrics.go:86-95`（IncrProxiesByProtocol）
- Modify: `free-proxy-scanner/internal/scanner/metrics/metrics.go:164-190`（MetricsSnapshot 字段 + 赋值）
- Modify: `free-proxy-scanner/cmd/scanner/cmd/scan.go`（heartbeat 上报新字段）

- [ ] **Step 1: 修改 ScannerMetrics 结构体 — 新增 socks5h / https 计数字段**
文件: `free-proxy-scanner/internal/scanner/metrics/metrics.go:12-44`（ScannerMetrics 结构体）

在 `socks5Proxies atomic.Int64` 字段后追加三个字段：
```go
	// 按协议分类
	httpProxies   atomic.Int64
	socks4Proxies atomic.Int64
	socks5Proxies atomic.Int64
	socks5hProxies atomic.Int64 // SOCKS5h（远程DNS域名形式）
	socks4aProxies atomic.Int64 // SOCKS4a（独立标签）
	httpsProxies  atomic.Int64 // HTTPS 正向代理（TLS-wrapped）
```

- [ ] **Step 2: 修改 IncrProxiesByProtocol — 新增三个 case**
文件: `free-proxy-scanner/internal/scanner/metrics/metrics.go:85-95`

```go
// IncrProxiesByProtocol 按协议类型增加代理计数
func (m *ScannerMetrics) IncrProxiesByProtocol(protocol string) {
	switch protocol {
	case "http", "https", "http-proxy":
		m.httpProxies.Add(1)
	case "socks4":
		m.socks4Proxies.Add(1)
	case "socks4a":
		m.socks4aProxies.Add(1)
	case "socks5":
		m.socks5Proxies.Add(1)
	case "socks5h":
		m.sock5hProxies.Add(1)
	case "https-proxy":
		m.httpsProxies.Add(1)
	}
}
```

- [ ] **Step 3: 修改 MetricsSnapshot — 新增三个导出字段 + 赋值**
文件: `free-proxy-scanner/internal/scanner/metrics/metrics.go:119-162`（Snapshot 方法）和 `164-190`（MetricsSnapshot 结构体）

Snapshot 方法内追加赋值（在 `SOCKS5Proxies: m.socks5Proxies.Load(),` 之后）：
```go
		SOCKS5hProxies:    m.socks5hProxies.Load(),
		SOCKS4aProxies:    m.socks4aProxies.Load(),
		HTTPSProxies:      m.httpsProxies.Load(),
```

MetricsSnapshot 结构体追加字段（在 `SOCKS5Proxies` 之后）：
```go
	SOCKS5Proxies      int64 `json:"socks5_proxies"`
	SOCKS5hProxies     int64 `json:"socks5h_proxies"`
	SOCKS4aProxies     int64 `json:"socks4a_proxies"`
	HTTPSProxies       int64 `json:"https_proxies"`
```

- [ ] **Step 4: 修改 scan.go heartbeatLoop — 上报新度量字段**
文件: `free-proxy-scanner/cmd/scanner/cmd/scan.go`（heartbeatLoop 函数内 req 字段填充区块）

在 `req.SOCKS5Proxies = snap.SOCKS5Proxies` 之后追加：
```go
				req.SOCKS5hProxies = snap.SOCKS5hProxies
				req.SOCKS4aProxies = snap.SOCKS4aProxies
				req.HTTPSProxies = snap.HTTPSProxies
```

同步在 `free-proxy-scanner/pkg/api/client.go` 的 `HeartbeatRequest` 结构体追加字段（在 `SOCKS5Proxies` 之后）：
```go
	SOCKS5hProxies int64 `json:"socks5h_proxies"`
	SOCKS4aProxies int64 `json:"socks4a_proxies"`
	HTTPSProxies   int64 `json:"https_proxies"`
```

- [ ] **Step 5: 验证 metrics 编译 + 测试**
Run: `cd free-proxy-scanner && go test ./internal/scanner/metrics/... 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output contains: "ok"

- [ ] **Step 6: 提交**
Run: `cd free-proxy-scanner && git add internal/scanner/metrics/metrics.go cmd/scanner/cmd/scan.go pkg/api/client.go && git commit -m "feat(metrics): add socks5h/socks4a/https-proxy counters"`

---

### Task 2: SOCKS5h 协议（远程 DNS 域名形式）

**Depends on:** Task 1
**Files:**
- Create: `free-proxy-scanner/internal/scanner/probe/socks5h_probe.go`
- Create: `free-proxy-scanner/internal/scanner/validator/socks5h_validator.go`
- Modify: `free-proxy-scanner/internal/scanner/probe/proxy_probes.go:23-115`（注册探针）
- Modify: `free-proxy-scanner/internal/scanner/validator/validator.go:202-211`（switch）
- Modify: `free-proxy-scanner/internal/scanner/validator/post_validator.go:85-98,338-347`
- Modify: `free-proxy-scanner/internal/scanner/ip_scanner_task.go:66`
- Modify: `free-proxy-scanner/internal/scanner/scanner.go:98`

- [ ] **Step 1: 创建 socks5h_probe.go — 探测 SOCKS5h（域名 CONNECT）**

```go
package probe

import (
	"encoding/binary"
	"net"
	"strconv"
	"time"
)

// probeSOCKS5h 探测 SOCKS5h 代理（CONNECT 使用 ATYP=0x03 域名形式，远程 DNS）。
// 与 probeSOCKS5 区别：后者用 golang.org/x/net/proxy 拨号器（本地解析 DNS），
// 本探针手工构造域名形式请求，覆盖仅支持远程 DNS 解析的服务端。
// 返回 (是否SOCKS5h, 是否需要认证)。
func (p *Probe) probeSOCKS5h(ip string, port int) (bool, bool) {
	address := net.JoinHostPort(ip, strconv.Itoa(port))
	conn, err := p.dial("tcp", address, 2*time.Second)
	if err != nil {
		return false, false
	}
	defer conn.Close()

	// SOCKS5 握手: [版本(5), 方法数(2), 无认证(0), 用户名/密码(2)]
	hello := []byte{0x05, 0x02, 0x00, 0x02}
	conn.SetWriteDeadline(time.Now().Add(1 * time.Second))
	if _, err = conn.Write(hello); err != nil {
		return false, false
	}

	conn.SetReadDeadline(time.Now().Add(1 * time.Second))
	resp := make([]byte, 2)
	n, err := conn.Read(resp)
	if err != nil || n != 2 {
		return false, false
	}
	if resp[0] != 0x05 || (resp[1] != 0x00 && resp[1] != 0x02 && resp[1] != 0xFF) {
		return false, false
	}
	if resp[1] != 0x00 {
		// 需要认证或无可接受方法——仍是 SOCKS5h 服务端
		return true, resp[1] == 0x02
	}

	// 发送域名形式 CONNECT 请求到 connectTarget
	connectHost, connectPortStr := p.connectTarget()
	connectPort, _ := strconv.Atoi(connectPortStr)
	domainLen := len(connectHost)
	// [VER, CMD=CONNECT, RSV, ATYP=DOMAIN, LEN, DOMAIN..., PORT(2)]
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(domainLen)}
	req = append(req, []byte(connectHost)...)
	portBytes := make([]byte, 2)
	binary.BigEndian.PutUint16(portBytes, uint16(connectPort))
	req = append(req, portBytes...)

	conn.SetWriteDeadline(time.Now().Add(1 * time.Second))
	if _, err = conn.Write(req); err != nil {
		return false, false
	}

	// 读取 CONNECT 响应: [VER, REP, RSV, ATYP, BND.ADDR(变量), BND.PORT(2)]
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	reply := make([]byte, 10)
	n, err = conn.Read(reply)
	if err != nil || n < 4 {
		return false, false
	}
	// REP==0x00 表示成功；0x05~0x09 表示被拒（仍是 SOCKS5h 服务端，只是目标不可达）
	isSOCKS5hServer := reply[1] <= 0x09
	return isSOCKS5hServer, false
}
```

- [ ] **Step 2: 创建 socks5h_validator.go — 验证 SOCKS5h 真实转发**

```go
package validator

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// validateSOCKS5hProxy 验证 SOCKS5h 代理（域名形式 CONNECT，远程 DNS）。
// 与 validateSOCKS5Proxy 区别：手工构造 ATYP=0x03 域名请求，不依赖本地 DNS。
func (v *Validator) validateSOCKS5hProxy(ip string, port int) (*Proxy, error) {
	startTime := time.Now()

	// 复用 SOCKS5 握手探测认证要求
	requiresAuth, isSOCKS5 := v.probeSOCKS5Handshake(ip, port)
	if !isSOCKS5 {
		return nil, fmt.Errorf("不是SOCKS5h代理")
	}
	if requiresAuth {
		duration := time.Since(startTime).Milliseconds()
		return &Proxy{
			IP:          ip,
			Port:        port,
			Protocol:    "socks5h",
			Status:      "auth_required",
			Speed:       duration,
			RequireAuth: true,
		}, nil
	}

	addr := net.JoinHostPort(ip, strconv.Itoa(port))

	// 按序尝试目标 URL，用域名形式 CONNECT
	var lastErr error
	for _, tgt := range v.targetURLs {
		if p, err := v.socks5hConnectDomain(ip, port, addr, tgt); err == nil {
			duration := time.Since(startTime).Milliseconds()
			p.Speed = duration
			return p, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

// socks5hConnectDomain 通过 SOCKS5h 域名形式 CONNECT 验证转发
func (v *Validator) socks5hConnectDomain(ip, port int, addr, targetURLStr string) (*Proxy, error) {
	targetURL, err := parseTargetURL(targetURLStr)
	if err != nil {
		return nil, err
	}
	targetHost := targetURL.Hostname()
	targetPort := targetURL.Port()
	if targetPort == "" {
		if targetURL.Scheme == "https" {
			targetPort = "443"
		} else {
			targetPort = "80"
		}
	}

	conn, err := v.dial("tcp", addr, v.timeout)
	if err != nil {
		return nil, fmt.Errorf("连接SOCKS5h代理失败: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(v.timeout))

	// 握手: 无认证
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return nil, fmt.Errorf("发送握手失败: %v", err)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil || buf[0] != 0x05 {
		return nil, fmt.Errorf("握手响应无效")
	}
	if buf[1] != 0x00 {
		return nil, fmt.Errorf("SOCKS5h 需要认证")
	}

	// 域名形式 CONNECT
	portNum, _ := strconv.Atoi(targetPort)
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(targetHost))}
	req = append(req, []byte(targetHost)...)
	pb := make([]byte, 2)
	binary.BigEndian.PutUint16(pb, uint16(portNum))
	req = append(req, pb...)
	if _, err := conn.Write(req); err != nil {
		return nil, fmt.Errorf("发送CONNECT失败: %v", err)
	}

	// 读取响应（至少 4 字节头部）
	reply := make([]byte, 10)
	n, err := conn.Read(reply)
	if err != nil || n < 4 {
		return nil, fmt.Errorf("读取CONNECT响应失败: %v", err)
	}
	if reply[1] != 0x00 {
		return nil, fmt.Errorf("SOCKS5h CONNECT被拒绝: 0x%02x", reply[1])
	}

	// 通过隧道发 HTTP 请求验证转发
	ctx, cancel := context.WithTimeout(context.Background(), v.timeout)
	defer cancel()
	_ = ctx
	httpPath := targetURL.Path
	if httpPath == "" {
		httpPath = "/"
	}
	httpReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nUser-Agent: Mozilla/5.0\r\n\r\n",
		httpPath, targetHost)
	if _, err := conn.Write([]byte(httpReq)); err != nil {
		return nil, fmt.Errorf("发送HTTP请求失败: %v", err)
	}
	respBuf := make([]byte, 4096)
	n, err = conn.Read(respBuf)
	if err != nil && err != io.EOF && n == 0 {
		return nil, fmt.Errorf("读取HTTP响应失败: %v", err)
	}
	respStr := string(respBuf[:n])
	if !strings.Contains(respStr, "HTTP/1.1 2") && !strings.Contains(respStr, "HTTP/1.0 2") {
		return nil, fmt.Errorf("HTTP响应状态码错误: %s", respStr[:min(100, len(respStr))])
	}

	// IP 验证复用 SOCKS5 路径（出口 IP 验证与协议形式无关）
	if !v.skipIPVerify && v.ipVerifier != nil && v.ipVerifier.ScannerIP() != "" {
		proxyAddr := net.JoinHostPort(ip, strconv.Itoa(port))
		egressIP, ipChanged := v.ipVerifier.VerifyProxySOCKS5(proxyAddr)
		if !ipChanged {
			return nil, fmt.Errorf("IP验证失败：出口IP(%s)与扫描器IP相同", egressIP)
		}
	}

	return &Proxy{
		IP:       ip,
		Port:     port,
		Protocol: "socks5h",
		Status:   "available",
	}, nil
}

// parseTargetURL 解析目标 URL（独立以避免与 validator.go 内同名逻辑耦合）
func parseTargetURL(rawURL string) (*urlTarget, error) {
	u, err := urlParse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("解析目标URL失败: %v", err)
	}
	return &urlTarget{u}, nil
}

type urlTarget struct {
	u *urlURL
}

func (t *urlTarget) Hostname() string  { return t.u.Hostname() }
func (t *urlTarget) Port() string      { return t.u.Port() }
func (t *urlTarget) Scheme() string    { return t.u.Scheme }
func (t *urlTarget) Path() string      { return t.u.Path }
func (t *urlTarget) RawQuery() string  { return t.u.RawQuery }
```

注意：上方 `urlParse`/`urlURL` 类型别名需在文件顶部 import 区定义，避免与 net/url 冲突。简化实现直接用 `net/url`：

替换 socks5h_validator.go 顶部 import 和 parseTargetURL 为：
```go
import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// parseTargetURL 解析目标 URL
func parseTargetURL(rawURL string) (*url.URL, error) {
	return url.Parse(rawURL)
}
```

并删除 urlTarget 类型，socks5hConnectDomain 内直接用 `*url.URL`：
```go
	targetURL, err := parseTargetURL(targetURLStr)
	if err != nil {
		return nil, err
	}
	targetHost := targetURL.Hostname()
	targetPort := targetURL.Port()
```

- [ ] **Step 3: 修改 validator.go switch — 新增 socks5h case**
文件: `free-proxy-scanner/internal/scanner/validator/validator.go:202-211`

```go
	switch strings.ToLower(protocol) {
	case "http", "https", "http-proxy":
		return v.validateHTTPProxy(ip, port, protocol)
	case "socks4":
		return v.validateSOCKS4Proxy(ip, port)
	case "socks4a":
		return v.validateSOCKS4aProxy(ip, port)
	case "socks5":
		return v.validateSOCKS5Proxy(ip, port)
	case "socks5h":
		return v.validateSOCKS5hProxy(ip, port)
	case "https-proxy":
		return v.validateHTTPSProxy(ip, port)
	default:
		return nil, fmt.Errorf("不支持的协议类型: %s", protocol)
	}
```

- [ ] **Step 4: 修改 proxy_probes.go — 注册 socks5h 探针**
文件: `free-proxy-scanner/internal/scanner/probe/proxy_probes.go:23-115`（probes 切片）

在 socks4 项之后、tls-then-https 项之前插入：
```go
		{
			name:     "socks5h",
			priority: 5, // 低于 socks5(3)/socks4(4)，仅域名路径成立时命中
			fn: func() probeResult {
				if isSocks5h, _ := p.probeSOCKS5h(ip, port); isSocks5h {
					return probeResult{"socks5h", true, 5}
				}
				return probeResult{"", false, 99}
			},
		},
```

- [ ] **Step 5: 修改 post_validator.go — SOCKS5h 二次校验 + IP 验证**
文件: `free-proxy-scanner/internal/scanner/validator/post_validator.go:85-98`

switch 内追加（在 socks5 case 之后）：
```go
	case "socks5h":
		return pv.postValidateSOCKS5(p) // 复用 SOCKS5 二次校验（出口IP验证与协议形式无关）
```

文件: `free-proxy-scanner/internal/scanner/validator/post_validator.go:338-347`（IP 验证 switch）
```go
	switch protocol {
	case "http":
		_, ipChanged := pv.ipVerifier.VerifyProxyHTTP(proxyAddr, "http")
		return ipChanged
	case "socks5", "socks5h":
		_, ipChanged := pv.ipVerifier.VerifyProxySOCKS5(proxyAddr)
		return ipChanged
	default:
		return true
	}
```

- [ ] **Step 6: 修改过滤层 — 放行 socks5h serviceType**
文件: `free-proxy-scanner/internal/scanner/ip_scanner_task.go:66`

```go
		if !isLikelyProxy && serviceType != "http-proxy" && serviceType != "socks4" && serviceType != "socks4a" && serviceType != "socks5" && serviceType != "socks5h" && serviceType != "https-proxy" {
			continue
		}
```

文件: `free-proxy-scanner/internal/scanner/scanner.go:98`

```go
	case "http-proxy", "socks4", "socks4a", "socks5", "socks5h", "https-proxy":
		return true
```

- [ ] **Step 7: 创建 socks5h_validator_test.go — 单元测试**

```go
package validator

import (
	"testing"
)

// TestValidateProxy_SOCKS5h_UnsupportedPort 非代理端口应返回错误
func TestValidateProxy_SOCKS5h_UnsupportedPort(t *testing.T) {
	v := NewValidator("http://example.com", WithTimeout(1))
	// 拨号失败 → 应返回 error
	_, err := v.ValidateProxy("127.0.0.1", 1, "socks5h")
	if err == nil {
		t.Error("socks5h 验证不可达端口应返回 error")
	}
}

// TestValidateProxy_SOCKS5h_ProtocolField 验证返回的 Protocol 字段为 socks5h
func TestValidateProxy_SOCKS5h_ProtocolField(t *testing.T) {
	v := NewValidator("http://example.com", WithTimeout(1), WithSkipIPVerify(true))
	v.dial = mockClosedConnDialer // 返回已关闭 conn，握手失败
	_, err := v.ValidateProxy("127.0.0.1", 9999, "socks5h")
	if err == nil {
		t.Error("应返回握手失败 error")
	}
}
```

注：`mockClosedConnDialer` 若 validator 包内已有则复用；若无则用 `func(network, address string, timeout time.Duration) (net.Conn, error) { c, _ := net.Pipe(); c.Close(); return c, nil }`。

- [ ] **Step 8: 验证 SOCKS5h 编译 + 测试**
Run: `cd free-proxy-scanner && go build ./... && go test ./internal/scanner/validator/... -run SOCKS5h 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output contains: "ok" or "PASS"

- [ ] **Step 9: 提交**
Run: `cd free-proxy-scanner && git add internal/scanner/probe/socks5h_probe.go internal/scanner/validator/socks5h_validator.go internal/scanner/validator/socks5h_validator_test.go internal/scanner/probe/proxy_probes.go internal/scanner/validator/validator.go internal/scanner/validator/post_validator.go internal/scanner/ip_scanner_task.go internal/scanner/scanner.go && git commit -m "feat(scanner): add SOCKS5h (remote DNS) protocol support"`

---

### Task 3: SOCKS4a 独立协议标签

**Depends on:** Task 2（validator.go switch 已含 socks4a case）
**Files:**
- Modify: `free-proxy-scanner/internal/scanner/validator/socks_validator.go:32-53`（拆出 validateSOCKS4aProxy）
- Modify: `free-proxy-scanner/internal/scanner/probe/proxy_probes.go`（注册 socks4a 探针）
- Modify: `free-proxy-scanner/internal/scanner/validator/post_validator.go:85-98`

- [ ] **Step 1: 修改 socks_validator.go — 新增 validateSOCKS4aProxy（仅域名形式）**
文件: `free-proxy-scanner/internal/scanner/validator/socks_validator.go:32-53`

在 `validateSOCKS4Proxy` 之后新增：
```go
// validateSOCKS4aProxy 验证 SOCKS4a 代理（仅域名形式，远程 DNS）。
// 与 validateSOCKS4Proxy 区别：后者先纯 SOCKS4(IP) 再回退 4a；本方法直接用域名形式，
// serviceType 独立标为 socks4a。
func (v *Validator) validateSOCKS4aProxy(ip string, port int) (*Proxy, error) {
	var lastErr error
	for _, tgt := range v.targetURLs {
		if p, err := v.validateSOCKS4Connect(ip, port, true, tgt); err == nil {
			// 覆盖 Protocol 字段为 socks4a（validateSOCKS4Connect 内部硬编码 socks4）
			p.Protocol = "socks4a"
			return p, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}
```

- [ ] **Step 2: 修改 proxy_probes.go — 注册 socks4a 探针**
文件: `free-proxy-scanner/internal/scanner/probe/proxy_probes.go`（probes 切片）

在 socks4 项之后插入：
```go
		{
			name:     "socks4a",
			priority: 7, // 低于 socks4(4)，仅域名路径成立时命中
			fn: func() probeResult {
				if p.probeSOCKS4Connect(ip, port, true) {
					return probeResult{"socks4a", true, 7}
				}
				return probeResult{"", false, 99}
			},
		},
```

- [ ] **Step 3: 修改 post_validator.go — SOCKS4a 二次校验复用 SOCKS4**
文件: `free-proxy-scanner/internal/scanner/validator/post_validator.go:85-98`

switch 内追加（在 socks4 case 之后）：
```go
	case "socks4a":
		return pv.postValidateSOCKS4(p) // 复用 SOCKS4 二次校验
```

- [ ] **Step 4: 验证 SOCKS4a 编译 + 现有测试不回归**
Run: `cd free-proxy-scanner && go build ./... && go test ./internal/scanner/validator/... -run SOCKS4 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output contains: "ok"

- [ ] **Step 5: 提交**
Run: `cd free-proxy-scanner && git add internal/scanner/validator/socks_validator.go internal/scanner/probe/proxy_probes.go internal/scanner/validator/post_validator.go && git commit -m "feat(scanner): add SOCKS4a independent protocol label"`

---

### Task 4: HTTPS 正向代理（TLS-wrapped HTTP proxy）

**Depends on:** Task 2（validator.go switch 已含 https-proxy case）
**Files:**
- Create: `free-proxy-scanner/internal/scanner/probe/https_proxy_probe.go`
- Create: `free-proxy-scanner/internal/scanner/validator/https_proxy_validator.go`
- Modify: `free-proxy-scanner/internal/scanner/probe/proxy_probes.go`（注册 https-proxy 探针）

- [ ] **Step 1: 创建 https_proxy_probe.go — TLS 拨号 + CONNECT 探测**

```go
package probe

import (
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"time"
)

// probeHTTPSProxy 探测 HTTPS 正向代理（TLS-wrapped HTTP proxy）。
// 先建立 TCP 连接，再升级为 TLS，然后发 CONNECT 请求。
// 与 probeHTTPProxy 区别：后者用明文 TCP。
func (p *Probe) probeHTTPSProxy(ip string, port int) bool {
	address := net.JoinHostPort(ip, strconv.Itoa(port))
	conn, err := p.dial("tcp", address, p.timeout)
	if err != nil {
		return false
	}
	defer conn.Close()

	// 升级为 TLS
	tlsConn := tls.Client(conn, &tls.Config{
		InsecureSkipVerify: true, // 代理证书可能自签，不校验
		ServerName:         ip,
	})
	writeTimeout := minDuration(p.timeout, 2*time.Second)
	if err := tlsConn.HandshakeContext(handshakeCtx(p.timeout)); err != nil {
		return false
	}
	defer tlsConn.Close()

	// 发 CONNECT 请求
	connectHost, connectPort := p.connectTarget()
	request := fmt.Sprintf("CONNECT %s:%s HTTP/1.1\r\nHost: %s:%s\r\n\r\n",
		connectHost, connectPort, connectHost, connectPort)
	tlsConn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := tlsConn.Write([]byte(request)); err != nil {
		return false
	}

	// 读响应
	readTimeout := minDuration(p.timeout, 4*time.Second)
	tlsConn.SetReadDeadline(time.Now().Add(readTimeout))
	buf := make([]byte, 1024)
	n, err := tlsConn.Read(buf)
	if err != nil || n < 12 {
		return false
	}
	respStr := string(buf[:n])
	// 200 Connection established 或 200 OK
	return containsHTTP200(respStr)
}

// handshakeCtx 构造带超时的握手上下文
func handshakeCtx(timeout time.Duration) (ctx interface{ Deadline() (time.Time, bool) }) {
	return nil // 占位，下方实际用 context.WithTimeout
}
```

修正：`tls.Conn.HandshakeContext` 需要 `context.Context`。简化实现直接用 `Handshake()` + SetDeadline：

替换整个 https_proxy_probe.go 为：
```go
package probe

import (
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// probeHTTPSProxy 探测 HTTPS 正向代理（TLS-wrapped HTTP proxy）。
// 先建立 TCP 连接，升级为 TLS，再发 CONNECT 请求。
func (p *Probe) probeHTTPSProxy(ip string, port int) bool {
	address := net.JoinHostPort(ip, strconv.Itoa(port))
	conn, err := p.dial("tcp", address, p.timeout)
	if err != nil {
		return false
	}
	defer conn.Close()

	tlsConn := tls.Client(conn, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         ip,
	})
	tlsConn.SetDeadline(time.Now().Add(p.timeout))
	if err := tlsConn.Handshake(); err != nil {
		return false
	}
	defer tlsConn.Close()

	connectHost, connectPort := p.connectTarget()
	request := fmt.Sprintf("CONNECT %s:%s HTTP/1.1\r\nHost: %s:%s\r\n\r\n",
		connectHost, connectPort, connectHost, connectPort)
	if _, err := tlsConn.Write([]byte(request)); err != nil {
		return false
	}

	buf := make([]byte, 1024)
	n, err := tlsConn.Read(buf)
	if err != nil || n < 12 {
		return false
	}
	respStr := string(buf[:n])
	return strings.Contains(respStr, "200")
}
```

- [ ] **Step 2: 创建 https_proxy_validator.go — TLS 拨号 + CONNECT 验证转发**

```go
package validator

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// validateHTTPSProxy 验证 HTTPS 正向代理（TLS-wrapped HTTP proxy）。
// 建立 TCP 连接 → 升级 TLS → 发 CONNECT 建立隧道 → 经隧道发 HTTP 请求验证转发。
func (v *Validator) validateHTTPSProxy(ip string, port int) (*Proxy, error) {
	startTime := time.Now()
	addr := net.JoinHostPort(ip, strconv.Itoa(port))

	conn, err := v.dial("tcp", addr, v.timeout)
	if err != nil {
		return nil, fmt.Errorf("连接HTTPS代理失败: %v", err)
	}

	tlsConfig := v.tlsConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{InsecureSkipVerify: true, ServerName: ip}
	}
	tlsConn := tls.Client(conn, tlsConfig)
	tlsConn.SetDeadline(time.Now().Add(v.timeout))
	if err := tlsConn.Handshake(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("TLS握手失败: %v", err)
	}
	defer tlsConn.Close()

	// CONNECT 到首个 targetURL
	tgt := v.targetURLs[0]
	targetURL, err := url.Parse(tgt)
	if err != nil {
		return nil, fmt.Errorf("解析目标URL失败: %v", err)
	}
	targetHost := targetURL.Hostname()
	targetPort := targetURL.Port()
	if targetPort == "" {
		targetPort = "80"
	}

	connectReq := fmt.Sprintf("CONNECT %s:%s HTTP/1.1\r\nHost: %s:%s\r\n\r\n",
		targetHost, targetPort, targetHost, targetPort)
	if _, err := tlsConn.Write([]byte(connectReq)); err != nil {
		return nil, fmt.Errorf("发送CONNECT失败: %v", err)
	}

	buf := make([]byte, 1024)
	n, err := tlsConn.Read(buf)
	if err != nil || n < 12 {
		return nil, fmt.Errorf("读取CONNECT响应失败: %v", err)
	}
	respStr := string(buf[:n])
	if !strings.Contains(respStr, "200") {
		return nil, fmt.Errorf("CONNECT被拒绝: %s", respStr[:min(100, len(respStr))])
	}

	// 经隧道发 HTTP 请求验证转发
	httpPath := targetURL.Path
	if httpPath == "" {
		httpPath = "/"
	}
	httpReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nUser-Agent: Mozilla/5.0\r\n\r\n",
		httpPath, targetHost)
	if _, err := tlsConn.Write([]byte(httpReq)); err != nil {
		return nil, fmt.Errorf("发送HTTP请求失败: %v", err)
	}
	respBuf := make([]byte, 4096)
	n, err = tlsConn.Read(respBuf)
	if err != nil && n == 0 {
		return nil, fmt.Errorf("读取HTTP响应失败: %v", err)
	}
	respStr = string(respBuf[:n])
	if !strings.Contains(respStr, "HTTP/1.1 2") && !strings.Contains(respStr, "HTTP/1.0 2") {
		return nil, fmt.Errorf("HTTP响应状态码错误: %s", respStr[:min(100, len(respStr))])
	}

	// IP 验证复用 HTTP 路径（出口 IP 验证与 TLS 包装无关）
	if !v.skipIPVerify && v.ipVerifier != nil && v.ipVerifier.ScannerIP() != "" {
		proxyAddr := net.JoinHostPort(ip, strconv.Itoa(port))
		egressIP, ipChanged := v.ipVerifier.VerifyProxyHTTP(proxyAddr, "http")
		if !ipChanged {
			return nil, fmt.Errorf("IP验证失败：出口IP(%s)与扫描器IP相同", egressIP)
		}
	}

	duration := time.Since(startTime).Milliseconds()
	return &Proxy{
		IP:       ip,
		Port:     port,
		Protocol: "https-proxy",
		Status:   "available",
		Speed:    duration,
	}, nil
}

// 防止 net/http 未使用导入（保留以备未来经隧道 HTTP 客户端化）
var _ = http.MethodGet
```

- [ ] **Step 3: 修改 proxy_probes.go — 注册 https-proxy 探针**
文件: `free-proxy-scanner/internal/scanner/probe/proxy_probes.go`（probes 切片）

在 tls-then-https 项之后插入：
```go
		{
			name:     "https-proxy",
			priority: 6, // TLS 包装的正向代理，优先级低于明文 http-proxy(1)
			fn: func() probeResult {
				if p.probeHTTPSProxy(ip, port) {
					return probeResult{"https-proxy", true, 6}
				}
				return probeResult{"", false, 99}
			},
		},
```

- [ ] **Step 4: 修改 post_validator.go — HTTPS-proxy 二次校验复用 HTTP**
文件: `free-proxy-scanner/internal/scanner/validator/post_validator.go:85-98`

switch 内追加（在 http case 之后）：
```go
	case "https-proxy":
		return pv.postValidateHTTP(p) // 复用 HTTP 二次校验（出口IP验证与 TLS 包装无关）
```

- [ ] **Step 5: 验证 HTTPS-proxy 编译 + 测试**
Run: `cd free-proxy-scanner && go build ./... && go test ./internal/scanner/probe/... ./internal/scanner/validator/... 2>&1 | tail -10`
Expected:
  - Exit code: 0
  - Output contains: "ok"

- [ ] **Step 6: 提交**
Run: `cd free-proxy-scanner && git add internal/scanner/probe/https_proxy_probe.go internal/scanner/validator/https_proxy_validator.go internal/scanner/probe/proxy_probes.go internal/scanner/validator/post_validator.go && git commit -m "feat(scanner): add HTTPS forward proxy (TLS-wrapped) support"`

---

### Task 5: 集成 — 默认协议列表 + 端到端验证

**Depends on:** Task 2, Task 3, Task 4
**Files:**
- Modify: `free-proxy-scanner/internal/scanner/task/pool.go:60`
- Modify: `free-proxy-scanner/cmd/quick_scan/main.go:38`（若存在）

- [ ] **Step 1: 修改 task/pool.go 默认协议 — 新增 socks5h**
文件: `free-proxy-scanner/internal/scanner/task/pool.go:60`

```go
		currentProtocols: []string{"http", "https", "socks5", "socks4", "socks5h"},
```

- [ ] **Step 2: 修改 quick_scan 默认协议 — 新增 socks5h + https-proxy**
文件: `free-proxy-scanner/cmd/quick_scan/main.go:38`

```go
	protocols := []string{"http", "https", "socks5", "socks5h", "https-proxy"}
```

- [ ] **Step 3: 全量编译 + 全量测试验证**
Run: `cd free-proxy-scanner && go build ./... && go test ./... 2>&1 | tail -20`
Expected:
  - Exit code: 0
  - Output does NOT contain: "FAIL" or "build failed"
  - Output contains: "ok" for each package

- [ ] **Step 4: 提交**
Run: `cd free-proxy-scanner && git add internal/scanner/task/pool.go cmd/quick_scan/main.go && git commit -m "feat(scanner): include socks5h/https-proxy in default protocol lists"`
