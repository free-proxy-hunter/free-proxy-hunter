#!/usr/bin/env bash
# 漏斗快照：一条命令看「发现 → 预筛 → 准入 → 上报 → 复验 → 入库 → 可派发 → 保活」。
#
# 用法：
#   scripts/funnel-report.sh                 # 默认节点 vps-lax，日志窗口 24h
#   scripts/funnel-report.sh --json          # 只输出机读 JSON（供报告/巡检抓取）
#   scripts/funnel-report.sh --window 60     # 日志窗口改成 60 分钟
#   scripts/funnel-report.sh --node vps-lax  # 指定节点（只允许 vps-lax）
#
# 三侧数据：
#   1. scanner /healthz 的 round_funnel（本轮候选/预筛/扫描/上报计数）
#   2. api-server 的 prober 轮次日志（配额、死库存复验存活率、复活条数）与上报拒绝
#   3. MySQL 库存（状态分布、24h 上报来源、复验存活率、隧道能力覆盖）
#
# 只读：curl / journalctl / SELECT，不改任何状态，可反复执行。
# 凭据只从远端 config.yaml 读进环境变量，**不打印**口令（红线）。
#
# 远端只依赖 bash + curl + mysql + python3（vps-lax 上均已就绪）。

set -uo pipefail

NODE="${FPH_FUNNEL_NODE:-vps-lax}"
API_PORT="${FPH_API_PORT:-53361}"
SCANNER_PORT="${FPH_SCANNER_HEALTH_PORT:-2112}"
WINDOW_MIN=1440
MODE=text

while [ $# -gt 0 ]; do
  case "$1" in
    --json) MODE=json; shift ;;
    --window) [ -n "${2:-}" ] || { echo "--window 需要分钟数" >&2; exit 2; }; WINDOW_MIN="$2"; shift 2 ;;
    --window=*) WINDOW_MIN="${1#--window=}"; shift ;;
    --node) [ -n "${2:-}" ] || { echo "--node 需要主机名" >&2; exit 2; }; NODE="$2"; shift 2 ;;
    --node=*) NODE="${1#--node=}"; shift ;;
    -h|--help) sed -n '2,18p' "$0"; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

# 扫描节点只允许专门的机器：本机与其它生产机不得被本脚本连（红线 §14c/§14d）。
case "$NODE" in
  vps-lax|192.238.245.22) ;;
  *) echo "拒绝：$NODE 不是已登记的扫描节点（只允许 vps-lax）" >&2; exit 2 ;;
esac

SSH=(ssh -o BatchMode=yes -o ConnectTimeout=8 "$NODE")
remote() { "${SSH[@]}" "$@"; }
fail() { echo "✗ $*" >&2; exit 1; }

# ---------- 1. scanner /healthz 的 round_funnel ----------
scanner_json=$(remote "curl -fsS -m 5 http://127.0.0.1:${SCANNER_PORT}/healthz" 2>/dev/null)
[ -n "$scanner_json" ] || scanner_json='{}'

SCANNER_PY=$(cat <<'PY'
import json, sys
d = json.load(sys.stdin)
st = d.get("task_stats") or {}
out = {"status": d.get("status"), "uptime_s": round(d.get("uptime_s") or 0, 1),
       "goroutines": d.get("goroutines"), "task_stats": st}
f = d.get("round_funnel")
if isinstance(f, dict):
    keys = ["round", "source", "at", "elapsed_s", "budget", "by_protocol",
            "candidates_in", "candidates_capped", "rotation_unseen",
            "rotation_reused", "rotation_overlap_prev", "rotation_overlap_rate",
            "total_ips", "queue_discarded", "scanned_ips", "found_proxies",
            "precheck_pass", "precheck_fail", "report_delivered", "report_failed",
            "budget_limited_by", "budget_raw_target", "budget_measured_cost_s",
            "budget_cold"]
    out["round_funnel"] = {k: f.get(k) for k in keys}
else:
    out["round_funnel"] = None
print(json.dumps(out, ensure_ascii=False))
PY
)
scanner=$(python3 -c "$SCANNER_PY" <<<"$scanner_json") || fail "scanner 快照解析失败"
[ -n "$scanner" ] || fail "scanner 快照为空"

