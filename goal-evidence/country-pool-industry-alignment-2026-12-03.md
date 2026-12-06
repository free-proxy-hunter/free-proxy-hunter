# 对国家池与业内规范的对齐（2026-12-03）

本轮目标：检查整个对客代理池的「按国家分池」能力，对照业内（Oxylabs / Bright Data /
Decodo）的住宅代理选池语法，梳理差异并迭代对齐，闭合「客户在 username 里拼国家码即
可自动路由」这条链路。

## 一、我们与业内的差异盘点

逐项对照三家官方文档后，差异如下（✅ 已对齐 / ⚠ 部分 / ❌ 缺失）：

| 维度 | Oxylabs | Bright Data | Decodo | 我们（本轮前） | 本轮 |
|---|---|---|---|---|---|
| 国家码语法 | `-cc-DE` | `-country-us` | `country=us` | `-country-US` | ✅ 保留并扩展 |
| 国家码大小写 | 大写 | 小写 | 小写 | 只接受大写 | ✅ 大小写均支持 |
| 合法码枚举 | 195 国 | 195 国 | 195 国 | SQL 匹配，无校验无清单 | ✅ 内置 249 国 + EU，`/pool/countries` |
| 城市 | `-city-`, `_` 代替空格 | `-city-sanfrancisco` | `city=`, `_` 代替空格 | ❌ | ✅ `-city-` / `city=`，前缀匹配 |
| 州/省 | `-st-us_california` | `-state-ny` | `state=us_california` | ❌ | ✅ `-state-` / `state=`，前缀匹配 |
| 严格粘性 | `sessid_oneip`（IP 掉线回 502） | `-const` | `session_iplock` | ❌ | ✅ `-sticky-1` / `-const` |
| 会话时长 | `-sesstime-30`（分钟，≤1440） | `-session-` | `sessionduration`（分钟，≤1440） | `-time` / `session-time` / 上限 1h | ✅ 兼容三者名字 + `sessionduration` 按分钟 + 上限改 24h |
| 区域（EU） | `-cn-EU`（大洲） | `-country-eu`（欧盟） | — | ❌ | ✅ `-country-EU` 展开为欧盟 27 国 |
| 用户名条件大小写 | 只看 documento | — | — | `-auth-state`/`auth_state` 分叉 | ✅ 两写法等价（canonicalKey） |
| 认证失败状态码 | 407 | 407 | 407 | **401** | ✅ 改 407 + `Proxy-Authenticate` |
| IP 白名单认证 | ✅ | ✅ | ✅ | ❌ 不支持 | ✅ HTTP+SOCKS5 双入口 |
| 库存可见性 | Dashboard 国家清单+量 | 国家清单+量 | 国家清单+量 | 只有 `/pool/stats` 分组计数 | ✅ `/pool/countries` 每国实时库存 |
| 同会话不同账号隔离 | 独立租约 | 独立租约 | 独立租约 | ❌ 全局共享表（串号） | ✅ 租约键含账号+条件指纹 |
| 国家码写错 | 报错/502 | 报错 | 报错 | ❌ 静默空池 | ✅ 400 +「想写 US?」提示 |

## 二、本轮落地的实质修复

### 1. 内置 ISO 3166-1 国家注册表（`internal/geo`）
- `countries.go`：249 个 alpha-2 码 + 英文名，**全项目唯一**国家码权威来源。
- `regions.go`：区域别名 `EU` → 欧盟 27 国并集（与 Bright Data `-country-eu` 对齐）。
- 校验函数 `IsCountryCode` / `IsRegion`，替换此前只检查「两个大写字母」的弱校验
  （后者会把不存在的 `ZZ` 放过去，仍产出空池）。

### 2. 国家目录端点 `GET /api/v1/pool/countries`
- 一次返回全部 250 行（249 国 + EU），每行带本 Key 池的 `available` 计数、
  可拼的 `username_suffix`（如 `-country-DE`）与现成示例。
- 客户用它做下拉/自行排序，不再靠「调一次试试」猜哪个国家有货。

### 3. 细粒度定位：城市 / 州
- 条件链（Filter / Criteria / Pool 模型 / 提取接口 / 网关解析）全链路支持。
- 匹配用 `LOWER(column) LIKE 'xx%'` 前缀匹配，还原 `_`→空格，支持
  `Los Angeles (Downtown Los Angeles)` 这类带行政区后缀的 GeoIP 名。

### 4. 会话租约键加盐（修真实缺陷）
此前租约表全局共享，客户端可控的 session 名直接做键，导致：
- 跨账号串号（A、B 都用 `session=job1` → B 命中 A 的租约并拿到 A 独占 IP）；
- 改条件不换 IP（US→CN 沿用同 session 仍拿 US 入口）。
现租约键 = KeyID + AccountID + session + 条件指纹（`leaseKeyFor`）。

