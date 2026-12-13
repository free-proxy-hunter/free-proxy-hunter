# 池 API 回归测试（e2e）

对**真实运行中的 api-server** 打黑盒回归：不 mock DB、不 mock 网络，直接验证
「客户拿到的行为」与文档承诺一致。每次改动 pool / channel / handler/pool 后
都应该跑一遍。

## 组成

| 文件 | 作用 |
|---|---|
| `harness.py` | 只读夹具：从 `api_keys` 取 key、构造 `urllib` 请求、记录结果（纯标准库，无需 pip 安装） |
| `test_pool_api.py` | 用例：提取/列表/动态、条件与边界、互斥条件、网关（HTTP/SOCKS5）、自检端点 |
| `run.sh` | 一键入口：探测实例 → 跑用例 → 退出码汇总 |

## 快速开始

```bash
# 用正在跑的生产实例（127.0.0.1:53361/53363/53364）
tests/e2e/run.sh

# 指向别处的测试实例
tests/e2e/run.sh --api http://127.0.0.1:53371 --gateway 53373 --socks 53374
```

依赖：Python 3.8+（标准库）、`curl`（网关用例用它，保证走真实代理语义）。
DB 连接参数默认读 `FPH_DB_*`，缺省与 `scripts/source-roi.sh` 一致。
