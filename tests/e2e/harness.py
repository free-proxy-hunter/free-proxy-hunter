"""池 API e2e 测试的共享夹具（纯标准库，无第三方依赖）。

设计目标：
  - 只读外部世界：从 api_keys 取一把有效 key（不打码打印），不对库做任何写操作；
  - 请求一律用标准库 urllib，失败也返回 (status, body, elapsed)，由用例断言；
  - 所有「实例地址 / 端口」都可通过环境变量覆盖，默认指向本机生产实例。

为什么 gRPC/HTTP 库一个都不引：本仓库的门禁只保证 Go 与前端能构建，测试环境
不保证有 pip 网络。标准库足够打这几个端点。
"""

import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

# 默认实例地址（与 configs/config.yaml 一致）。
API = os.environ.get("FPH_E2E_API", "http://127.0.0.1:53361")
GATEWAY_PORT = os.environ.get("FPH_E2E_GATEWAY_PORT", "53363")
SOCKS_PORT = os.environ.get("FPH_E2E_SOCKS_PORT", "53364")
GATEWAY_HOST = os.environ.get("FPH_E2E_GATEWAY_HOST", "127.0.0.1")

# 数据库连接（与 scripts/source-roi.sh 同一组默认值）。
DB_HOST = os.environ.get("FPH_DB_HOST", "local-server-002")
DB_PORT = os.environ.get("FPH_DB_PORT", "30306")
DB_USER = os.environ.get("FPH_DB_USER", "root")
DB_PASS = os.environ.get("FPH_DB_PASS", "nopasswd")
DB_NAME = os.environ.get("FPH_DB_NAME", "free_proxy_hunter")


def log(msg):
    print(f"[e2e] {msg}", flush=True)


def _mysql(sql):
    """执行只读 SQL，返回 stdout（制表符分隔、无表头）。"""
    env = dict(os.environ, MYSQL_PWD=DB_PASS)
    cmd = [
        "mysql", f"-h{DB_HOST}", f"-P{DB_PORT}", f"-u{DB_USER}", DB_NAME, "-N", "-B", "-e", sql,
    ]
    out = subprocess.run(cmd, capture_output=True, text=True, env=env, timeout=20)
    if out.returncode != 0:
        raise RuntimeError(f"mysql 失败: {out.stderr.strip()}")
    return out.stdout


def db_query(sql):
    rows = [line for line in _mysql(sql).splitlines() if line]
    return [tuple(r.split("\t")) for r in rows]


def load_api_key():
    """取一把 status=active 的 key。只打印长度，绝不打印明文。"""
    rows = db_query("SELECT `key` FROM api_keys WHERE status='active' LIMIT 1")
    if not rows:
        raise RuntimeError("库里没有 active 的 api_key，无法跑对客用例")
    key = rows[0][0]
    log(f"使用 API Key（长度 {len(key)}，前缀 {key[:4]}***）")
    return key


def http_get(path, key=None, raw=False):
    """GET 一个 API 端点，返回 (status, parsed_or_text, elapsed_seconds)。"""
    url = API.rstrip("/") + path
    req = urllib.request.Request(url)
    if key:
        req.add_header("X-API-Key", key)
    started = time.time()
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            body = resp.read()
            status = resp.status
    except urllib.error.HTTPError as e:
        body = e.read()
        status = e.code
    except Exception as e:  # 连接失败等
        return 0, str(e), time.time() - started
    elapsed = time.time() - started
    text = body.decode("utf-8", "replace")
    if raw:
        return status, text, elapsed
    try:
        return status, json.loads(text), elapsed
    except json.JSONDecodeError:
        return status, text, elapsed


def code_of(payload):
    """api-server 的业务码在 body.code（HTTP 通常仍是 200）。"""
    if isinstance(payload, dict):
        return payload.get("code")
    return None


def data_of(payload):
    if isinstance(payload, dict):
        return payload.get("data")
    return None


def curl_proxy(proxy_url, target, timeout=20):
    """经代理请求目标，返回 (http_code, headers_dict, body, elapsed)。

    **兼容 SOCKS5 的 curl 退出码**：客户端连我们的 SOCKS5 入口时，错误条件
    （如 country=USA）表现为「SOCKS5 连接被拒」而不是一个 HTTP 状态——
    curl 直接以 97 退出、stdout 为空。这不是「请求失败」，而是网关给出了
    明确的服务端答复（SOCKS REP=0x02），用例应据此断言。
    """
    started = time.time()
    cmd = [
        "curl", "-sS", "-m", str(timeout),
        "-D", "-", "-o", "-",  # 头与体都打到 stdout，用标记切分
        "--proxy", proxy_url, target,
    ]
    out = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout + 5)
    elapsed = time.time() - started
    code = 0
    # curl 的 SOCKS 退出码：97 = SOCKS5 连接未完成（服务端 REP 非 0 或不可达）。
    # 记为 597 以便与「真的没收到任何响应」(0) 区分开。
    if out.returncode == 97:
        code = 597
    status = 0
    headers = {}
    body = out.stdout
    # curl -D - 把响应头与响应体顺序写出；CONNECT 场景有两段头（200 Connection
    # established + 目标响应），只解析最后一段（目标响应）的状态码。
    blocks = body.replace("\r", "").split("\n\n")
    for block in blocks:
        lines = block.splitlines()
        if not lines:
            continue
        first = lines[0]
        if first.startswith("HTTP/"):
            parts = first.split()
            if len(parts) >= 2 and parts[1].isdigit():
                status = int(parts[1])
            headers = {}
            for ln in lines[1:]:
                if ":" in ln:
                    k, v = ln.split(":", 1)
                    headers[k.strip().lower()] = v.strip()
    # 最后一段是响应体
    if len(blocks) >= 2:
        body = blocks[-1]
    if code == 597 and status == 0:
        status = code
        body = out.stderr.strip() or "SOCKS5 connection refused by gateway"
    return status, headers, body, elapsed


def socks_proxy_url(key_suffix=""):
    """构造 SOCKS5 入口的代理 URL。socks5h 表示域名由代理解析。"""
    return f"socks5h://{urllib.parse.quote(key_suffix, safe='')}@{GATEWAY_HOST}:{SOCKS_PORT}"


def http_proxy_url(key_suffix):
    """构造 HTTP 网关的代理 URL（key 在用户名位、条件在密码位）。"""
    return f"http://{urllib.parse.quote(key_suffix, safe='')}@{GATEWAY_HOST}:{GATEWAY_PORT}"


def wait_health(timeout=15):
    """等实例健康检查就绪（启测试实例时用）。"""
    deadline = time.time() + timeout
    while time.time() < deadline:
        status, payload, _ = http_get("/health")
        if status == 200:
            return True
        time.sleep(0.5)
    return False


class Case:
    """一条用例的结果。"""

    def __init__(self, name):
        self.name = name
        self.ok = False
        self.detail = ""

    def __repr__(self):
        return f"<{self.name} {'PASS' if self.ok else 'FAIL'}>"


def main_not_used():  # pragma: no cover
    sys.exit("这是夹具模块，用例入口是 test_pool_api.py")