### 5. 用户名后缀解析修正（三个真实缺陷）
- `-session-time-600` 被误拆成 account=`crawler-a-session`（key 跨段未识别）；
- `-min-speed-` / `-auth-state-` / `-time-` 等**文档承诺支持却解析不出**，
  整串被当账号名；
- 值尾部恰好是 key 名（池名 `us-pool`）被截断值。
现改为「整段最长 key 匹配 + 值吃到下一个『后面还有值的 key』」，并加
`reservedSuffixKeys` 单一来源（`authn.SuffixKey`），校验与解析同口径。

### 6. 严格粘性 `sticky` / `const`
- 池中无可独占新出口时明确 503（附原因），不退化为共享 IP；
- 对应 Bright Data `-const`、Oxylabs `sessid_oneip` 的「宁可失败不换 IP」。

### 7. 认证状态码改 407
- 之前 401 会让 curl 把它当成目标站未授权，不再走代理挑战-应答；
  改 `407 + Proxy-Authenticate` 后客户端能正确二次认证。

### 8. 国家码写错快速失败
- 解析阶段校验；`USA`→提示写 `US`，`UK`→`GB`，未知→引导看 `/pool/countries`。
- 空库存国家 503 文案也给出「该国当前可能无库存」。

### 9. 其他一致性
- `auth_state` / `auth-state` 两种写法统一归一（此前网关解析只认下划线，
  后缀 `-auth-state-solved` 静默无效）；
- 固定代理校验通过后由 GeoIP 回填 country/region/city（客户页可见地理位置）；
- 已验证池缓存键补上 city/region，避免不同城市条件共用同一批已验证代理。

## 三、验证

```
go test ./...（api-server 全包）                    ✅ 全绿
./scripts/check.sh（arch-check --strict + build + vet） ✅ 门禁通过
npx tsc --noEmit / npm run build                    ✅ 通过
Playwright tests/proxy-service-countries.test.ts    ✅ 通过（新增页面实测）
```

实测（生产 pm2 的 api-server，重新构建并重启后）：

```
GET /pool/countries            → 250 行；有货 27 国；US=172、EU=39、NL=32、CN=21
country=USA / ZZ（网关）        → 400 Bad Request（不再是静默空池）
country=EU                     → 200，出口轮换在欧盟成员国
cat      city=Atlanta          → 提取 8 条，全部落在库里 Atlanta 集合（50 条内）
state=California               → 提取 3 条，全部 California
同 session 同条件再请求         → 同一 IP（粘性）
同 session 改 country=US        → 换 IP（租约键含条件指纹）
sticky=1 + 无货条件(AQ)         → 503 + 明确原因
坏凭据                          → 407 + Proxy-Authenticate
```

单测新增：
- `internal/geo/geo_test.go`：国家表完整性/大小写/EU 展开/非法码保留
- `internal/authn/proxy_user_parse_test.go`：全部文档后缀 + 多词值 + 带 `-` 账号名
- `internal/channel/lease_key_test.go`：账号隔离 / 条件变化 / 稳定性 / strict 解析
- `internal/channel/validate_countries_test.go`：非法码拒绝与提示

## 四、遗留与取舍

- **不按大洲码（AF/AS/NA/SA/OC/AN）分池**：它们与 ISO 国家码重名
  （AS=美属萨摩亚、AF=阿富汗…），语义二选一必有一错；只保留无歧义的 `EU`。
  跨国家请写多个码（`country=CN,JP,KR`）。
- **ASN 定位未实现且显式拒绝**：业内用 `-asn-` 圈定运营商，需要库内存储 ASN；
  当前 GeoIP 库是 City 版，不含 ASN。后缀 `-asn-` 已识别，但会**明确返回 400**
  （"暂不支持 asn 定位…请改用 country/city/state"），绝不静默接受——避免客户
  以为 `-asn-56386` 生效却拿到任意出口。
- GeoIP 城市/州为空时会漏筛（免费代理大量 IP 无城市字段）；前缀匹配是
  尽力而为，不保证 100% 覆盖。
- 会话租约键变化意味着**升级后旧租约自然失效**（重启即重建），无需迁移。
- 前端国家目录按 API Key 拉取：未填 Key 时列表为空并给提示（与固定代理页同 Key）。
  既有的 14 个 Playwright 用例（dashboard/scan-history 等）本就未登录直接访问
  受保护路由，长期失效，与本次改动无关，未纳入修复范围。

---

## 五、第二轮补强（同一目标续做，2026-12-03）

第一轮收尾后复核「固定会话 / username-password 设计」，又补上两处业内对齐：

### 5.1 IP 白名单认证（业内三家都有的第二种认证方式）

