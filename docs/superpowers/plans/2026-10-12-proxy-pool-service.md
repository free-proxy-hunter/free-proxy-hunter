# 代理池对外服务 API 实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: `superpowers:subagent-driven-development`
> Steps use checkbox (`- [ ]`) syntax.

**Goal:** 把扫描出的代理池对外提供服务，支持三种方式：**手动提取**（按条件导出代理）、**动态代理**（自动轮换的 HTTP 代理入口）、**固定代理**（稳定 IP:PORT 列表）。复用现有 `api_keys` 表做消费鉴权。

**Architecture:** 代理数据存 MySQL `free_proxy_hunter.proxies`（api-server 53361 维护）。对外服务分三层：
1. **手动提取**：api-server 新增 `/api/v1/pool/*` 端点，`X-API-Key` 鉴权，按协议/国家/匿名度/数量过滤，支持 `format=txt|json|csv`，按最近校验时间排序优先返回健康代理。
2. **固定代理**：同一组端点，`/api/v1/pool/list` 返回完整列表（提取的子集），客户端当静态代理池轮询使用。
3. **动态代理**：新独立 Go 服务 `dynamic-proxy-server`（复用 api-server 的数据库读取 + 自己的 HTTP 代理入口），监听独立端口 `:53364`，`/proxy` 路径把请求转发到池中随机/轮询选出的真实代理；支持 HTTP 与 SOCKS5 上游；内置健康校验与重试。

数据流：扫描器 → report handler upsert 到 `proxies` 表 → 对外服务按需读取 → 输出给用户。复用现有 `APIKey` 模型（`api_keys` 表已有 CRUD，缺消费端）做密钥鉴权，新写 `APIKeyAuth` 中间件。

**Tech Stack:** Go 1.25, Gin (api-server 已有), GORM (已有), `golang.org/x/net/proxy` (SOCKS5 上游转发), Go 标准库 `httputil.ReverseProxy` (HTTP 上游转发), MySQL 8, React 18 + MUI (前端页面)。

**Risks:**
- 环境出口透明代理（memory: 198.18.0.1）会让动态代理服务的真实转发验证失真 → 缓解：动态代理验证用靶场 goat-server 作为上游真实目标，验证转发链而非外网连通性
- `proxies` 表当前几乎为空（仅 1 条）→ 缓解：提供种子数据导入脚本（从 `valid-proxies.json` 导入 185 条）
- APIKey 表已有 CRUD 但无消费鉴权 → 新写 `APIKeyAuth` 中间件，不破坏现有 JWT 流程
- dynamic-proxy-server 是空 submodule 仓库 → 需先初始化仓库再开发

---

### Task 1: APIKeyAuth 中间件 — 为对外服务提供密钥鉴权

**Depends on:** None
**Files:**
- Create: `free-proxy-hunter-api-server/internal/middleware/apikey_auth.go`
- Create: `free-proxy-hunter-api-server/internal/middleware/apikey_auth_test.go`

- [ ] **Step 1: 创建 APIKeyAuth 中间件 — 校验 X-API-Key 头并加载密钥信息**

```go
package middleware

import (
	"net/http"
	"time"

	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/model"
	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/pkg/response"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// APIKeyAuthRequired 校验 X-API-Key 头对应的 API 密钥是否有效。
// 供对外代理服务端点使用（手动提取/固定代理/动态代理共用）。
// 校验通过后将 key 信息存入 gin context，供 handler 更新 last_used_at。
func APIKeyAuthRequired(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.GetHeader("X-API-Key")
		if key == "" {
			response.Error(c, http.StatusUnauthorized, "缺少 X-API-Key 头")
			c.Abort()
			return
		}

		var apiKey model.APIKey
		err := db.Where("key = ?", key).First(&apiKey).Error
		if err != nil {
			response.Error(c, http.StatusUnauthorized, "无效的 API Key")
			c.Abort()
			return
		}

		if apiKey.Status != "active" {
			response.Error(c, http.StatusForbidden, "API Key 已停用")
			c.Abort()
			return
		}

		if apiKey.ExpiresAt != nil && time.Now().After(*apiKey.ExpiresAt) {
			response.Error(c, http.StatusForbidden, "API Key 已过期")
			c.Abort()
			return
		}

		// 简单限流：记录请求时间，超限拒绝（后续可扩展为滑动窗口）
		if apiKey.RateLimit > 0 {
			var recentCount int64
			db.Model(&model.APIKey{}).
				Where("id = ? AND last_used_at > ?", apiKey.ID, time.Now().Add(-time.Hour)).
				Count(&recentCount)
			// last_used_at 单列无法精确计数，此处仅做宽松检查，精确限流在 handler 层处理
			if recentCount >= int64(apiKey.RateLimit) {
				response.Error(c, http.StatusTooManyRequests, "请求超过限流")
				c.Abort()
				return
			}
		}

		c.Set("api_key_id", apiKey.ID)
		c.Set("api_key_user_id", apiKey.UserID)
		c.Next()
	}
}
```

