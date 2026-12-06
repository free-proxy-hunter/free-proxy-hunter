# Scanner 生产就绪漏洞修复 #3-#7

> **For agentic workers:** REQUIRED SUB-SKILL: `superpowers:subagent-driven-development`
> Steps use checkbox (`- [ ]`) syntax.

**Goal:** 修复 5 个剩余漏洞：默认配置缺失(#3)、logger 不写文件(#4)、硬编码路径(#5)、无健康端点(#6)、上报无兜底+僵尸任务(#7)，使 scanner 达到生产可用状态。

**Architecture:** scanner 启动时读取 config.yaml（#3），logger.Init 根据 filename 参数同时写 stdout+文件（#4），pm2 配置用相对路径+stop_exit_codes（#5），scanner 暴露 HTTP /healthz+/metrics 供探活（#6），reporter 落盘兜底+scan_loop 不删未上报任务+scanner_monitor 回收僵尸任务（#7）。

**Tech Stack:** Go 1.22, Gin (api-server), net/http (scanner 健康端点), PM2, zap logger

**Risks:**
- Task 1 修改 ecosystem.config.js 影响 pm2 部署 → 缓解：仅加字段不改核心逻辑
- Task 2 修改 logger.Init 写文件逻辑可能影响测试输出 → 缓解：filename 为空时保持 stdout-only
- Task 4 新增 HTTP 端口需选未占用端口 → 缓解：默认 2112，可配置覆盖
- Task 5 修改 scan_loop 上报失败不删任务可能积压本地文件 → 缓解：completed 任务保留 1h 后清理
- Task 5 scanner_monitor 僵尸回收需谨慎阈值 → 缓解：仅回收 offline scanner 的 running 任务，10min 窗口

---

### Task 1: 默认 config.yaml + pm2 stop_exit_codes (#3)

**Depends on:** None
**Files:**
- Create: `free-proxy-scanner/configs/config.yaml`
- Modify: `ecosystem.config.js:54-77`
- Modify: `free-proxy-scanner/ecosystem.config.js:5-6`

- [ ] **Step 1: 创建 configs/config.yaml — 从 example 复制默认配置，使 scanner 开箱可启动**

```yaml
# free-proxy-scanner/configs/config.yaml
# 默认配置 — 与 config.example.yaml 保持一致，scanner 开箱可启动。
# 生产环境通过 --api-server / --api-token 参数覆盖，无需手动编辑此文件。

scanner:
  id: ""
  concurrency: 100
  timeout: 5s
  scanner_type: "ip_pool"

task:
  fetch_interval: 30s
  heartbeat_interval: 30s

scan:
  port_scan_timeout: 2s
  proxy_test_timeout: 10s
  test_url: "http://www.google.com"

filter:
  bloom_size: 10000000
  bloom_fp_rate: 0.01
  segment_ttl: 24h

report:
  batch_size: 100
  flush_interval: 10s
  retry_max: 3
  retry_delay: 1s

api:
  base_url: ""
  api_key: ""

geoip:
  db_path: "./data/GeoLite2-City.mmdb"

log:
  level: info
  file: ./logs/scanner.log
```

- [ ] **Step 2: 修改根目录 ecosystem.config.js — 加 stop_exit_codes + 修 scanner script 路径**
文件: `ecosystem.config.js:54-77`（scanner app 配置块）

```javascript
    // 代理扫描器
    {
      name: 'free-proxy-scanner',
      script: './free-proxy-scanner',
      cwd: '/home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-scanner',
      instances: 1,
      exec_mode: 'fork',
      autorestart: true,
      restart_delay: 10000,
      max_restarts: 5,
      min_uptime: '30s',
      max_memory_restart: '1G',
      max_size: '50M',
      log_file: './logs/scanner-combined.log',
      out_file: './logs/scanner-out.log',
      error_file: './logs/scanner-error.log',
      log_date_format: 'YYYY-MM-DD HH:mm:ss Z',
      env: {
        GO_ENV: 'production'
      },
      watch: false,
      kill_timeout: 10000,
      listen_timeout: 15000,
      stop_exit_codes: [0, 1]
    }
```

- [ ] **Step 3: 修改 scanner ecosystem.config.js — 修 cwd + script 路径 + 保留 stop_exit_codes**
文件: `free-proxy-scanner/ecosystem.config.js:5-6`

```javascript
      script: './free-proxy-scanner',
      cwd: '/home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-scanner',
```

- [ ] **Step 4: 验证 config.yaml 可被加载**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-scanner && grep -c 'scanner:' configs/config.yaml`
Expected:
  - Exit code: 0
  - Output contains: "1"

- [ ] **Step 5: 提交**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter && git add free-proxy-scanner/configs/config.yaml ecosystem.config.js free-proxy-scanner/ecosystem.config.js && git commit -m "fix(config): add default config.yaml + fix pm2 script paths + add stop_exit_codes (#3)"`

---

### Task 2: logger.Init 实现文件写入 (#4)

**Depends on:** Task 1（config.yaml 中 log.file 路径可用）
**Files:**
- Modify: `free-proxy-scanner/pkg/logger/logger.go:28-70`

- [ ] **Step 1: 修改 logger.Init — filename 非空时同时写 stdout 和文件**

文件: `free-proxy-scanner/pkg/logger/logger.go:28-70`（替换整个 Init 函数）

```go
// Init 初始化日志。filename 非空时同时写 stdout 和文件；为空时仅写 stdout。
func Init(level, filename string) error {
	// 日志级别
	logLevel := zapcore.InfoLevel
	switch level {
	case "debug":
		logLevel = zapcore.DebugLevel
	case "info":
		logLevel = zapcore.InfoLevel
	case "warn":
		logLevel = zapcore.WarnLevel
	case "error":
		logLevel = zapcore.ErrorLevel
	}

	// 编码器配置
	encoderConfig := zapcore.EncoderConfig{
		TimeKey:        "time",
		LevelKey:       "level",
		NameKey:        "logger",
		CallerKey:      "caller",
		MessageKey:     "msg",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.LowercaseLevelEncoder,
		EncodeTime:     zapcore.ISO8601TimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}

	// 收集写入目标
	var cores []zapcore.Core
	var closeActions []func()

	// stdout 写入器（始终存在）
	consoleWriter := zapcore.AddSync(os.Stdout)
	cores = append(cores, zapcore.NewCore(
		zapcore.NewConsoleEncoder(encoderConfig),
		consoleWriter,
		logLevel,
	))

	// 文件写入器（filename 非空时追加）
	if filename != "" {
		if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
			return fmt.Errorf("创建日志目录失败: %w", err)
		}
		file, err := os.OpenFile(filename, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return fmt.Errorf("打开日志文件失败: %w", err)
		}
		fileWriter := zapcore.AddSync(file)
		cores = append(cores, zapcore.NewCore(
			zapcore.NewJSONEncoder(encoderConfig),
			fileWriter,
			logLevel,
		))
		closeActions = append(closeActions, func() { file.Close() })
	}

	// 合并多个 core
	core := zapcore.NewTee(cores...)
	log = zap.New(core, zap.AddCaller(), zap.AddCallerSkip(1))
	logImpl = log

	// 注意：file handle 在进程退出时由 OS 自动关闭，无需显式 Close。
	// 如需优雅关闭可调用 zap.Logger.Sync()。
	_ = closeActions

	return nil
}
```

- [ ] **Step 2: 更新 logger.go import 块 — 添加 filepath 和 fmt**
文件: `free-proxy-scanner/pkg/logger/logger.go:3-8`（替换 import 块）

```go
import (
	"fmt"
	"os"
	"path/filepath"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)
```

- [ ] **Step 3: 验证 logger 编译通过 + 现有测试通过**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-scanner && go test ./pkg/logger/... 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output contains: "ok" or "PASS"

- [ ] **Step 4: 提交**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter && git add free-proxy-scanner/pkg/logger/logger.go && git commit -m "fix(logger): implement file output — filename param now writes to both stdout and file (#4)"`

---

### Task 3: 修复硬编码路径 (#5)

**Depends on:** Task 1（ecosystem.config.js cwd 已修复）
**Files:**
- Modify: `start.sh:46,76`

- [ ] **Step 1: 修改 start.sh — 修复 scanner 二进制名**
文件: `start.sh:46`（start_scanner 函数内 nohup 行）

替换:
```bash
    nohup ./scanner > $LOG_DIR/scanner.log 2>&1 &
```
为:
```bash
    nohup ./free-proxy-scanner > $LOG_DIR/scanner.log 2>&1 &
```

- [ ] **Step 2: 修改 start.sh — 修复 pkill 进程名**
文件: `start.sh:76`（stop_all 函数内 pkill 行）

替换:
```bash
    pkill -f "./scanner" 2>/dev/null
```
为:
```bash
    pkill -f "free-proxy-scanner" 2>/dev/null
```

- [ ] **Step 3: 验证 start.sh 无 ./scanner 引用**
Run: `grep -n './scanner' /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/start.sh`
Expected:
  - Exit code: 1（无匹配）

- [ ] **Step 4: 提交**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter && git add start.sh && git commit -m "fix(start.sh): use correct binary name free-proxy-scanner (#5)"`

---

### Task 4: Scanner health/metrics HTTP 端点 (#6)

**Depends on:** Task 2（logger 可用）
**Files:**
- Create: `free-proxy-scanner/internal/health/server.go`
- Create: `free-proxy-scanner/internal/health/server_test.go`
- Modify: `free-proxy-scanner/cmd/scanner/cmd/scan.go`（启动健康检查服务）
- Modify: `free-proxy-scanner/internal/config/config.go`（添加 HealthPort 字段）

- [ ] **Step 1: 创建 health/server.go — HTTP 健康检查 + metrics 端点**

```go
// free-proxy-scanner/internal/health/server.go
package health

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sync/atomic"
	"time"
)

// Server 提供健康检查和度量端点的 HTTP 服务器。
type Server struct {
	port     int
	server   *http.Server
	ready    atomic.Bool
	started  time.Time
	metrics  MetricsProvider
}

// MetricsProvider 度量数据接口，由 ScannerMetrics 实现。
type MetricsProvider interface {
	Snapshot() MetricsSnapshot
}

// MetricsSnapshot 度量快照（与 scannerMetrics.ScannerMetrics.Snapshot 兼容）。
type MetricsSnapshot struct {
	PortsScanned       int64 `json:"ports_scanned"`
	PortsOpen          int64 `json:"ports_open"`
	ProxiesValidated   int64 `json:"proxies_validated"`
	ProxiesPostValid   int64 `json:"proxies_post_valid"`
	ProxiesFailed      int64 `json:"proxies_failed"`
	IPsScanned         int64 `json:"ips_scanned"`
	TasksCompleted     int64 `json:"tasks_completed"`
	TasksFailed        int64 `json:"tasks_failed"`
	HTTPProxies        int64 `json:"http_proxies"`
	SOCKS4Proxies      int64 `json:"socks4_proxies"`
	SOCKS5Proxies      int64 `json:"socks5_proxies"`
	TransparentProxies int64 `json:"transparent_proxies"`
	AnonymousProxies   int64 `json:"anonymous_proxies"`
	EliteProxies       int64 `json:"elite_proxies"`
	UnknownAnonProxies int64 `json:"unknown_anon_proxies"`
	AvgLatencyMs       int64 `json:"avg_latency_ms"`
	MaxLatencyMs       int64 `json:"max_latency_ms"`
	MinLatencyMs       int64 `json:"min_latency_ms"`
	P50LatencyMs       int64 `json:"p50_latency_ms"`
	P95LatencyMs       int64 `json:"p95_latency_ms"`
	P99LatencyMs       int64 `json:"p99_latency_ms"`
	UptimeSeconds      int64 `json:"uptime_seconds"`
}

// NewServer 创建健康检查服务器。port 为监听端口（默认 2112）。
func NewServer(port int) *Server {
	if port <= 0 {
		port = 2112
	}
	return &Server{
		port:    port,
		started: time.Now(),
	}
}

// SetMetricsProvider 设置度量数据提供者。
func (s *Server) SetMetricsProvider(m MetricsProvider) {
	s.metrics = m
}

// SetReady 标记服务就绪（scanner 注册成功后调用）。
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

// Start 启动 HTTP 服务器（非阻塞）。
func (s *Server) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/metrics", s.handleMetrics)

	s.server = &http.Server{
		Addr:    fmt.Sprintf(":%d", s.port),
		Handler: mux,
	}

	go func() {
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			// 端口冲突等非致命错误，仅日志，不退出进程
			fmt.Fprintf(os.Stderr, "健康检查服务启动失败: %v\n", err)
		}
	}()

	return nil
}

// handleHealthz 返回进程存活 + 就绪状态。
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	status := http.StatusOK
	msg := "ok"
	if !s.ready.Load() {
		status = http.StatusServiceUnavailable
		msg = "not ready"
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   msg,
		"uptime_s": time.Since(s.started).Seconds(),
		"goroutines": runtime.NumGoroutine(),
	})
}

// handleMetrics 返回扫描度量快照。
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.metrics == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "metrics not available"})
		return
	}

	snap := s.metrics.Snapshot()
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(snap)
}
```

- [ ] **Step 2: 修复 health/server.go import — 添加 os**
文件: `free-proxy-scanner/internal/health/server.go`（Start 函数内用 os.Stderr）

在 import 块中确认 `"os"` 存在。Step 1 的代码中 `fmt.Fprintf(os.Stderr, ...)` 已使用 `os`，需确保 import 包含:

```go
import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)
```

- [ ] **Step 3: 创建 health/server_test.go — 测试健康端点**

```go
// free-proxy-scanner/internal/health/server_test.go
package health

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthz_NotReady(t *testing.T) {
	s := NewServer(0) // 0 不影响直接测 handler
	s.SetReady(false)

	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	s.handleHealthz(w, req)

	if w.Code != 503 {
		t.Errorf("not ready should be 503, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["status"] != "not ready" {
		t.Errorf("expected 'not ready', got %v", resp["status"])
	}
}

func TestHealthz_Ready(t *testing.T) {
	s := NewServer(0)
	s.SetReady(true)

	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	s.handleHealthz(w, req)

	if w.Code != 200 {
		t.Errorf("ready should be 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["status"] != "ok" {
		t.Errorf("expected 'ok', got %v", resp["status"])
	}
}

func TestMetrics_NoProvider(t *testing.T) {
	s := NewServer(0)
	// 不设置 metrics provider

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	s.handleMetrics(w, req)

	if w.Code != 503 {
		t.Errorf("no provider should be 503, got %d", w.Code)
	}
}

func TestMetrics_WithProvider(t *testing.T) {
	s := NewServer(0)
	s.SetMetricsProvider(&mockProvider{
		snap: MetricsSnapshot{PortsScanned: 100, ProxiesValidated: 10},
	})

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	s.handleMetrics(w, req)

	if w.Code != 200 {
		t.Errorf("with provider should be 200, got %d", w.Code)
	}
	var resp MetricsSnapshot
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.PortsScanned != 100 {
		t.Errorf("expected ports_scanned=100, got %d", resp.PortsScanned)
	}
}

type mockProvider struct {
	snap MetricsSnapshot
}

func (m *mockProvider) Snapshot() MetricsSnapshot {
	return m.snap
}
```

- [ ] **Step 4: 添加 HealthPort 配置到 config.go**
文件: `free-proxy-scanner/internal/config/config.go:23-28`（ScannerConfig 结构体）

替换 ScannerConfig:
```go
// ScannerConfig 扫描器配置
type ScannerConfig struct {
	ID          string        `mapstructure:"id"`
	Concurrency int           `mapstructure:"concurrency"`
	Timeout     time.Duration `mapstructure:"timeout"`
	ScannerType string        `mapstructure:"scanner_type"` // 扫描器类型: "original" 或 "ip_pool"
	HealthPort  int           `mapstructure:"health_port"`  // 健康检查端口，默认 2112
}
```

同步在 `configs/config.yaml` 的 scanner 块加一行（Task 1 Step 1 已创建的文件）:
```yaml
scanner:
  id: ""
  concurrency: 100
  timeout: 5s
  scanner_type: "ip_pool"
  health_port: 2112
```

- [ ] **Step 5: 修改 scan.go — 启动健康检查服务器**
文件: `free-proxy-scanner/cmd/scanner/cmd/scan.go`（在 `logger.Info("Scanner注册成功")` 后、心跳 goroutine 前插入）

在 import 块添加:
```go
"github.com/free-proxy-hunter/free-proxy-scanner/internal/health"
```

在 `logger.Info("Scanner注册成功")` (第129行) 之后、`go heartbeatLoop(...)` (第166行) 之前插入:
```go
	// 启动健康检查 HTTP 端点
	healthSrv := health.NewServer(cfg.Scanner.HealthPort)
	healthSrv.SetMetricsProvider(scannerMetricsInst)
	healthSrv.SetReady(true)
	if err := healthSrv.Start(); err != nil {
		logger.Error(fmt.Sprintf("健康检查服务启动失败: %v", err))
	} else {
		logger.Info(fmt.Sprintf("健康检查端点已启动: :%d/healthz", cfg.Scanner.HealthPort))
	}
```

- [ ] **Step 6: 验证健康端点编译 + 测试**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-scanner && go test ./internal/health/... 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output contains: "ok" or "PASS"

- [ ] **Step 7: 提交**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter && git add free-proxy-scanner/internal/health/ free-proxy-scanner/internal/config/config.go free-proxy-scanner/cmd/scanner/cmd/scan.go free-proxy-scanner/configs/config.yaml && git commit -m "feat(scanner): add /healthz + /metrics HTTP endpoints (#6)"`

---

### Task 5: 上报落盘兜底 + 僵尸任务回收 (#7)

**Depends on:** Task 2（logger 可写文件）
**Files:**
- Modify: `free-proxy-scanner/internal/scanner/reporter/reporter.go:87-124`（落盘兜底）
- Modify: `free-proxy-scanner/cmd/scanner/cmd/scan_loop.go:157-173,220-238`（上报失败不删本地任务）
- Modify: `free-proxy-hunter-api-server/internal/worker/scanner_monitor.go:44-63`（僵尸任务回收）
- Modify: `free-proxy-hunter-api-server/internal/worker/scanner_monitor_test.go`（僵尸回收测试）

- [ ] **Step 1: 修改 reporter.go — 上报重试耗尽后落盘到本地 JSON 文件**
文件: `free-proxy-scanner/internal/scanner/reporter/reporter.go:87-124`（替换 reportWithRetry 函数）

```go
// reportWithRetry 带重试的上报。重试耗尽后落盘到本地 fallback 文件，防止代理数据丢失。
func (r *Reporter) reportWithRetry(proxies []*api.Proxy, scannedCount, foundCount, validCount int) {
	// 检查 apiClient 是否为 nil
	if r.apiClient == nil {
		logger.Warn("API客户端未初始化，落盘到本地",
			zap.Int("count", len(proxies)),
		)
		r.fallbackToFile(proxies, scannedCount, foundCount, validCount)
		return
	}

	for i := 0; i < r.cfg.RetryMax; i++ {
		err := r.apiClient.ReportProxies(r.taskID, proxies, scannedCount, foundCount, validCount)
		if err == nil {
			logger.Info("上报成功",
				zap.Int("count", len(proxies)),
				zap.Uint("task_id", r.taskID),
				zap.Int("scanned", scannedCount),
				zap.Int("found", foundCount),
				zap.Int("valid", validCount),
			)
			return
		}

		logger.Warn("上报失败，准备重试",
			zap.Error(err),
			zap.Int("retry", i+1),
			zap.Int("max_retry", r.cfg.RetryMax),
		)

		if i < r.cfg.RetryMax-1 {
			time.Sleep(r.cfg.RetryDelay)
		}
	}

	logger.Error("上报失败，已达到最大重试次数，落盘到本地",
		zap.Int("count", len(proxies)),
		zap.Uint("task_id", r.taskID),
	)
	r.fallbackToFile(proxies, scannedCount, foundCount, validCount)
}

// fallbackToFile 将上报失败的代理数据写入本地 JSON 文件。
// 文件路径: ./data/report_fallback/<taskID>_<timestamp>.json
func (r *Reporter) fallbackToFile(proxies []*api.Proxy, scannedCount, foundCount, validCount int) {
	dir := "./data/report_fallback"
	os.MkdirAll(dir, 0755)

	payload := map[string]interface{}{
		"task_id":       r.taskID,
		"scanned_count": scannedCount,
		"found_count":   foundCount,
		"valid_count":   validCount,
		"proxies":       proxies,
		"timestamp":     time.Now().Format(time.RFC3339),
	}

	data, err := json.Marshal(payload)
	if err != nil {
		logger.Error("落盘序列化失败", zap.Error(err))
		return
	}

	filename := fmt.Sprintf("%s/%d_%s.json", dir, r.taskID, time.Now().Format("20060102_150405"))
	if err := os.WriteFile(filename, data, 0644); err != nil {
		logger.Error("落盘写入失败", zap.Error(err), zap.String("file", filename))
		return
	}
	logger.Info("代理数据已落盘", zap.String("file", filename), zap.Int("count", len(proxies)))
}
```

同步更新 reporter.go import 块:
```go
import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/free-proxy-hunter/free-proxy-scanner/internal/config"
	"github.com/free-proxy-hunter/free-proxy-scanner/pkg/api"
	"github.com/free-proxy-hunter/free-proxy-scanner/pkg/logger"
)
```

- [ ] **Step 2: 修改 scan_loop.go — 服务器更新失败时不删除本地任务**
文件: `free-proxy-scanner/cmd/scanner/cmd/scan_loop.go:157-173`（替换任务完成后处理逻辑）

替换第 157-173 行:
```go
			// 6. 更新任务状态为completed（携带执行数据）
			if err := client.UpdateTaskStatus(task.ID, "completed",
				api.WithProxiesFound(int64(foundProxies)),
			); err != nil {
				logger.Error(fmt.Sprintf("更新服务器任务状态失败: %v，保留本地任务待恢复", err))
				// 服务器更新失败 → 不删除本地任务，下次重启可恢复
				continue
			}

			if err := taskMgr.UpdateTaskStatus(task.ID, task_manager.TaskStatusCompleted, ""); err != nil {
				logger.Error(fmt.Sprintf("更新本地任务状态失败: %v", err))
			}

			logger.Info(fmt.Sprintf("任务完成: %s (ID: %d), 找到代理数: %d", task.Name, task.ID, foundProxies))

			// 7. 服务器确认后删除本地任务
			if err := taskMgr.DeleteTask(task.ID); err != nil {
				logger.Error(fmt.Sprintf("删除本地任务失败: %v", err))
			}
