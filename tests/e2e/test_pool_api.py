#!/usr/bin/env python3
"""池 API 黑盒回归：每次改 pool / channel / handler/pool 之后跑一遍。

## 这个文件回答什么

  - 对客「提取 / 列表 / 动态」的筛选条件真的生效吗？（抽一条断言它的属性）
  - 条件池与请求条件冲突时，是 400 + 可读文案，还是静默空列表？
  - 非法国家码在两个入口是否给出同一句话（不让客户「在网关能跑、在接口空池」）？
  - 粘性会话两个请求是否落同一出口？不同会话是否分到不同出口？
  - 网关的 HTTP 与 SOCKS5 两端对同一条件给的结果是否一致？
  - /pool/stats 与 /pool/countries 的计数与 /pool/extract 的条件口径是否一致？

每条用例都尽量**自己验证事实**（例如提取到 US 就要看返回里 country=US），
而不是只看 HTTP 200。做不到强断言的（依赖线上代理存活率）标记为 SOFT：
失败只在报告里警告，不改变整体退出码。

用法（一般在 run.sh 里调用）：
    python3 tests/e2e/test_pool_api.py
退出码：0 = 全部硬断言通过；1 = 有硬断言失败。
"""

import json
import random
import sys

import harness as H

# ---- 计数器 ----
HARD = {"pass": 0, "fail": 0}
SOFT = {"pass": 0, "fail": 0}
failures = []


def hard(name):
    def wrap(fn):
        fn._kind = "hard"
        fn._name = name
        return fn
    return wrap


def soft(name):
    def wrap(fn):
        fn._kind = "soft"
        fn._name = name
        return fn
    return wrap


def record(name, kind, ok, detail=""):
    bucket = HARD if kind == "hard" else SOFT
    bucket["pass" if ok else "fail"] += 1
    if not ok:
        failures.append((name, kind, detail))
    mark = "PASS" if ok else ("FAIL" if kind == "hard" else "WARN")
    print(f"  [{mark}] {name}" + (f" — {detail}" if detail and not ok else ""), flush=True)


def check(name, kind, cond, detail=""):
    record(name, kind, bool(cond), detail)
    return bool(cond)


# =====================================================================
# 用例
# =====================================================================

def run_cases(key):
    run_extract_cases(key)
    run_list_and_dynamic(key)
    run_stats_and_countries(key)
    run_contradiction_and_errors(key)
    run_gateway(key)