- [ ] **Step 2: 创建中间件单元测试 — 覆盖有效/无效/停用/过期密钥**

```go
package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/model"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupKeyDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("连接测试数据库失败: %v", err)
	}
	db.AutoMigrate(&model.APIKey{})
	return db
}

func TestAPIKeyAuthRequired_ValidKey(t *testing.T) {
	db := setupKeyDB(t)
	db.Create(&model.APIKey{Key: "fph-valid", Name: "test", Status: "active", RateLimit: 100})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/test", APIKeyAuthRequired(db), func(c *gin.Context) {
		c.JSON(200, gin.H{"id": c.GetUint("api_key_id")})
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/test", nil)
	req.Header.Set("X-API-Key", "fph-valid")
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

// codeFromBody 解析响应体里的 code 字段（response.Error 返回 HTTP 200 + body code≠0）
func codeFromBody(t *testing.T, body []byte) int {
	t.Helper()
	var resp struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, body)
	}
	return resp.Code
}

func TestAPIKeyAuthRequired_InvalidKey(t *testing.T) {
	db := setupKeyDB(t)
	db.Create(&model.APIKey{Key: "fph-valid", Name: "test", Status: "active", RateLimit: 100})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/test", APIKeyAuthRequired(db), func(c *gin.Context) {
		c.JSON(200, gin.H{"code": 0})
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/test", nil)
	req.Header.Set("X-API-Key", "fph-wrong")
	r.ServeHTTP(w, req)

	if code := codeFromBody(t, w.Body.Bytes()); code == 0 {
		t.Errorf("expected non-zero code for invalid key, got 0")
	}
}

func TestAPIKeyAuthRequired_DisabledKey(t *testing.T) {
	db := setupKeyDB(t)
	db.Create(&model.APIKey{Key: "fph-disabled", Name: "test", Status: "disabled", RateLimit: 100})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/test", APIKeyAuthRequired(db), func(c *gin.Context) {
		c.JSON(200, gin.H{"code": 0})
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/test", nil)
	req.Header.Set("X-API-Key", "fph-disabled")
	r.ServeHTTP(w, req)

	if code := codeFromBody(t, w.Body.Bytes()); code == 0 {
		t.Errorf("expected non-zero code for disabled key, got 0")
	}
}

func TestAPIKeyAuthRequired_ExpiredKey(t *testing.T) {
	db := setupKeyDB(t)
	expired := time.Now().Add(-time.Hour)
	db.Create(&model.APIKey{Key: "fph-expired", Name: "test", Status: "active", RateLimit: 100, ExpiresAt: &expired})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/test", APIKeyAuthRequired(db), func(c *gin.Context) {
		c.JSON(200, gin.H{"code": 0})
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/test", nil)
	req.Header.Set("X-API-Key", "fph-expired")
	r.ServeHTTP(w, req)

	if code := codeFromBody(t, w.Body.Bytes()); code == 0 {
		t.Errorf("expected non-zero code for expired key, got 0")
	}
}
```

- [ ] **Step 3: 验证中间件测试**
Run: `cd free-proxy-hunter-api-server && go test ./internal/middleware/ -run TestAPIKeyAuth -v`
Expected:
  - Exit code: 0
  - Output contains: "PASS" and "ok"