# ---------- 2. api-server prober 轮次日志聚合 ----------
api_health=$(remote "curl -fsS -m 5 http://127.0.0.1:${API_PORT}/health" 2>/dev/null)
prober_log=$(remote "journalctl -u fph-api --since \"-${WINDOW_MIN}min\" --no-pager -o cat" 2>/dev/null)
[ -n "$prober_log" ] || prober_log=""

PROBER_PY=$(cat <<'PY'
import json, re, sys

claim_re = re.compile(
    r"本轮 (\d+) 条 = 在役 (\d+) \+ 死库存 (\d+)"
    r"（配额 (\d+)，待确认 (\d+)，补货 (\d+)）")
# 线上历史轮次有两种 claim 文案：新文案带「配额/待确认/补货」，旧文案只带「保底配额 N」。
claim_old_re = re.compile(
    r"本轮 (\d+) 条 = 在役 (\d+) \+ 死库存 (\d+)（保底配额 (\d+)）")
# 复验同理：只有死库存被 claim 的轮次才有括号段；旧轮次没有。
check_re = re.compile(
    r"复验 (\d+)/(\d+) 存活"
    r"(?:（死库存 (\d+) 条里 (\d+) 条存活）)?"
    r"，写回 (\d+) 条，复活 (\d+) 条")
rej_re = re.compile(r"上报复验拒绝 (\d+)/(\d+) 条")

agg = {"claim_rounds": 0, "claimed": 0, "claimed_avail": 0, "claimed_dead": 0,
       "quota": 0, "pending_confirm": 0, "backfilled": 0,
       "check_rounds": 0, "checked": 0, "alive": 0,
       "check_rounds_dead_detail": 0, "checked_dd": 0, "alive_dd": 0,
       "dead_checked": 0, "dead_alive": 0, "written": 0, "revived": 0,
       "report_reject_rounds": 0, "rejected": 0, "report_in": 0,
       "rejected_legacy": 0, "rejected_retried": 0}
for line in sys.stdin:
    m = claim_re.search(line)
    if not m:
        m = claim_old_re.search(line)
        if m:
            agg["claim_rounds"] += 1
            agg["claimed"] += int(m.group(1))
            agg["claimed_avail"] += int(m.group(2))
            agg["claimed_dead"] += int(m.group(3))
            agg["quota"] += int(m.group(4))
            continue
    if m:
        agg["claim_rounds"] += 1
        agg["claimed"] += int(m.group(1))
        agg["claimed_avail"] += int(m.group(2))
        agg["claimed_dead"] += int(m.group(3))
        agg["quota"] += int(m.group(4))
        agg["pending_confirm"] += int(m.group(5))
        agg["backfilled"] += int(m.group(6))
        continue
    m = check_re.search(line)
    if m:
        agg["check_rounds"] += 1
        agg["checked"] += int(m.group(2))
        agg["alive"] += int(m.group(1))
        # 只有带「（死库存 N 条里 M 条存活）」的轮次才能把死库存子集拆出来；
        # 旧版文案不分死/活，单独统计一档，避免把两代判据混成一个存活率。
        if m.group(3):
            agg["check_rounds_dead_detail"] += 1
            agg["checked_dd"] += int(m.group(2))
            agg["alive_dd"] += int(m.group(1))
        agg["dead_checked"] += int(m.group(3) or 0)
        agg["dead_alive"] += int(m.group(4) or 0)
        agg["written"] += int(m.group(5))
        agg["revived"] += int(m.group(6))
        continue
    m = rej_re.search(line)
    if m:
        agg["report_reject_rounds"] += 1
        agg["rejected"] += int(m.group(1))
        agg["report_in"] += int(m.group(2))
        tail = line[m.end():]
        # 05:42 UTC 之前的旧文案把所有原因并成「CDN 伪代理或不可达」，
        # 不能当成同类计数；单独记一档，避免把两代日志混成一个结论。
        if "CDN 伪代理" in tail:
            agg["rejected_legacy"] += int(m.group(1))
        elif "重试≥2 次仍失败" in tail:
            agg["rejected_retried"] += int(m.group(1))

def rate(a, b):
    return round(a / b * 100, 1) if b else None

agg["pool_survival_pct"] = rate(agg["alive"], agg["checked"])
# 在役那一侧的存活率要扣掉死库存子集，否则被死库存的低存活率带偏。
agg["avail_checked"] = agg["checked_dd"] - agg["dead_checked"]
agg["avail_alive"] = agg["alive_dd"] - agg["dead_alive"]
agg["avail_survival_pct"] = rate(agg["avail_alive"], agg["avail_checked"])
agg["dead_survival_pct"] = rate(agg["dead_alive"], agg["dead_checked"])
agg["revive_pct"] = rate(agg["revived"], agg["dead_checked"])
print(json.dumps(agg, ensure_ascii=False))
PY
)
prober=$(printf '%s' "$prober_log" | python3 -c "$PROBER_PY") || fail "prober 日志聚合失败"

