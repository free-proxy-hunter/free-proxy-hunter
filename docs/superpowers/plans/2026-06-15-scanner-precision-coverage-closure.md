# Scanner Precision/Coverage Standard Closure Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: `superpowers:subagent-driven-development`
> Steps use checkbox (`- [ ]`) syntax.

**Goal:** 关闭 scanner 准确度与覆盖率达标过程中剩余的唯一硬伤 —— 修复 `enhanced_scanner` 包中 2 个与权威精度测试矛盾的过时断言，使 `go test ./...` 重新全绿。

**Architecture:** 权威精度测试 `precision_comprehensive_test.go` 已通过 Probe 91/91 (100%) + Validator 91/91 (100%)、0 FP / 0 FN，是 scanner 行为的唯一真相源。`enhanced_scanner_integration_test.go` 中两个用例的断言停留在旧预期上：9148 期望"接受"、8081 期望 `auth_required`。实测 goat-server 证明两者都与权威行为相反（9148 永不转发应被拒；8081 的 CONNECT 无需鉴权返回 200 故为 `available`）。修复方式 = 把这两个用例的断言对齐权威精度测试，**不改任何生产代码**。

**Tech Stack:** Go 1.24, testify/assert, goat-server 集成测试（127.0.0.1 各端口）

**Risks:**
- 误把"生产 bug"当"过时测试"修复 → 缓解：已用 goat-server 实测 + 权威精度测试双重交叉验证（9148 实测返回 502 永不转发；8081 实测 CONNECT 返回 `200 Connection established`），且精度测试当前 100% 通过，证明 validator 行为正确。
- 9148 的修复模式与已合并的 commit `3e2c810`（同问题在 `http_scanner` 兄弟包的修复）完全一致 → 极低风险。

---

## Pre-Planning Analysis（调研结论）

**Feature:** enhanced_scanner 过时断言修复
**Scope:** 单子系统（一个测试文件）
**Files Create:** 无
**Files Modify:**
- `free-proxy-scanner/internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go:49-69`（`TestScanProxy_GoatServerHTTPAuthProxy`）
- `free-proxy-scanner/internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go:114-135`（`TestScanProxy_GoatServerErrorPage`）
**Tasks:** 1 个任务（小型 bug 修复）
**Order:** 改两处断言 → 验证 → 提交
**Risks:** 见 Plan Header

### 准确度与覆盖率现状（回答用户问题）

| 维度 | 标准 | 实测 | 结论 |
|------|------|------|------|
| **准确度 Probe** | 100% | Probe 91/91 (100.0%) | ✅ 达标 |
| **准确度 Validator** | 100% | Validator 91/91 (100.0%) | ✅ 达标 |
| 误报 / 漏报 | 0 / 0 | 0 FP / 0 FN | ✅ 达标 |
| **覆盖率 总计** | ≥ 70% | 约 88%（加权） | ✅ 达标 |
| 覆盖率 单包 ≥ 90% | 19 包全部 ≥ 90% | 9 包达标，**10 包低于 90%** | ⚠️ 未全达标 |
| 测试套件 | 全绿 | **enhanced_scanner 2 FAIL**（红） | ❌ 未达标 |

**结论：准确度已 100% 达标；覆盖率"总计"达标，但测试套件当前为红（2 个过时断言），且 10 个包未达 90% 单包目标。本 Plan 优先关闭"红套件"这一硬伤。**

覆盖率低于 90% 的 10 个包（按缺口从小到大，作为后续单独 Plan 的输入，本 Plan 不伪造测试代码）：
`http_scanner` 86.7% · `enhanced_scanner` 85.9%（修复后预计回升）· `validator` 85.6% · `utils` 85.4% · `internal/scanner` 83.9% · `task_manager` 82.7% · `probe` 82.3% · `exporter` 78.9% · `config_manager` 74.4% · `pkg/api` 69.3%

---

### Task 1: 对齐 enhanced_scanner 两个过时断言与权威精度测试

**Depends on:** None
**Files:**
- Modify: `free-proxy-scanner/internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go:49-69`
- Modify: `free-proxy-scanner/internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go:114-135`

- [ ] **Step 1: 修改 `TestScanProxy_GoatServerHTTPAuthProxy` — 8081 状态由 `auth_required` 改为 `available`**

goat 8081 仅对绝对 URI GET 强制鉴权（407），但对 CONNECT 隧道放行（`HTTP/1.0 200 Connection established`）。validator 先试 CONNECT，故 8081 正确判为 `available`，与权威精度测试 `Validator: proxy(http,available)` 一致。旧断言 `auth_required` 是过时预期。

文件: `free-proxy-scanner/internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go:48-69`（替换整个 `TestScanProxy_GoatServerHTTPAuthProxy` 函数）

```go
// TestScanProxy_GoatServerHTTPAuthProxy tests against goat-server auth proxy.
// goat 8081 enforces auth ONLY on the absolute-URI GET path (407) but allows
// CONNECT tunneling without credentials (HTTP/1.0 200 Connection established).
// The validator probes CONNECT first, so 8081 correctly validates as "available",
// matching the authoritative precision test (Validator: proxy(http,available)).
// The prior "auth_required" expectation was stale.
func TestScanProxy_GoatServerHTTPAuthProxy(t *testing.T) {
	if testing.Short() || !goatServerAvailable(8081) {
		t.Skip("goat-server not available")
	}

	server := mockAPIServer(false)
	defer server.Close()

	v := validator.NewValidator(5*time.Second, "http://httpbin.org/ip")
	v.SetSkipIPVerify(true)
	apiClient := api.NewClient(server.URL, "test-key")
	dm := utils.NewDictionaryManager(apiClient)
	es := NewEnhancedScanner(v, dm, apiClient)

	result, err := es.ScanProxy("127.0.0.1", 8081, "http")
	assert.NoError(t, err)
	assert.NotNil(t, result)
	if assert.NotEmpty(t, result.Proxies) {
		assert.Equal(t, "available", result.Proxies[0].Status)
	}
}
```