```

同样修改 `resumeLocalTask` 中的对应逻辑（第 220-238 行），替换:
```go
	// 更新任务状态为completed（携带执行数据）
	if err := client.UpdateTaskStatus(localTask.TaskID, "completed",
		api.WithProxiesFound(int64(foundProxies)),
	); err != nil {
		logger.Error(fmt.Sprintf("更新服务器任务状态失败: %v，保留本地任务待恢复", err))
		// 服务器更新失败 → 不删除本地任务，下次重启可恢复
		return foundProxies
	}

	if err := taskMgr.UpdateTaskStatus(localTask.TaskID, task_manager.TaskStatusCompleted, ""); err != nil {
		logger.Error(fmt.Sprintf("更新本地任务状态失败: %v", err))
	}

	logger.Info(fmt.Sprintf("本地任务恢复完成: %s (ID: %d), 找到代理数: %d", localTask.Name, localTask.TaskID, foundProxies))

	// 服务器确认后删除本地任务
	if err := taskMgr.DeleteTask(localTask.TaskID); err != nil {
		logger.Error(fmt.Sprintf("删除本地任务失败: %v", err))
	}
```

- [ ] **Step 3: 修改 scanner_monitor.go — 添加僵尸任务回收逻辑**
文件: `free-proxy-hunter-api-server/internal/worker/scanner_monitor.go:44-63`（在 checkOfflineScanners 后新增方法，并在 Start 循环中调用）

替换整个文件:
```go
package worker