# ---------- 3. MySQL 库存三侧 ----------
DB_PY=$(cat <<'PY'
import json, sys
rows = {}
for line in sys.stdin:
    line = line.rstrip("\n")
    if not line or "\t" not in line:
        continue
    k, v = line.split("\t", 1)
    rows.setdefault(k, []).append(v)
print(json.dumps(rows, ensure_ascii=False))
PY
)

# 窗口边界与日志窗口一致（截至“快照时刻”的最近 WINDOW_MIN 分钟），
# 这样两个 --window 值得到的是可叠加、可对比的区间口径。
read -r -d '' DB_SQL <<SQL
SET @w_end = NOW();
SET @w_start = NOW() - INTERVAL ${WINDOW_MIN} MINUTE;
SELECT 'status', CONCAT(status, '=', COUNT(*)) FROM proxies GROUP BY status;
SELECT 'created_window', CONCAT(COALESCE(source,'unknown'), '=', COUNT(*)) FROM proxies
  WHERE created_at >= @w_start AND created_at < @w_end GROUP BY source;
SELECT 'checks_window', CONCAT(source, ' alive=', SUM(alive), ' total=', COUNT(*))
  FROM proxy_checks WHERE checked_at >= @w_start AND checked_at < @w_end GROUP BY source;
SELECT 'dead_recent_window', COUNT(*) FROM proxies
  WHERE status='dead' AND last_check_time >= @w_start AND last_check_time < @w_end;
SELECT 'dead_pass_streak', CONCAT(pass_streak, '=', COUNT(*)) FROM proxies
  WHERE status='dead' AND pass_streak > 0 GROUP BY pass_streak;
SELECT 'tunnel_available', CONCAT(tk, '=', COUNT(*)) FROM (
  SELECT COALESCE(NULLIF(tunnel_kind,''),'unknown') AS tk FROM proxies
    WHERE status='available') t GROUP BY tk;
-- 可派发：口径与 model.DispatchEligible 完全一致（status=available +
-- DispatchFreshSQL 30 分钟新鲜 + 凭据不缺）。这条 SQL 必须与代码同步改。
SELECT 'dispatchable', COUNT(*) FROM proxies
  WHERE status='available'
    AND last_check_time IS NOT NULL
    AND last_check_time >= NOW() - INTERVAL 30 MINUTE
    AND NOT (require_auth = 1 AND (auth_username = '' OR auth_username IS NULL));
-- 隧道场景的分档与 internal/pool/picker.go 的 verifiedTwin 对齐：
-- tunnel_ok=1 且 tunnel_probed_at 在同一个 DispatchFreshness(30m) 窗口内才算「已验证」；
-- tunnel_ok=0 在隧道场景里被硬排除（picker.go 的 (tunnel_ok IS NULL OR tunnel_ok=true)）。
SELECT 'dispatchable_tunnel', CONCAT(split_part, '=', COUNT(*)) FROM (
  SELECT CASE
    WHEN tunnel_ok = 1 AND tunnel_probed_at IS NOT NULL
     AND tunnel_probed_at >= NOW() - INTERVAL 30 MINUTE THEN 'verified-fresh'
    WHEN tunnel_ok = 1 THEN 'verified-stale'
    WHEN tunnel_ok IS NULL THEN 'unprobed'
    ELSE 'known-bad' END AS split_part
  FROM proxies WHERE status='available'
    AND last_check_time IS NOT NULL
    AND last_check_time >= NOW() - INTERVAL 30 MINUTE
    AND NOT (require_auth = 1 AND (auth_username = '' OR auth_username IS NULL))) t
 GROUP BY split_part;