- [ ] **Step 2: 修改 `TestScanProxy_GoatServerErrorPage` — 9148 由期望接受改为期望拒绝**

goat 9148（HTTPProxyErrorPageService）对每个请求返回 502 且永不转发；权威精度测试将 9148 列入 `validatorRejectPorts`。接受它会产出无用的"不可转发"假阳性。这与已合并的 commit `3e2c810`（`http_scanner` 兄弟包同问题修复）属同一类，模式一致。

文件: `free-proxy-scanner/internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go:114-135`（替换整个 `TestScanProxy_GoatServerErrorPage` 函数）

```go
// TestScanProxy_GoatServerErrorPage verifies goat 9148 is REJECTED.
// goat 9148 (HTTPProxyErrorPageService) returns 502 for every request and NEVER
// forwards. The authoritative precision test lists 9148 in validatorRejectPorts;
// accepting it would emit a non-forwarding false positive (see commit 3e2c810 for
// the sibling http_scanner fix).
func TestScanProxy_GoatServerErrorPage(t *testing.T) {
	if testing.Short() || !goatServerAvailable(9148) {
		t.Skip("goat-server not available")
	}

	server := mockAPIServer(false)
	defer server.Close()

	v := validator.NewValidator(5*time.Second, "http://httpbin.org/ip")
	v.SetSkipIPVerify(true)
	apiClient := api.NewClient(server.URL, "test-key")
	dm := utils.NewDictionaryManager(apiClient)
	es := NewEnhancedScanner(v, dm, apiClient)

	result, err := es.ScanProxy("127.0.0.1", 9148, "http")
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Empty(t, result.Proxies, "9148 returns 502 and never forwards — must be rejected, not reported as a working proxy")
}
```

- [ ] **Step 3: 验证 enhanced_scanner 全绿 + 全套件全绿**

Run: `cd free-proxy-scanner && go test ./internal/scanner/enhanced_scanner/ -run 'TestScanProxy_GoatServer' -count=1 -v`
Expected:
  - Exit code: 0
  - Output contains: "PASS" and does NOT contain "FAIL"

Run: `cd free-proxy-scanner && go test ./internal/... ./pkg/... -count=1`
Expected:
  - Exit code: 0
  - Output does NOT contain: "FAIL"

- [ ] **Step 4: 提交**（仅当用户要求时执行 —— 遵循"commit only when asked"）

Run: `cd free-proxy-scanner && git add internal/scanner/enhanced_scanner/enhanced_scanner_integration_test.go && git commit -m "test(enhanced_scanner): align 8081/9148 expectations with authoritative precision test

- 9148 (Error Page Proxy) returns 502 and never forwards; the validator
  correctly rejects it (precision_comprehensive_test.go validatorRejectPorts).
  Flip the expect-accept assertion to expect rejection, mirroring the sibling
  http_scanner fix in 3e2c810.
- 8081 (HTTP Auth Proxy) enforces auth only on the absolute-URI GET path (407)
  but allows CONNECT without credentials (200 Connection established). The
  validator probes CONNECT first and correctly reports 'available' (matches the
  precision test log). The prior 'auth_required' expectation was stale.

Scanner behavior is unchanged; only stale test assertions are corrected.
Full suite green. Probe/Validator precision unchanged at 91/91, 0 FP, 0 FN."`

---

## Self-Review Results

| # | Check | Result | Action Taken |
|---|-------|--------|-------------|
| 1 | Header (Goal/Architecture/Tech Stack/Risks)? | PASS | — |
| 2 | 每个 Task 标注 Depends on? | PASS | Task 1 = None |
| 3 | 精确文件路径 + 行号? | PASS | 两个函数均标注行号区间 |
| 4 | 每个 Task 3-8 Steps? | PASS | Task 1 = 4 steps |
| 5 | 新/改代码为完整代码（非 diff）? | PASS | 两个完整函数体 |
| 6 | 代码块 5-80 行? | PASS | 21 行 / 22 行 |
| 7 | 无悬空函数/类型引用? | PASS | 仅用现有 testify/assert、validator、api、utils |
| 8 | 验证命令 = 命令+exit code+output pattern? | PASS | Step 3 含两条 Run + Expected |
| 9 | 每个 Task 可独立验证? | PASS | Step 3 单包 + 全套件双重验证 |
| 10 | Spec 每个需求有对应 Task? | PASS | 2 个失败用例 = Step 1 + Step 2 |
| 11 | 无 TBD/TODO/模糊描述? | PASS | — |
| 12 | 无"add validation"等抽象指令? | PASS | — |
| 13 | 跨 Task 一致性? | N/A | 仅 1 Task |
| 14 | 保存位置正确? | PASS | docs/superpowers/plans/ |
| 15 | 语言标注正确? | PASS | `go` 代码块 |

**Status:** ✅ ALL PASS

---

## Execution Selection

**Tasks:** 1（实际仅 2 处断言翻转）
**Dependencies:** 无
**User Preference:** 未指定
**Decision:** **Inline**（而非 Subagent-Driven）
**Reasoning:** 仅 1 个任务、2 行级断言修改、已用 goat-server 实测 + 权威精度测试双重交叉验证，结论确定。派遣 subagent 的编排开销远大于工作本身，inline 执行最合适（skill 规则：< 3 tasks 可 inline）。