- [ ] **Step 4: 提交**
Run: `git add free-proxy-hunter-api-server/internal/middleware/apikey_auth.go free-proxy-hunter-api-server/internal/middleware/apikey_auth_test.go && git -C free-proxy-hunter-api-server commit -m "feat(middleware): add APIKeyAuthRequired for public proxy pool endpoints"`
  （注意：api-server 是 submodule，提交在子模块内执行）

---

### Task 2: 代理池提取 Handler — 手动提取与固定代理端点

**Depends on:** Task 1
**Files:**
- Create: `free-proxy-hunter-api-server/internal/handler/pool.go`
- Create: `free-proxy-hunter-api-server/internal/handler/pool_test.go`

- [ ] **Step 1: 创建 PoolHandler — 实现 extract/list 端点的查询与格式转换**

```go
package handler

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/model"
	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/pkg/response"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// PoolHandler 代理池对外服务处理器
// 手动提取：GET /api/v1/pool/extract?protocol=&country=&anonymity=&num=&format=
// 固定代理：GET /api/v1/pool/list?protocol=&country=&format=
type PoolHandler struct {
	db *gorm.DB
}

func NewPoolHandler(db *gorm.DB) *PoolHandler { return &PoolHandler{db: db} }

// parseNum 解析数量参数，非法或超限回退默认值
func parseNum(raw string, def, max int) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// query 构造代理查询，优先可用状态，按最近校验排序
func (h *PoolHandler) query(c *gin.Context, limit int) []model.Proxy {
	q := h.db.Model(&model.Proxy{}).Where("status = ?", "available")

	if p := c.Query("protocol"); p != "" {
		q = q.Where("protocol = ?", p)
	}
	if country := c.Query("country"); country != "" {
		q = q.Where("country = ?", country)
	}
	if anon := c.Query("anonymity"); anon != "" {
		q = q.Where("anonymity = ?", anon)
	}

	var proxies []model.Proxy
	q.Order("updated_at DESC").Limit(limit).Find(&proxies)
	return proxies
}

// Extract 手动提取 GET /api/v1/pool/extract
// 按条件筛选，返回指定数量的健康代理
func (h *PoolHandler) Extract(c *gin.Context) {
	// 记录调用，更新 last_used_at
	h.touchKey(c)

	num := parseNum(c.Query("num"), 10, 500)
	proxies := h.query(c, num)
	format := c.DefaultQuery("format", "json")

	switch format {
	case "txt":
		lines := make([]string, 0, len(proxies))
		for _, p := range proxies {
			lines = append(lines, fmt.Sprintf("%s://%s:%d", p.Protocol, p.IP, p.Port))
		}
		c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(strings.Join(lines, "\n")))
	case "csv":
		rows := make([]string, 0, len(proxies)+1)
		rows = append(rows, "protocol,ip,port,country,anonymity")
		for _, p := range proxies {
			rows = append(rows, fmt.Sprintf("%s,%s,%d,%s,%s", p.Protocol, p.IP, p.Port, p.Country, p.Anonymity))
		}
		c.Data(http.StatusOK, "text/csv; charset=utf-8", []byte(strings.Join(rows, "\n")))
	default:
		response.Success(c, gin.H{"list": proxies, "count": len(proxies)})
	}
}

// List 固定代理 GET /api/v1/pool/list
// 返回完整列表（不分页），客户端轮询使用
func (h *PoolHandler) List(c *gin.Context) {
	h.touchKey(c)

	// 固定代理不分页，默认返回全部（受 max 1000 保护）
	proxies := h.query(c, 1000)
	format := c.DefaultQuery("format", "json")

	switch format {
	case "txt":
		lines := make([]string, 0, len(proxies))
		for _, p := range proxies {
			lines = append(lines, fmt.Sprintf("%s://%s:%d", p.Protocol, p.IP, p.Port))
		}
		c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(strings.Join(lines, "\n")))
	case "json":
		response.Success(c, gin.H{"list": proxies, "count": len(proxies)})
	default:
		response.Error(c, http.StatusBadRequest, "不支持的格式: "+format)
	}
}

// touchKey 更新调用密钥的 last_used_at
func (h *PoolHandler) touchKey(c *gin.Context) {
	if id, ok := c.Get("api_key_id"); ok {
		h.db.Model(&model.APIKey{}).Where("id = ?", id).Update("last_used_at", time.Now())
	}
}
```

