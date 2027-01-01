"""T3 验收 #3：被上报复验丢弃的「单次 echo-reject」条目事后到底活没活。

输入（全部来自 vps-lax 生产环境的只读查询或只读探测，脚本可原样重跑）：
  echo_ids.txt         journalctl 里「干净行」（attempts==1 且原因只有 echo-reject、
                       没有「…共 N 条」截断）解析出的 ip/port/protocol/日志时刻
  echo_inventory.tsv   这些 key 在 proxies 表里当前有没有行、什么状态
  echo_obs_near.tsv    这些 key 在 checks 里的全部观测（11 列）
  checks_survival.tsv  全量观测流（11 列），算按失败类型分组的配对基线

三个小节：
  A 日志时刻之后的存活 —— 这些条目真的活着吗
  B 已入库 vs 未入库   —— 新口径真正改变的是哪一批
  C 死库存配对基线     —— 同一天同一批观测里，「上一次失败 → 下一次观测」
                          按失败类型分组，作对照
"""
import collections
from datetime import datetime

PLAN = "/tmp/t3b"   # 小窗导出（候选 key 的库存行 + 观测）
FULL = "/tmp/t6c"   # 全量观测流导出（2027-01-01T22:16Z）+ 池快照
WIN_MIN = 30


def parse(t):
    try:
        return datetime.strptime(t, "%Y-%m-%d %H:%M:%S.%f")
    except ValueError:
        return datetime.strptime(t, "%Y-%m-%d %H:%M:%S")


def load_obs(path, keyf):
    obs = collections.defaultdict(list)
    for line in open(path):
        f = line.rstrip("\n").split("\t")
        if len(f) < 11:
            continue
        obs[keyf(f)].append((parse(f[6]), f[4] == "1", f[7] or "(none)"))
    return obs


judged = {}
for line in open(f"{PLAN}/echo_ids.txt"):
    ip, port, proto, ts = line.rstrip("\n").split("\t")
    t = datetime.strptime(ts, "%Y/%m/%d %H:%M:%S")
    key = (ip, port, proto)
    judged[key] = max(judged.get(key, t), t)

inv = {}
for name in ("echo_inventory.tsv", "gap_inventory.tsv"):
    try:
        for line in open(f"{PLAN}/{name}"):
            f = line.rstrip("\n").split("\t")
            # echo_inventory：ip port proto id status last_check（缺行 = "ip port proto" 只有 3 列）
            # gap_inventory：ip port proto "ABSENT" 或 id status last_check
            if len(f) < 4 or not f[3].isdigit():
                continue
            inv[(f[0], f[1], f[2])] = (f[3], f[4], f[5] if len(f) > 5 else "-")
    except FileNotFoundError:
        pass

obs = collections.defaultdict(list)
for name in ("echo_obs_near.tsv", "gap_obs.tsv"):
    try:
        obs.update(load_obs(f"{PLAN}/{name}", lambda f: (f[1], f[2], f[3])))
    except FileNotFoundError:
        pass

print("== A 日志时刻之后的存活 ==")
rows = []
for key, t0 in judged.items():
    post = sorted([x for x in obs.get(key, []) if x[0] > t0])
    if not post:
        continue
    lag = (post[0][0] - t0).total_seconds() / 60
    rows.append((key, len(post), post[0][1], lag, any(x[1] for x in post)))
n_alive = sum(1 for r in rows if r[4])
print(f"候选 {len(judged)}；日志后又被探过 {len(rows)}；其中任一次 alive {n_alive}"
      f" = {n_alive/len(judged)*100:.2f}%（分母为全部候选）")
if rows:
    print(f"「日志后确实再被探过」内部：{n_alive}/{len(rows)} = {n_alive/len(rows)*100:.2f}%")
print("明细（key, post_n, first_alive, first_lag_min, any_alive）：")
for r in sorted(rows, key=lambda x: x[3]):
    print("  ", r)

print("\n== B 已入库 vs 未入库 ==")
stat = collections.Counter()
for key, t0 in judged.items():
    st = inv.get(key, ("-", "new", "-"))[1]
    post = sorted([x for x in obs.get(key, []) if x[0] > t0])
    stat[(st, "noobs" if not post else ("alive" if any(x[1] for x in post) else "dead"))] += 1
for k, v in sorted(stat.items()):
    print("  ", k, v)
n_new = sum(1 for k in judged if inv.get(k, ("", "new"))[1] == "new")
print(f"  未入库（不在 proxies）{n_new} 条；已入库 {len(judged) - n_new} 条"
      "（后者旧口径只丢这一次采样、不丢资产）")

print("\n== C 死库存配对基线（上一次失败 → 下一次观测）==")
obs_by_pid = load_obs(f"{FULL}/checks.tsv", lambda f: f[0])
pool = {}
for name in ("pool_dead.tsv", "pool_available.tsv"):
    with open(f"{FULL}/{name}") as fh:
        for line in fh:
            f = line.rstrip("\n").split("\t")
            if f[0].isdigit():
                pool.setdefault(f[0], name.replace("pool_", "").replace(".tsv", ""))


def baseline(since):
    """since=None 用全量观测；否则只看该时刻之后开始的配对（观测新鲜度不同会改结论）。"""
    base = collections.Counter()
    for pid, status in pool.items():
        o = sorted(obs_by_pid.get(pid, []))
        for cur, nxt in zip(o, o[1:]):
            if cur[1] or (since and cur[0] < since):
                continue
            kind = cur[2]
            base[(status, kind, "pairs")] += 1
            base[(status, kind, "alive")] += 1 if nxt[1] else 0
            dt = (nxt[0] - cur[0]).total_seconds() / 60
            if dt <= WIN_MIN:
                base[(status, kind, "win_pairs")] += 1
                base[(status, kind, "win_alive")] += 1 if nxt[1] else 0
    for status in ("dead", "available"):
        kinds = sorted({k[1] for k in base if k[0] == status})
        tot_p = sum(base[(status, k, "pairs")] for k in kinds)
        tot_a = sum(base[(status, k, "alive")] for k in kinds)
        w_p = sum(base[(status, k, "win_pairs")] for k in kinds)
        w_a = sum(base[(status, k, "win_alive")] for k in kinds)
        print(f"  [{status}] 合计 {tot_a}/{tot_p} = {tot_a/tot_p*100 if tot_p else 0:.2f}%"
              f" | ≤{WIN_MIN}min {w_a}/{w_p} = {w_a/w_p*100 if w_p else 0:.2f}%")
        for k in kinds:
            p, a = base[(status, k, "pairs")], base[(status, k, "alive")]
            wp, wa = base[(status, k, "win_pairs")], base[(status, k, "win_alive")]
            print(f"    {k:<16} {a}/{p} = {a/p*100 if p else 0:>6.2f}%"
                  f"   ≤{WIN_MIN}min {wa}/{wp} = {wa/wp*100 if wp else 0:>6.2f}%")


print("--- C1 全量（checks.tsv 全部 30 天观测）")
baseline(None)
print("--- C2 只算 2026-12-29 之后开始的配对（与候选日志同一新鲜度窗口）")
baseline(datetime(2026, 12, 29))