- 新表 `ip_whitelists`：一条记录 = API Key + IP/CIDR（`1.2.3.4` 或 `10.0.0.0/8`）。
- 认证路径：
  - HTTP 入口：无有效凭据时按 `r.RemoteAddr` 查白名单，命中即用；
  - SOCKS5 入口：客户端只报「无认证」方法时按来源 IP 查白名单，命中即放行。
  - **未命中一律拒绝**（未放行的客户端绝不能免密使用，否则等于公开代理）。
- 白名单命中的 Identity 与用该 Key 做密码认证**完全等价**（计费/限流/选池同一套）。
  唯一差别：没有密码位承载条件，条件改走 `X-Proxy-*` 请求头。
- 管理 API（JWT，按 user_id 隔离）：`GET/POST /api/v1/user/ip-whitelists`、
  `POST /:id/status`、`DELETE /:id`；前端新增「IP 白名单」页并进菜单。
- 单测 `whitelist_test.go` 覆盖：精确 IP / CIDR / 带端口归一 / 停用条目 /
  停用 Key / 真实 Key 回填（回归曾因 `key` 保留字扫描失败返回空 Key）。

### 5.2 会话最长时长对齐 24 小时

- 此前 `max_session` 默认 3600s（1 小时），业内上限是 1440 分钟（24 小时）。
- 改为 86400s；`session_ttl` 默认 600s 不变。`sessionduration`（分钟）与
  `time/session-time`（秒）都受同一上限钳制。

### 5.3 第二轮验证

```
go test ./... / ./scripts/check.sh（arch+build+vet+imports）  ✅
tsc --noEmit / npm run build                                ✅
Playwright tests/proxy-service-countries + ip-whitelist      ✅ 2 个新页面实测通过
```

实测（白名单 127.0.0.1 免密）：
```
curl -x http://127.0.0.1:53363 --proxy-header "X-Proxy-Country: ZZ" → 400（头被解析并校验）
curl -x http://127.0.0.1:53363（无凭据、无条件）                     → 200
curl -x http://127.0.0.1:53363 --proxy-header "X-Proxy-Country: NL" → 200（固定代理优先，符合既定语义）
子账号 country=NL（动态池）                                          → 出口在 NL
```

---

## 六、第三轮：用户名即 KV 约定（2026-12-03）

目标：把「密码鉴权 + 用户名承载条件」做成与业内完全同构的 **`账号-key-value-key-value…`**
约定，让客户从 Oxylabs/Bright Data/Decodo 迁来几乎零改写。

### 6.1 API Key 也能拼 KV（旧模式不再是「条件必须进密码位」）

- `AuthenticateProxy` 新增分支：把用户名拆成「账号 | 条件串」后，若账号（可多段
  拼接，如 `fph-<hash>`）是一个有效 API Key，直接放行并带回后缀条件。
- 于是 `http://fph-<hash>-country-NL:任意值@host:53363` 与
  `http://fph-<hash>:country=NL@host:53363` **两种写法等价**。
- 子账号路径不受影响：密码仍必须匹配（有回归测试防「账号名恰好能匹配 Key」误放行）。

### 6.2 主流厂商键名别名自动归一

`cc`/`country_code`→country，`zone`→pool，`sessid`→session，
`sesstime`→sessionduration（**分钟**），`session_iplock`/`sessid_oneip`/`const`→sticky，
`continent`→region。

- `sesstime` 必须归一到**按分钟**的 sessionduration，不能并进按秒的 `time`——
  否则 Oxylabs 的 `sesstime-30` 会变成 30 秒而不是 30 分钟（差 60 倍）。已加单测锁定。

### 6.3 两个条件来源合并

同一请求里「用户名后缀」与「密码位」的条件**合并**，后缀优先、密码位次之、
请求头兜底。HTTP 与 SOCKS5 两个入口同口径（`mergeValues`）。

### 6.4 KV key 定义单一来源

`authn.suffixKeys` + `authn.keyAliases` 是唯一权威；子账号名校验用
`authn.SuffixKey`（含别名），避免「账号名与条件后缀混淆」。

### 6.5 验证

```
go test ./... / ./scripts/check.sh        ✅
tsc --noEmit / npm run build              ✅
```

实测（生产 pm2 重启后）：
```
fph-<hash>-country-NL:任意值       → 200（API Key 拼 KV 认证通过）
crawler-a-cc-NL-sessid-jobx        → 别名归一为 country=NL & session=jobx，粘性生效
crawler-a-country-us               → 200（小写国家码）
crawler-a-country_code-USA         → 400（别名归一后仍走国家校验）
crawler-a-country-AQ-session_iplock → 503（严格粘性别名生效）
```

前端「代理池服务 → 鉴权方式」页已补完整键表与业内写法示例。