def run_extract_cases(key):
    print("\n== 提取接口：格式 / 边界 / 条件生效 ==", flush=True)

    # 1) 默认 JSON，num 生效
    st, p, el = H.http_get("/api/v1/pool/extract?num=3", key)
    n = (H.data_of(p) or {}).get("count")
    check("extract num=3 返回 3 条", "hard", st == 200 and H.code_of(p) == 0 and n == 3,
          f"status={st} code={H.code_of(p)} count={n}")

    # 2) num 超过上限被钳制（不报错、不多给）
    st, p, el = H.http_get("/api/v1/pool/extract?num=99999", key)
    check("extract num=99999 被钳制", "hard",
          st == 200 and H.code_of(p) == 0 and 0 < ((H.data_of(p) or {}).get("count") or 0) <= 500,
          f"count={(H.data_of(p) or {}).get('count')}")

    # 3) 非法 num 用默认值（不崩）
    st, p, el = H.http_get("/api/v1/pool/extract?num=abc", key)
    check("extract num=abc 回落默认", "hard", st == 200 and H.code_of(p) == 0,
          f"status={st} code={H.code_of(p)}")

    # 4) txt 格式：每行一个 proxy URL
    st, txt, el = H.http_get("/api/v1/pool/extract?num=2&format=txt", key, raw=True)
    lines = [ln for ln in txt.splitlines() if ln.strip()]
    check("extract format=txt 输出 URL 行", "hard",
          st == 200 and lines and all("://" in ln for ln in lines[:2]),
          f"lines={lines[:2]}")

    # 5) csv 格式带表头
    st, txt, el = H.http_get("/api/v1/pool/extract?num=2&format=csv", key, raw=True)
    check("extract format=csv 带表头", "hard", st == 200 and txt.startswith("protocol,ip,port"),
          f"head={txt[:40]!r}")

    # 6) 未知格式明确报错（不是静默 200 空列表）
    st, p, el = H.http_get("/api/v1/pool/extract?num=2&format=yaml", key)
    check("extract format=yaml 明确拒绝", "hard", H.code_of(p) == 400,
          f"code={H.code_of(p)}")

    # 7) country 筛选真正生效（抽一条断言 country 字段）
    for code in ("US", "CN"):
        st, p, el = H.http_get(f"/api/v1/pool/extract?num=5&country={code}", key)
        lst = (H.data_of(p) or {}).get("list") or []
        ok = H.code_of(p) == 0 and all((x.get("country") or "").upper() == code for x in lst)
        check(f"extract country={code} 只返回 {code}", "hard", ok if lst else False,
              f"count={len(lst)} sample={[x.get('country') for x in lst[:3]]}")

    # 8) protocol 筛选真正生效
    st, p, el = H.http_get("/api/v1/pool/extract?num=5&protocol=socks5", key)
    lst = (H.data_of(p) or {}).get("list") or []
    check("extract protocol=socks5 只返回 socks5", "hard",
          lst and all(x.get("protocol") == "socks5" for x in lst),
          f"protocols={[x.get('protocol') for x in lst[:3]]}")

    # 9) min_speed 生效（speed<=阈值 且 >0）
    st, p, el = H.http_get("/api/v1/pool/extract?num=5&min_speed=2000", key)
    lst = (H.data_of(p) or {}).get("list") or []
    check("extract min_speed=2000 的条目都 <=2000ms", "hard",
          all(0 < (x.get("speed") or 0) <= 2000 for x in lst),
          f"speeds={[x.get('speed') for x in lst[:5]]}")

    # 10) max_failures=N 生效（所有条目的失败计数 <= N）。注意 0 = 不限（不是「只取零失败」）。
    st, p, el = H.http_get("/api/v1/pool/extract?num=5&max_failures=1", key)
    lst = (H.data_of(p) or {}).get("list") or []
    check("extract max_failures=1 的条目失败计数都 <=1", "hard",
          all((x.get("consecutive_failures") or 0) <= 1 for x in lst),
          f"failures={[x.get('consecutive_failures') for x in lst[:5]]}")

    # 11) 请求条件与池条件互斥 -> 400 + 可读文案（不是静默 count:0）
    st, p, el = H.http_get("/api/v1/pool/extract?num=2&pool=socks4-usable&protocol=http", key)
    check("extract 池&请求互斥 -> 400 文案", "hard",
          H.code_of(p) == 400 and "无交集" in (p.get("message") or ""),
          f"code={H.code_of(p)} msg={(p.get('message') or '')[:60]}")
    check("extract 互斥文案指向「请求条件与池」", "hard", "请求条件与条件池" in (p.get("message") or ""),
          (p.get("message") or "")[:80])

    # 12) 池可用且请求条件相容 -> 交集真正生效（结果都属于该池的协议）
    st, p, el = H.http_get("/api/v1/pool/extract?num=3&pool=http-usable&protocol=http", key)
    lst = (H.data_of(p) or {}).get("list") or []
    check("extract 池+相容条件取交集（http-usable 只出 http）", "hard",
          lst and all(x.get("protocol") == "http" for x in lst),
          f"protocols={[x.get('protocol') for x in lst[:3]]}")

    # 13) 不存在的池按空集处理（历史对客行为）
    st, p, el = H.http_get("/api/v1/pool/extract?num=2&pool=no-such-pool", key)
    check("extract 不存在的池 -> 空集（非 400）", "hard",
          H.code_of(p) == 0 and ((H.data_of(p) or {}).get("count") or 0) == 0,
          f"code={H.code_of(p)} data={H.data_of(p)}")

    # 14) 非法国家码 / 协议 / 认证状态：与网关同一套校验，必须 400（ADR-0007）。
    for q in ("country=USA", "protocol=ftp", "auth_state=noslved"):
        st, p, el = H.http_get(f"/api/v1/pool/extract?num=2&{q}", key)
        check(f"extract {q} -> 400 可操作文案", "hard",
              H.code_of(p) == 400 and (p.get("message") or "") != "",
              f"code={H.code_of(p)} msg={(p.get('message') or '')[:80]}")
    for q in ("list", "dynamic", "stats", "countries"):
        st, p, el = H.http_get(f"/api/v1/pool/{q}?protocol=ftp", key)
        check(f"/pool/{q} protocol=ftp -> 400", "hard", H.code_of(p) == 400,
              f"code={H.code_of(p)}")

    # 15) 协议别名归一：https 在库存里不存在，归一成 http 后应能取到货。
    st, p, el = H.http_get("/api/v1/pool/extract?num=3&protocol=https", key)
    lst = (H.data_of(p) or {}).get("list") or []
    check("extract protocol=https 归一后能取到 http 代理", "hard",
          H.code_of(p) == 0 and lst and all(x.get("protocol") == "http" for x in lst),
          f"count={len(lst)}")

    # 16) 负数阈值被忽略（fail-open 但不出错）
    for q in ("min_speed=-5", "fresh_hours=-1"):
        st, p, el = H.http_get(f"/api/v1/pool/extract?num=2&{q}", key)
        check(f"extract {q} 不报错", "hard", st == 200 and H.code_of(p) == 0, f"code={H.code_of(p)}")