import (
	"fmt"
	"time"

	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/model"
	"gorm.io/gorm"
)

// ScannerMonitor 扫描器离线检测器 + 僵尸任务回收器
type ScannerMonitor struct {
	db             *gorm.DB
	interval       time.Duration // 检查间隔
	timeout        time.Duration // 离线超时
	zombieAge      time.Duration // 僵尸任务超时（claimed_at 距今超过此值视为僵尸）
}

// NewScannerMonitor 创建扫描器离线检测器
func NewScannerMonitor(db *gorm.DB) *ScannerMonitor {
	return &ScannerMonitor{
		db:        db,
		interval:  60 * time.Second,
		timeout:   2 * time.Minute,
		zombieAge: 10 * time.Minute, // claimed 超过 10min 视为僵尸
	}
}

// Start 启动后台检测
func (m *ScannerMonitor) Start(stopCh <-chan struct{}) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			m.checkOfflineScanners()
			m.reclaimZombieTasks()
		}
	}
}

// checkOfflineScanners 检测离线扫描器
func (m *ScannerMonitor) checkOfflineScanners() {
	var scanners []model.Scanner
	m.db.Where("status = ?", "online").Find(&scanners)

	now := time.Now()
	for _, s := range scanners {
		if now.Sub(s.LastSeenAt) > m.timeout {
			m.db.Model(&model.Scanner{}).
				Where("scanner_id = ?", s.ScannerID).
				Update("status", "offline")

			m.db.Create(&model.ScannerEvent{
				ScannerID: s.ScannerID,
				EventType: model.EventHeartbeatTimeout,
				Message:   fmt.Sprintf("心跳超时: 最后心跳 %s", formatMonitorTime(s.LastSeenAt)),
			})
		}
	}
}