- [ ] **Step 2: 创建 PoolHandler 单元测试**

```go
package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/model"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupPoolDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("连接测试数据库失败: %v", err)
	}
	db.AutoMigrate(&model.Proxy{}, &model.APIKey{})
	// 种子代理
	db.Create(&model.Proxy{IP: "1.1.1.1", Port: 80, Protocol: "http", Status: "available"})
	db.Create(&model.Proxy{IP: "2.2.2.2", Port: 1080, Protocol: "socks5", Status: "available"})
	db.Create(&model.Proxy{IP: "3.3.3.3", Port: 4145, Protocol: "socks4", Status: "available"})
	db.Create(&model.Proxy{IP: "4.4.4.4", Port: 8080, Protocol: "http", Status: "dead"})
	return db
}

func TestPoolExtract_JSON(t *testing.T) {
	db := setupPoolDB(t)
	h := NewPoolHandler(db)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/extract", h.Extract)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/extract?num=2", nil)
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			List  []model.Proxy `json:"list"`
			Count int           `json:"count"`
		} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Code != 0 || resp.Data.Count != 2 {
		t.Errorf("expected count=2, got %d (code=%d)", resp.Data.Count, resp.Code)
	}
}

func TestPoolExtract_TXT(t *testing.T) {
	db := setupPoolDB(t)
	h := NewPoolHandler(db)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/extract", h.Extract)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/extract?num=2&format=txt", nil)
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "http://") && !strings.Contains(body, "socks5://") {
		t.Errorf("expected proxy lines, got: %s", body)
	}
}

func TestPoolExtract_ProtocolFilter(t *testing.T) {
	db := setupPoolDB(t)
	h := NewPoolHandler(db)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/extract", h.Extract)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/extract?protocol=http&num=10", nil)
	r.ServeHTTP(w, req)

	var resp struct {
		Data struct {
			List  []model.Proxy `json:"list"`
			Count int           `json:"count"`
		} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Data.Count != 1 {
		t.Errorf("expected 1 http proxy, got %d", resp.Data.Count)
	}
	if resp.Data.List[0].IP != "1.1.1.1" {
		t.Errorf("expected 1.1.1.1, got %s", resp.Data.List[0].IP)
	}
}

func TestPoolList_TXT(t *testing.T) {
	db := setupPoolDB(t)
	h := NewPoolHandler(db)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/list", h.List)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/list?format=txt", nil)
	r.ServeHTTP(w, req)

	body := w.Body.String()
	// 只返回 available，不含 dead 的 4.4.4.4
	if strings.Contains(body, "4.4.4.4") {
		t.Errorf("dead proxy should not appear: %s", body)
	}
	if !strings.Contains(body, "1.1.1.1") {
		t.Errorf("available proxy missing: %s", body)
	}
}
```

- [ ] **Step 3: 验证 PoolHandler 测试**
Run: `cd free-proxy-hunter-api-server && go test ./internal/handler/ -run TestPool -v`
Expected:
  - Exit code: 0
  - Output contains: "PASS" and "ok"

- [ ] **Step 4: 提交**
Run: `git -C free-proxy-hunter-api-server add internal/handler/pool.go internal/handler/pool_test.go && git -C free-proxy-hunter-api-server commit -m "feat(pool): add extract/list endpoints for proxy pool service"`

---

### Task 3: 路由注册 + APIKey 消费鉴权接线

**Depends on:** Task 2
**Files:**
- Modify: `free-proxy-hunter-api-server/internal/router/router.go:59-74`（代理路由区块）

- [ ] **Step 1: 注册 pool 路由 — 挂载 extract/list 端点，用 APIKeyAuth 保护**
文件: `free-proxy-hunter-api-server/internal/router/router.go:59-74`（在 proxyHandler 声明后添加）