---

## 七、第四轮：抽成独立模块 + 单测保证对齐（2026-12-03）

目标：把「用户名 KV 语法」从散落的 authn/channel 抽成独立模块，用单测锁定
「真的与业内对齐」。

### 7.1 新模块 `internal/proxyuser`（唯一归属）

```
internal/proxyuser/
  proxyuser.go   包注释 + Pair 类型（语法说明）
  keys.go        规范 key 表 + 业内别名表 + IsKey/Canonical/AllKeys/NormalizeName
  parse.go       Parse（拆用户名）+ matchKey + parseKVPairs
  query.go       ParseQuery + Merge（两来源合并，key 归一）
  README.md      设计/语法/扩展指南
  parse_test.go  语法行为单测（覆盖完整性 + 永不 panic + 往返）
  vendor_contract_test.go  厂商契约测试（Oxylabs/BrightData/Decodo 官方写法）
```

`authn/proxy_user.go` 从 ~200 行降到 25 行薄封装；`channel/options.go` 的
canonicalKey/normalizeQuery/mergeValues 全部委托到本模块。改一处即全局一致。

### 7.2 单测

- **19 个测试**、覆盖率 **98.8%**（`go test ./internal/proxyuser -cover`）。
- 关键锁定项：
  - `TestParseDocumentedKeys`：遍历 `canonicalKeys` **强制每个规范 key 都有用例**
    ——新增 key 忘了写用例会直接红。
  - `TestVendorContract`：把三家官方用户名写法当**固定测试向量**，任何人改解析器
    破坏「与业内对齐」即红（5 个厂商子用例）。
  - `TestDurationUnitSemantics`：sesstime/sessionduration=分钟、time=秒 不混。
  - `TestParseNeverPanics`：任意畸形输入不 panic（对客入口硬要求）。
  - `TestParseQueryAndMerge`：后缀 > 密码位 的合并优先级。
  - `TestQueryAndParseRoundTrip`：Query 输出可被 url.ParseQuery 还原。

### 7.3 验证

```
go test ./internal/proxyuser -cover  → ok, 98.8%
go test ./...（全仓）                  → 全绿
./scripts/check.sh（arch+build+vet）   → ✅
重构后生产实测：API Key+KV 200 / 子账号别名 200 / 坏 KV 400（行为不变）
```

### 7.4 设计决策

- **为什么不直接把解析放进 authn**：`channel` 也要用同一套键归一，authn 反过来
  依赖 channel 会成环；独立 leaf 包（只依赖标准库 + proxyuser 自身）最干净。
- **厂商契约测试做成 fixture 而非代码生成**：真值来自三家官方文档逐字抄录，
  人工可 review；改解析规则时它们就是「对外语义没漂」的警报器。

---

## 八、界面落地 + 固定代理不再遮蔽条件池（2026-12-03）

### 8.1 建池表单从手敲升级为库存联动下拉

- 国家：多选下拉，每项带实时库存（US 172 / EU 38 …），有货排前，仍可手输两字母码。
- 城市/州：选中一个国家后**联动**列出该国真实有货的城市/州（带数量）。
- 后端新增 JWT 鉴权 `GET /api/v1/pools/geo-options`（`?country=US` 返回城市/州清单）。
- 列表卡片条件摘要补上「州/省」「城市」标签。

### 8.2 修一个真实缺陷：固定代理遮蔽条件池

**症状**：客户 `pool=xxx` 或 `country=US` 明确按条件选，网关却无条件先派发固定代理
（客户自己托管的某个 IP，不一定满足条件），拿到的是固定 IP——条件形同虚设。

**修复**：`hasExplicitCriteria` 判定请求是否带显式条件（pool/country/city/state/
protocol/anonymity/auth-state/质量阈值任一）。**有任一条件 → 固定代理不抢跑，走条件池**；
仅「无条件全池」请求才让固定代理稳定优先（保留客户「买稳定」的语义）。
`pickNoSession` 与 `assignAndClaim` 两处派发路径同步修。

### 8.3 实测（端到端）

```
提取接口 pool=serve-verify-atl（US+Atlanta）→ 8 个 IP 全部落在 Atlanta 集合
网关 pool=serve-verify-atl → 出口 98.170.57.241 / 74.119.144.60 / 192.252.211.193
                            全部在 Atlanta 集合（不再是固定代理 199.116.114.11）
网关 无条件全池           → 仍是固定代理（稳定优先语义未破坏）
```

新增测试：`pool_geo_options_test.go`（国家清单/联动/非法码拒绝）、
`TestFixedProxyNotShadowingCriteria`（带条件时固定代理不抢跑）、
`tests/pool-geo-linkage.test.ts`（真实页面下拉联动）。