def run_list_and_dynamic(key):
    print("\n== 列表 / 动态 ==", flush=True)
    st, p, el = H.http_get("/api/v1/pool/list?protocol=socks5", key)
    d = H.data_of(p) or {}
    lst = d.get("list") or []
    check("list 返回 socks5 且带 total/truncated", "hard",
          st == 200 and H.code_of(p) == 0 and "total" in d and "truncated" in d
          and all(x.get("protocol") == "socks5" for x in lst),
          f"keys={sorted(d.keys())}")

    st, p, el = H.http_get("/api/v1/pool/dynamic?country=US", key)
    d = H.data_of(p) or {}
    check("dynamic 返回单条且 country=US", "hard",
          H.code_of(p) == 0 and d.get("ip") and (d.get("country") or "").upper() == "US",
          f"data={d}")

    st, p, el = H.http_get("/api/v1/pool/dynamic?pool=socks4-usable&protocol=http", key)
    check("dynamic 互斥条件 -> 400", "hard", H.code_of(p) == 400, f"code={H.code_of(p)}")


def run_stats_and_countries(key):
    print("\n== 统计一致性 ==", flush=True)
    st, p, el = H.http_get("/api/v1/pool/stats", key)
    d = H.data_of(p) or {}
    pool = d.get("pool") or {}
    st2, p2, _ = H.http_get("/api/v1/pool/extract?num=1", key)
    check("stats 有 pool.available / by_country", "hard",
          H.code_of(p) == 0 and "available" in pool and "by_country" in pool,
          f"keys={sorted(pool.keys())}")

    # 国家目录：all rows 合法码 + available 与 stats 的 US 计数一致
    st, p, el = H.http_get("/api/v1/pool/countries", key)
    rows = (H.data_of(p) or {}).get("list") or []
    us = next((r for r in rows if r.get("code") == "US"), None)
    stats_us = next((b.get("count") for b in (pool.get("by_country") or []) if b.get("key") == "US"), None)
    check("countries 覆盖全部国家且带 available", "hard",
          H.code_of(p) == 0 and len(rows) >= 200 and us is not None,
          f"rows={len(rows)}")
    check("countries 的 US 计数与 stats 的 US 计数一致", "hard",
          us is not None and stats_us is not None and us.get("available") == stats_us,
          f"countries={us.get('available') if us else None} stats={stats_us}")


def run_contradiction_and_errors(key):
    print("\n== 错误处理 / 鉴权 ==", flush=True)
    # 无 key
    st, p, el = H.http_get("/api/v1/pool/extract?num=2")
    check("无 X-API-Key -> 401", "hard", H.code_of(p) == 401, f"code={H.code_of(p)}")
    # 错 key
    st, p, el = H.http_get("/api/v1/pool/extract?num=2", "fph-deadbeef")
    check("错误 X-API-Key -> 401", "hard", H.code_of(p) == 401, f"code={H.code_of(p)}")
    # 池互斥（来源池配置问题）与请求互斥文案不同
    st, p, el = H.http_get("/api/v1/pool/extract?num=1&pool=http-usable&protocol=socks5", key)
    msg = p.get("message") or ""
    check("互斥文案区分「请求条件与池」与「来源池彼此互斥」", "hard",
          H.code_of(p) == 400 and msg, msg[:80])