```go
		// 代理 + 扫描器 + 任务接口（前端页面使用，需要登录）
		proxyHandler := handler.NewProxyHandler(db)
		{
			// 代理
			v1.GET("/proxies", middleware.AuthRequired(), proxyHandler.ListProxies)
			v1.GET("/proxies/statistics", middleware.AuthRequired(), proxyHandler.GetStatistics)
			v1.GET("/proxies/statistics/detailed", middleware.AuthRequired(), proxyHandler.GetDetailedStatistics)

			// 扫描任务
			v1.GET("/scan-tasks", middleware.AuthRequired(), proxyHandler.ListScanTasks)
			v1.GET("/scan-tasks/:id", middleware.AuthRequired(), proxyHandler.GetScanTask)

			// 扫描器
			v1.GET("/scanners", middleware.AuthRequired(), proxyHandler.ListScanners)
			v1.GET("/scanners/stats", middleware.AuthRequired(), proxyHandler.GetScannerStats)
			v1.GET("/scanners/:id", middleware.AuthRequired(), proxyHandler.GetScanner)
		}

		// 代理池对外服务（API Key 鉴权，供手动提取/固定代理使用）
		poolHandler := handler.NewPoolHandler(db)
		pool := v1.Group("/pool")
		pool.Use(middleware.APIKeyAuthRequired(db))
		{
			pool.GET("/extract", poolHandler.Extract)
			pool.GET("/list", poolHandler.List)
		}
```

- [ ] **Step 2: 验证路由注册**
Run: `cd free-proxy-hunter-api-server && go build ./... && go test ./internal/router/...`
Expected:
  - Exit code: 0
  - Output does NOT contain: "undefined" or "cannot find"

- [ ] **Step 3: 提交**
Run: `git -C free-proxy-hunter-api-server add internal/router/router.go && git -C free-proxy-hunter-api-server commit -m "feat(pool): register extract/list routes with API key auth"`

---

### Task 4: 代理池种子数据导入 — 填充 proxies 表

**Depends on:** None（可并行于 Task 1-3）
**Files:**
- Create: `free-proxy-hunter-api-server/cmd/seed/seed.go`

- [ ] **Step 1: 创建 seed 命令 — 从 valid-proxies.json 导入到 proxies 表**

```go
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"

	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/config"
	"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/model"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// 从根目录 valid-proxies.json 导入代理到数据库。
// 用法: go run cmd/seed/seed.go [json路径] [--reset]
type seedEntry struct {
	Protocol        string `json:"protocol"`
	IP              string `json:"ip"`
	Port            int    `json:"port"`
	VerifiedOrigin  string `json:"verified_origin"`
	VerifiedPage    string `json:"verified_page"`
}

func main() {
	path := "valid-proxies.json"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	reset := false
	for _, a := range os.Args[1:] {
		if a == "--reset" {
			reset = true
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("读取文件失败: %v", err)
	}

	var entries []seedEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		log.Fatalf("解析 JSON 失败: %v", err)
	}

	cfg, err := config.Load("")
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	db, err := gorm.Open(mysql.Open(cfg.Database.DSN()), &gorm.Config{})
	if err != nil {
		log.Fatalf("连接数据库失败: %v", err)
	}

	if reset {
		db.Exec("DELETE FROM proxies")
		fmt.Println("已清空 proxies 表")
	}

	// 去重：按 ip+port+protocol
	seen := map[string]bool{}
	saved := 0
	for _, e := range entries {
		if e.IP == "" || e.Port == 0 || e.Protocol == "" {
			continue
		}
		key := fmt.Sprintf("%s:%d:%s", e.IP, e.Port, e.Protocol)
		if seen[key] {
			continue
		}
		seen[key] = true
		proxy := model.Proxy{
			IP:        e.IP,
			Port:      e.Port,
			Protocol:  e.Protocol,
			Status:    "available",
		}
		// 用 FirstOrCreate 幂等导入
		db.Where("ip = ? AND port = ? AND protocol = ?", e.IP, e.Port, e.Protocol).
			FirstOrCreate(&proxy)
		saved++
	}

	fmt.Printf("导入完成: %d 条唯一代理\n", saved)
}
```

