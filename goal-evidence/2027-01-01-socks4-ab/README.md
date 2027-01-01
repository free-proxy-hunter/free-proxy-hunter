# socks4 userid A/B（2027-01-01）

用来回答一个具体问题：把 SOCKS4 请求里的空 userid 换成非空占位 userid，
在**真实在役代理**上到底能多救回多少条？

结论：**0 条**。60 条在役 socks4 上两套报文都是 59/60 成功、无一条差异。
所以这次修复不是 prod 误杀的主因，见 `docs/audits/2027-01-01-liveness-verdict-repair.md` §3。

## 复跑

```bash
# 1) 取一批在役 socks4 地址（只读）
scp get-addrs.sh vps-lax:/tmp/get-addrs.sh
ssh vps-lax 'bash /tmp/get-addrs.sh > /tmp/socks4_addrs.json'

# 2) 编译并运行 A/B
GOOS=linux GOARCH=amd64 go build -o /tmp/socks4ab-bin .
scp /tmp/socks4ab-bin vps-lax:/tmp/socks4ab-bin
ssh vps-lax 'chmod +x /tmp/socks4ab-bin && /tmp/socks4ab-bin < /tmp/socks4_addrs.json'
```

逐条明细落在远端 `/tmp/socks4ab-detail.tsv`（addr / 旧是否成功 / 新是否成功 / 各自失败原因）。

## 为什么这个实验必须做

只凭「24h 内 socks4 的 egress/connect 失败有 93% 之后又判活」推断「是 userid 死锁」，
是**把相关性当因果**：那 93% 也可能只是免费代理的正常抖动。本实验把两套报文放在
**同一批代理、同一个时刻**上跑，才把这条假设证伪。教训记在这里，避免下次再犯。