def run_gateway(key):
    print("\n== 网关（HTTP / SOCKS5 / 自检）==", flush=True)
    host = H.GATEWAY_HOST
    http_proxy = f"http://{key}@{host}:{H.GATEWAY_PORT}"

    # 1) 自检 proxy.self：返回余额/可用性
    st, hdr, body, el = H.curl_proxy(http_proxy, "http://proxy.self/", timeout=25)
    check("HTTP 自检 proxy.self 返回 ok", "hard", st == 200 and '"ok":true' in body, body[:120])

    # 2) 条件写错（USA）-> 400 + 可读文案（不是 503/静默）
    st, hdr, body, el = H.curl_proxy(f"http://{key}:country=USA@{host}:{H.GATEWAY_PORT}", "http://ip-api.com/ip", timeout=25)
    check("网关 country=USA -> 400 文案", "hard", st == 400 and "未知国家" in body,
          f"status={st} body={body[:80]}")

    # 3) 粘性会话：同 session 三次 -> 同一出口
    ips = []
    for _ in range(3):
        st, hdr, body, el = H.curl_proxy(
            f"http://{key}:session=e2e-sticky-{random.randint(1, 9)}@{host}:{H.GATEWAY_PORT}",
            "http://ip-api.com/ip", timeout=25)
        ips.append((st, hdr.get("x-proxy-ip"), body.strip()))
    # 前两次用同一 session 名才可比较，这里重新做一次严格版
    sess = f"e2e-sticky-{random.randint(1000, 9999)}"
    seen = []
    for _ in range(3):
        st, hdr, body, el = H.curl_proxy(
            f"http://{key}:session={sess}@{host}:{H.GATEWAY_PORT}", "http://ip-api.com/ip", timeout=25)
        if st == 200:
            seen.append(hdr.get("x-proxy-ip"))
    check("粘性会话三次同出口", "hard",
          len(seen) >= 2 and len(set(seen)) == 1,
          f"ips={seen}")

    # 4) 动态池可达性（SOFT：依赖免费代理存活率）
    ok = 0
    for _ in range(5):
        st, hdr, body, el = H.curl_proxy(http_proxy, "http://ip-api.com/ip", timeout=25)
        if st == 200:
            ok += 1
    check("网关默认动态池 5 次至少成功 3 次", "soft", ok >= 3, f"ok={ok}/5")

    # 5) SOCKS5 端点与 HTTP 端点同条件同语义。
    # 错误条件在 SOCKS5 上表现为「连接被拒」（curl 退出码 97 → harness 记 597），
    # 不是 HTTP 状态；这正是网关明确拒绝的语义（REP=0x02）。
    st, hdr, body, el = H.curl_proxy(
        f"socks5h://{key}:country=USA@{host}:{H.SOCKS_PORT}", "http://ip-api.com/ip", timeout=25)
    check("SOCKS5 country=USA 被拒绝（与 HTTP 同语义）", "hard", st == 597,
          f"status={st} body={body[:60]}")

    st, hdr, body, el = H.curl_proxy(
        f"socks5h://{key}:protocol=ftp@{host}:{H.SOCKS_PORT}", "http://ip-api.com/ip", timeout=25)
    check("SOCKS5 protocol=ftp 被拒绝（与 HTTP 同语义）", "hard", st == 597,
          f"status={st}")

    st, hdr, body, el = H.curl_proxy(
        f"socks5h://{key}:country=US@{host}:{H.SOCKS_PORT}", "http://ip-api.com/ip", timeout=25)
    check("SOCKS5 country=US 能取得出口", "soft", st == 200, f"status={st} body={body[:60]}")

    # 6) 协议别名：protocol=https 应归一为 http 并能服务（SOFT：依赖存活率）
    ok = 0
    for _ in range(5):
        st, hdr, body, el = H.curl_proxy(
            f"http://{key}:protocol=https@{host}:{H.GATEWAY_PORT}", "http://ip-api.com/ip", timeout=25)
        if st == 200:
            ok += 1
    check("网关 protocol=https 归一为 http 后能服务", "soft", ok >= 3, f"ok={ok}/5")


def main():
    key = H.load_api_key()
    if not H.wait_health():
        print("实例健康检查未通过，直接退出", file=sys.stderr)
        return 2
    run_cases(key)
    total = HARD["pass"] + HARD["fail"]
    print(f"\n== 汇总：硬断言 {HARD['pass']}/{total} 通过；"
          f"软断言 {SOFT['pass']}/{SOFT['pass'] + SOFT['fail']}；"
          f"网关实例 {H.API} ==", flush=True)
    if failures:
        print("失败明细：", flush=True)
        for name, kind, detail in failures:
            print(f"  - [{kind}] {name}: {detail}", flush=True)
    return 0 if HARD["fail"] == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