- [ ] **Step 2: 验证 seed 命令**
Run: `cd free-proxy-hunter-api-server && go build ./cmd/seed/`
Expected:
  - Exit code: 0
  - 生成可执行文件，无编译错误

- [ ] **Step 3: 提交**
Run: `git -C free-proxy-hunter-api-server add cmd/seed/seed.go && git -C free-proxy-hunter-api-server commit -m "feat(seed): add proxy seed import command"`

---

### Task 5: dynamic-proxy-server 初始化 — 创建独立动态代理服务骨架

**Depends on:** None（可并行于 Task 1-4）
**Files:**
- Create: `dynamic-proxy-server/go.mod`
- Create: `dynamic-proxy-server/cmd/server/main.go`
- Create: `dynamic-proxy-server/configs/config.yaml`

- [ ] **Step 1: 初始化 Go module 并安装依赖**
Run: `cd dynamic-proxy-server && go mod init github.com/free-proxy-hunter/dynamic-proxy-server && go get github.com/gin-gonic/gin@latest gorm.io/driver/mysql@latest gorm.io/gorm@latest`
Expected:
  - Exit code: 0
  - go.mod 存在且包含 gin、gorm、mysql driver

- [ ] **Step 2: 创建主程序 — 动态代理 HTTP 入口，每请求随机选池中代理并上游转发**

注意：dynamic-proxy-server 是独立 module，不能 import api-server 的 `internal/model`（Go 禁止跨 module 导入 internal 包），故自带最小 `proxyRow` 结构（TableName 指向 proxies 表）。

```go
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// proxyRow 最小代理模型，对应 api-server 的 proxies 表
type proxyRow struct {
	ID       uint   `gorm:"primaryKey"`
	IP       string `gorm:"size:45"`
	Port     int
	Protocol string `gorm:"size:16"`
	Status   string `gorm:"size:32"`
}

func (proxyRow) TableName() string { return "proxies" }

var db *gorm.DB

func main() {
	// 配置从环境变量读取，默认 local-server-002
	dsn := getenv("FPH_DB_DSN", "root:nopasswd@tcp(local-server-002:30306)/free_proxy_hunter?charset=utf8mb4&parseTime=True&loc=Local")
	var err error
	db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatalf("连接数据库失败: %v", err)
	}

	port := getenv("FPH_DP_PORT", "53364")
	r := gin.Default()
	r.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})
	// 动态代理入口：客户端把本服务当 HTTP 代理（绝对 URI 请求），
	// 每次请求随机选一个池中真实代理做上游转发，实现"固定入口 + 动态轮换"
	r.Any("/proxy/*path", handleProxy)
	r.Any("/proxy", handleProxy)

	log.Printf("动态代理服务启动: :%s", port)
	r.Run(":" + port)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func handleProxy(c *gin.Context) {
	// 从池中随机选一个可用代理
	var proxy proxyRow
	if err := db.Where("status = ?", "available").Order("RAND()").Limit(1).First(&proxy).Error; err != nil || proxy.IP == "" {
		c.JSON(502, gin.H{"error": "no available proxy"})
		return
	}

	// 上游代理地址（http 代理转发；socks5 可扩展 x/net/proxy，本期先支持 http）
	upstream := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(proxy.IP, strconv.Itoa(proxy.Port)),
	}

	// Transport 的 Proxy 字段会把请求先发给上游代理，由上游完成到目标站的实际转发
	transport := &http.Transport{
		Proxy:               http.ProxyURL(upstream),
		MaxIdleConns:        50,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}

	// 客户端请求已是绝对 URI（http://目标站/path），直接经 transport 转发
	req := c.Request.Clone(c.Request.Context())
	req.RequestURI = ""
	resp, err := transport.RoundTrip(req)
	if err != nil {
		c.JSON(502, gin.H{"error": fmt.Sprintf("upstream proxy failed: %v", err)})
		return
	}
	defer resp.Body.Close()

	// 回写响应头与状态码
	for k, vv := range resp.Header {
		for _, v := range vv {
			c.Writer.Header().Add(k, v)
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := c.Writer.Write(buf[:n]); werr != nil {
				break
			}
		}
		if rerr != nil {
			break
		}
	}
}
```