-- 过期判定的「可用」：列表里看着能派，实际不派（DispatchFreshSQL 的差值）。
SELECT 'available_stale', COUNT(*) FROM proxies
  WHERE status='available'
    AND (last_check_time IS NULL OR last_check_time < NOW() - INTERVAL 30 MINUTE);
SQL

db=$(remote "bash -s" <<REMOTE
set -uo pipefail
PW=\$(awk '/^database:/{f=1;next} f&&/password:/{sub(/^[ \\t]*password:[ \\t]*/,"");gsub(/["\\x27]/,"");print;exit}' /opt/fph/api-server/configs/config.yaml)
if [ -z "\$PW" ]; then echo "ERR	读不到 database.password" >&2; exit 1; fi
echo "cred	已从 config.yaml 读取（长度=\${#PW}，内容不打印）"
MYSQL_PWD="\$PW" mysql -ufph --get-server-public-key -h127.0.0.1 free_proxy_hunter -N -B <<'SQL2'
${DB_SQL}
SQL2
REMOTE
)
[ -n "$db" ] || fail "mysql 快照为空"
db=$(printf '%s' "$db" | python3 -c "$DB_PY") || fail "mysql 快照解析失败"

# ---------- 4. 输出 ----------
OUT_PY=$(cat <<'PY'
import json, os, sys

sc = json.loads(os.environ["_SP"])
pr = json.loads(os.environ["_PP"])
db = json.loads(os.environ["_DP"])
api_health = os.environ.get("_SH", "").strip()
snap = {"node": os.environ.get("_NODE"), "window_min": int(os.environ["_WIN"]),
        "scanner": sc, "api_server": {"health": api_health, "prober": pr},
        "mysql": db}

if os.environ.get("_MODE") == "json":
    print(json.dumps(snap, ensure_ascii=False, indent=2))
    sys.exit(0)

print("== scanner /healthz ==")
print("  status=%s uptime=%ss goroutines=%s" % (sc["status"], sc["uptime_s"], sc["goroutines"]))
f = sc.get("round_funnel")
if not f:
    print("  round_funnel: (尚未跑完一轮，或未接线)")
else:
    print("  round_funnel: %s @ %s（耗时 %.1fs）"
          % (f.get("round"), f.get("at"), f.get("elapsed_s") or 0))
    for k in f:
        if k in ("round", "source", "at", "elapsed_s"):
            continue
        print("    %-20s = %s" % (k, f[k]))
print("  task_stats = %s" % sc.get("task_stats"))
print()
print("== api-server ==")
print("  /health = %s" % (api_health or "(不可达)"))
print("  prober（最近 %d 分钟）:" % int(os.environ["_WIN"]))
print("    轮次: %d 轮 claim / %d 轮复验（其中 %d 轮带死库存明细）"
      % (pr["claim_rounds"], pr["check_rounds"], pr["check_rounds_dead_detail"]))
print("    死库存 claim=%d（补货 %d，待确认 %d）"
      % (pr["claimed_dead"], pr["backfilled"], pr["pending_confirm"]))
print("    池整体存活率: %s%%（%d/%d）"
      % (pr["pool_survival_pct"], pr["alive"], pr["checked"]))
print("    在役存活率: %s%%（%d/%d，仅带死库存明细的轮次）"
      % (pr["avail_survival_pct"], pr["avail_alive"], pr["avail_checked"]))
print("    死库存存活率: %s%%（%d/%d）" % (pr["dead_survival_pct"], pr["dead_alive"], pr["dead_checked"]))
print("    复活: %d 条（占死库存复验 %s%%），写回 %d 条"
      % (pr["revived"], pr["revive_pct"], pr["written"]))
print("    上报复验: %d 批拒绝 %d/%d 条（%s%%）"
      % (pr["report_reject_rounds"], pr["rejected"], pr["report_in"],
         round(pr["rejected"] / (pr["report_in"] or 1) * 100, 1)))
print("      拒绝口径: 旧合并文案（05:42Z 前）%d 条 / 结构化后带重试次数 %d 条"
      % (pr["rejected_legacy"], pr["rejected_retried"]))
print()
print("== mysql ==")
for k, vals in db.items():
    print("  %-18s %s" % (k, ", ".join(vals)))
PY
)
_MODE="$MODE" _SH="$api_health" _SP="$scanner" _PP="$prober" _DP="$db" \
  _NODE="$NODE" _WIN="$WINDOW_MIN" python3 -c "$OUT_PY"