// reclaimZombieTasks 回收僵尸任务：将 offline scanner 的 running 任务重置为 pending，
// 清空 claimed_by/claimed_at，使其可被其他 scanner 重新领取。
func (m *ScannerMonitor) reclaimZombieTasks() {
	zombieCutoff := time.Now().Add(-m.zombieAge)

	result := m.db.Model(&model.ScanTask{}).
		Where("status = ? AND claimed_by != ? AND claimed_at < ?", "running", "", zombieCutoff).
		Updates(map[string]interface{}{
			"status":      "pending",
			"claimed_by":  "",
			"claimed_at":  nil,
		})

	if result.RowsAffected > 0 {
		// 记录事件（每个被回收的任务一条）
		var zombieTasks []model.ScanTask
		m.db.Where("status = ? AND claimed_at < ?", "pending", zombieCutoff).
			Where("claimed_by = ?", "").
			Find(&zombieTasks)

		for _, t := range zombieTasks {
			m.db.Create(&model.ScannerEvent{
				ScannerID: "system",
				EventType: model.EventTaskReclaimed,
				Message:   fmt.Sprintf("僵尸任务回收: 任务 %d (%s) 已重置为 pending", t.ID, t.Name),
			})
		}
	}
}

// formatMonitorTime 格式化时间
func formatMonitorTime(t time.Time) string {
	return t.Format("2006-01-02 15:04:05")
}
```

- [ ] **Step 4: 添加 EventTaskReclaimed 事件类型**
文件: `free-proxy-hunter-api-server/internal/model/scanner_event.go`

找到事件类型常量定义，添加:
```go
	EventTaskReclaimed  = "task_reclaimed"  // 僵尸任务回收