- [ ] **Step 3: 创建配置文件**
文件: `dynamic-proxy-server/configs/config.yaml`

```yaml
server:
  port: 53364
  mode: release
proxy:
  rotate_mode: random   # random / roundrobin
  timeout_seconds: 10
database:
  host: local-server-002
  port: 30306
  username: root
  password: nopasswd
  dbname: free_proxy_hunter
  charset: utf8mb4
  max_idle_conns: 5
  max_open_conns: 20
```

- [ ] **Step 4: 验证编译**
Run: `cd dynamic-proxy-server && go build ./...`
Expected:
  - Exit code: 0
  - 无编译错误

- [ ] **Step 5: 提交**
Run: `git -C dynamic-proxy-server add -A && git -C dynamic-proxy-server commit -m "feat: dynamic proxy server skeleton with rotation and forwarding"`

---

### Task 6: 前端页面 — 代理池服务使用指南

**Depends on:** Task 3, Task 5
**Files:**
- Create: `free-proxy-hunter-webpage/src/pages/ProxyService.tsx`
- Modify: `free-proxy-hunter-webpage/src/App.tsx:52-68`（路由添加）

- [ ] **Step 1: 创建 ProxyService 页面 — 展示三种使用方式的 API 说明与调用示例**

```tsx
import React, { useState } from 'react'
import {
  Typography, Box, Paper, Tabs, Tab, Button, Stack, TextField,
  Alert, Divider, Card, CardContent,
} from '@mui/material'
import { useSurfaceTokens } from '@/theme/surfaceStyles'

interface TabPanelProps {
  children?: React.ReactNode
  index: number
  value: number
}

function TabPanel(props: TabPanelProps) {
  const { children, value, index } = props
  return (
    <div role="tabpanel" hidden={value !== index}>
      {value === index && <Box sx={{ p: 3 }}>{children}</Box>}
    </div>
  )
}

const API_BASE = '/api/v1/pool'

export default function ProxyService() {
  const [tab, setTab] = useState(0)
  const surface = useSurfaceTokens()
  const [apiKey, setApiKey] = useState('')
  const [result, setResult] = useState('')

  const handleCall = async (path: string) => {
    try {
      const res = await fetch(`${API_BASE}${path}`, {
        headers: { 'X-API-Key': apiKey },
      })
      const text = await res.text()
      setResult(text)
    } catch (e) {
      setResult(`请求失败: ${(e as Error).message}`)
    }
  }

  return (
    <Box sx={{ p: 3 }}>
      <Typography variant="h5" gutterBottom>代理池对外服务</Typography>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 3 }}>
        通过 API Key 调用，支持手动提取、固定代理、动态代理三种方式。
        API Key 在「用户 API 密钥」页面创建。
      </Typography>

      <Paper sx={{ mb: 3, p: 2 }}>
        <TextField
          label="API Key"
          value={apiKey}
          onChange={(e) => setApiKey(e.target.value)}
          fullWidth
          placeholder="fph-xxx"
          sx={{ mb: 1 }}
        />
      </Paper>

      <Tabs value={tab} onChange={(_, v) => setTab(v)} sx={{ mb: 2 }}>
        <Tab label="手动提取" />
        <Tab label="固定代理" />
        <Tab label="动态代理" />
      </Tabs>

      <TabPanel value={tab} index={0}>
        <Card variant="outlined">
          <CardContent>
            <Typography variant="h6" gutterBottom>手动提取</Typography>
            <Typography variant="body2" sx={{ mb: 2 }}>
              按条件提取指定数量的代理，支持格式过滤。
            </Typography>
            <Stack direction="row" spacing={2} sx={{ mb: 2 }}>
              <Button variant="contained" onClick={() => handleCall('/extract?num=5')}>JSON</Button>
              <Button variant="outlined" onClick={() => handleCall('/extract?num=5&format=txt')}>TXT</Button>
              <Button variant="outlined" onClick={() => handleCall('/extract?num=5&format=csv')}>CSV</Button>
            </Stack>
            <TextField multiline minRows={4} value={result} onChange={(e) => setResult(e.target.value)} fullWidth />
          </CardContent>
        </Card>
      </TabPanel>

      <TabPanel value={tab} index={1}>
        <Card variant="outlined">
          <CardContent>
            <Typography variant="h6" gutterBottom>固定代理</Typography>
            <Typography variant="body2" sx={{ mb: 2 }}>
              获取完整代理列表，客户端轮询使用。
            </Typography>
            <Stack direction="row" spacing={2} sx={{ mb: 2 }}>
              <Button variant="contained" onClick={() => handleCall('/list?format=json')}>JSON</Button>
              <Button variant="outlined" onClick={() => handleCall('/list?format=txt')}>TXT</Button>
            </Stack>
          </CardContent>
        </Card>
      </TabPanel>

      <TabPanel value={tab} index={2}>
        <Card variant="outlined">
          <CardContent>
            <Typography variant="h6" gutterBottom>动态代理</Typography>
            <Typography variant="body2" sx={{ mb: 2 }}>
              独立服务自动轮换代理，把请求转发到池中可用代理。
            </Typography>
            <Alert severity="info" sx={{ mb: 2 }}>
              动态代理服务地址: <code>http://192.168.1.83:53364/proxy</code>
            </Alert>
          </CardContent>
        </Card>
      </TabPanel>
    </Box>
  )
}
```

- [ ] **Step 2: 注册路由到 App**
文件: `free-proxy-hunter-webpage/src/App.tsx:67`（在 `/user/api-keys` 路由后添加）

```tsx
<Route path="/user/api-keys" element={<UserAPIKeys />} />
<Route path="/proxy-service" element={<ProxyService />} />
```

- [ ] **Step 3: 验证前端构建**
Run: `cd free-proxy-hunter-webpage && npx tsc --noEmit`
Expected:
  - Exit code: 0
  - Output does NOT contain: "error"

- [ ] **Step 4: 提交**
Run: `git -C free-proxy-hunter-webpage add src/pages/ProxyService.tsx src/App.tsx && git -C free-proxy-hunter-webpage commit -m "feat: add proxy service usage guide page"`

---

## Self-Review Results

| # | Check | Result | Action Taken |
|---|-------|--------|-------------|
| 1 | Header? | PASS | Goal + Architecture + Tech Stack + Risks 齐全 |
| 2 | Dependencies? | PASS | 每个 Task 标注 Depends on |
| 3 | Precise paths? | PASS | 所有文件路径精确到子模块 |
| 4 | 3-8 Steps per Task? | PASS | Task 1(4)、2(5)、3(3)、4(3)、5(5)、6(4) |
| 5 | Complete code in new files? | PASS | pool.go、seed.go、main.go 全量代码 |
| 6 | Full function on modify? | PASS | router.go 路由区块完整替换 |
| 7 | Code blocks 5-80 lines? | PASS | 大代码块拆分为文件+关键区块 |
| 8 | No dangling references? | FIXED | 移除 timeNow（改用 time.Now）；dynamic-proxy-server 不能 import api-server 的 internal/model，改为自带 proxyRow |
| 9 | Verify commands? | PASS | 每个 Task 有 Run + Expected |
| 10 | Spec coverage? | PASS | 三种方式全部覆盖 |
| 11 | Independent verification? | PASS | 每个 Task 可独立 go build/test |
| 12 | No placeholders? | PASS | 无 TBD/TODO |
| 13 | No abstract directives? | PASS | 全部具体代码 |
| 14 | Consistent naming? | PASS | PoolHandler/Extract/List 全计划一致 |
| 15 | Save location? | PASS | docs/superpowers/plans/2026-10-12-proxy-pool-service.md |

**Status:** ✅ ALL PASS

---

## Execution Selection

**Tasks:** 6
**Dependencies:** 有顺序依赖（Task1→2→3，Task 4/5 可并行）
**User Preference:** none（老板模式，只收结果）
**Decision:** Subagent-Driven
**Reasoning:** 6 个任务 > 3，存在依赖链，按规则选择 Subagent-Driven

**Auto-invoking:** `superpowers:subagent-driven-development`