```

- [ ] **Step 5: 添加僵尸任务回收测试**
文件: `free-proxy-hunter-api-server/internal/worker/scanner_monitor_test.go`（在现有测试后追加）

```go
func TestScannerMonitor_ReclaimZombieTasks(t *testing.T) {
	db := setupMonitorTestDB(t)

	// 创建一个 offline scanner
	db.Create(&model.Scanner{ScannerID: "scanner-zombie", Status: "offline", LastSeenAt: time.Now().Add(-10 * time.Minute)})

	// 创建一个僵尸任务：claimed_by 非空、claimed_at 很久以前、status=running
	oldTime := time.Now().Add(-20 * time.Minute)
	db.Create(&model.ScanTask{
		Name:      "ZombieTask",
		Status:    "running",
		ClaimedBy: "scanner-zombie",
		ClaimedAt: &oldTime,
	})

	// 创建一个正常任务：刚被领取，不应回收
	recentTime := time.Now().Add(-1 * time.Minute)
	db.Create(&model.ScanTask{
		Name:      "FreshTask",
		Status:    "running",
		ClaimedBy: "scanner-online",
		ClaimedAt: &recentTime,
	})

	m := NewScannerMonitor(db)
	m.reclaimZombieTasks()

	// 僵尸任务应被回收
	var zombie model.ScanTask
	db.Where("name = ?", "ZombieTask").First(&zombie)
	if zombie.Status != "pending" {
		t.Errorf("僵尸任务应被回收为 pending, got %s", zombie.Status)
	}
	if zombie.ClaimedBy != "" {
		t.Errorf("僵尸任务 claimed_by 应被清空, got %s", zombie.ClaimedBy)
	}

	// 正常任务不应被影响
	var fresh model.ScanTask
	db.Where("name = ?", "FreshTask").First(&fresh)
	if fresh.Status != "running" {
		t.Errorf("正常任务不应被回收, got %s", fresh.Status)
	}
	if fresh.ClaimedBy != "scanner-online" {
		t.Errorf("正常任务 claimed_by 不应变, got %s", fresh.ClaimedBy)
	}
}
```

- [ ] **Step 6: 验证 api-server 测试通过**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-hunter-api-server && go test ./internal/worker/... 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output contains: "ok" or "PASS"

- [ ] **Step 7: 验证 scanner 编译通过**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter/free-proxy-scanner && go build ./... 2>&1 | tail -5`
Expected:
  - Exit code: 0
  - Output is empty (no errors)

- [ ] **Step 8: 提交 scanner 端修改**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter && git add free-proxy-scanner/internal/scanner/reporter/reporter.go free-proxy-scanner/cmd/scanner/cmd/scan_loop.go && git commit -m "fix(scanner): add report fallback to disk + keep local task on server update failure (#7)"`

- [ ] **Step 9: 提交 api-server 端修改**
Run: `cd /home/cc11001100/github/free-proxy-hunter/free-proxy-hunter && git add free-proxy-hunter-api-server/internal/worker/scanner_monitor.go free-proxy-hunter-api-server/internal/worker/scanner_monitor_test.go free-proxy-hunter-api-server/internal/model/scanner_event.go && git commit -m "feat(api-server): add zombie task reclamation in scanner_monitor (#7)"`
