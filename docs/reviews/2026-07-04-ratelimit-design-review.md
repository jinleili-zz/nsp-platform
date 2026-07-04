# Design Review: 限流 (Rate Limiting) 功能设计

**Review 对象:** `docs/superpowers/specs/2026-07-04-ratelimit-design.md`（commit `8dae9ef`）
**Review date:** 2026-07-04
**Focus:** 易用性 / 可扩展性 / 可维护性（含正确性与内部一致性）

---

## 总体评价

方案方向正确：二维 `(source, endpoint)` 规则匹配 + 令牌桶 + `Store` 接口预留分布式扩展，与现有 `auth/trace/config` 的集成示例经核实签名准确（`config.OnChange`、`trace.TraceMiddleware(instanceId)`、`auth.NewSkipperByPath` 均对得上）。主要风险集中在两处内部自相矛盾（限流顺序 vs source 提取、`Allow()` 接口 vs 响应头承诺）以及规则引擎的表达力缺口。以下逐条给出问题与改进建议；`[P1]` 为落地前必须解决，`[P2]` 为应解决，`[P3]` 为建议。

---

## 一、正确性 / 内部一致性

### [P1] 限流顺序与 source 提取器自相矛盾

**位置:** `2026-07-04-ratelimit-design.md:15,91,183`

需求第 4 条与中间件顺序要求限流先于 Auth 执行（`RateLimit → Auth`），但 `DefaultSourceExtractor` 第 1 步是"从 `auth.CredentialFromGin(c)` 取 AccessKey（依赖 auth 中间件）"。已核实 `CredentialFromGin` 读的是 Auth 中间件写入的 `c.Get("nsp.auth.credential")`——Auth 还没执行，该值必然不存在。

**后果:** 提取器第 1 步恒为空、永远回退到第 2 步裸头解析，"依赖 auth 中间件"是不可能生效的死代码。

**改进:** 采用双层限流（pre-auth 防护 + post-auth 配额），两层 source 来源分别明确（详见"已确认的设计决策"）。

### [P1] pre-auth 阶段按未验证 AK 做配额，规则可被伪造头绕过

**位置:** `:91-92,160-167`

限流在 Auth 之前时，从 `Authorization` 头取到的 AK 是未经签名验证的裸值，而规则表按 `AK-A → 100/s` 的按租户配额语义设计。攻击者可伪造 `AK=AK-A` 消耗他人配额，或轮换伪造 AK 规避 `source="*"` 兜底。文档未声明此权衡。

**改进:** 双层架构下，pre-auth 层 source 明确标注"不可信"，只做粗粒度体积防护；按租户的精确配额放到 post-auth 层基于已认证 AK 执行。

---

## 二、易用性

### [P2] 特异性评分无平局破断规则

**位置:** `:101-111`

source/endpoint 各 0/1 分、总分取最低，但同分时谁赢未定义。例：`source="AK-A" endpoint="*"` 与 `source="*" endpoint="/api/1"` 对请求 `AK-A → /api/1` 同为 1 分。命中哪条取决于遍历顺序，配置等价但 rate/burst 不同的规则会产生非确定结果，难以排障。

**改进:** 显式 tie-break——"同分取配置顺序中首条"，并在文档与实现中固定（避免依赖 map 迭代序）。

### [P2] endpoint 不支持前缀匹配，表达力不足

**位置:** `:101-111,117-132`

评分只有精确 (0) / 全局 `*` (1) 两档，无法表达 `/api/v1/*` 这类常见诉求，要细化只能逐路径枚举，规则数随接口数线性膨胀。

**改进:** 增加前缀匹配档（约定末尾 `*` 表示前缀，如 `/api/v1/*`），给予介于精确与全局之间的特异性分。

### [P2] `Reload` 无 error 返回，且示例在每次无关配置变更时重置全部令牌桶

**位置:** `:62,243-249`

`New` 返回 `error` 但 `Reload` 不返回——热更新中的非法配置无法上报。集成示例在 `loader.OnChange` 里无条件调用 `Reload`，而 viper 的 OnChange 在任意字段改动时触发，运维改一个无关字段就会清空所有令牌桶、打断在途突发流量。

**改进:** `Reload` 返回 `error`；示例中比较新旧 `RateLimit` 配置、未变则跳过；令牌桶按 `(source,endpoint)` 内容寻址以支持复用，而非整体清空。

### [P2] 未校验 `rate<=0` / `burst<=0`，静默"全拒"

**位置:** `:147-151`

边界只列 `Burst < Rate → Rate`。已核实 `golang.org/x/time/rate@v0.14.0` 的 `NewLimiter` 不会对零/负值 panic，只是静默存储：`burst<=0` → `reserveN` 中 `n <= lim.burst` 恒 false → 立即拒绝一切；`rate==0` → 初始桶耗尽后永久拒绝。手误配置会无声拉闸。

**改进:** `New`/`Reload` 校验阶段对 `rate<0`、`rate==0`、`burst<=0` 报错或归一化。

---

## 三、可扩展性

### [P2] `Limiter.Allow() bool` 接口与 `X-RateLimit-*` 响应头承诺不匹配

**位置:** `:70,74,193`

文档要求中间件写 `Limit/Remaining/Reset` 头，但接口只暴露 `Allow() bool`；`x/time/rate` 的 `Allow()` 也只返回布尔，`Tokens()` 是另一把锁的近似快照。中间件无法通过接口拿到 Remaining/Reset；Redis Store 同样无法返回。接口对本地与分布式路径都不够用。

**改进（已决）:** 保持 `Allow() bool` 不变，响应头简化为只设 `X-RateLimit-Limit` 与 `Retry-After`，不承诺 Remaining/Reset（令牌桶语义下本就难精确）。

### [P3] Store 命名 / "对齐 lock" 声明不准确

**位置:** `:285-286`

称"Store 抽象对齐 lock"，但已核实 `lock` 包用的是 `Client`/`Lock` 接口、且只有 Redis、无本地后端，并没有 `Store`、也没有"本地↔分布式"切换先例。本设计实际在引入新模式。

**改进:** 文档直接说明本设计在引入"本地默认 + 可注入分布式 Store"的新模式，而非套用 lock 既有模式，避免给后续维护者错误预期。

### [P3] `store.GetLimiter` 以 `"rule:<索引>"` 为 key，分布式路径易冲突

**位置:** `:80,173`

本地 + Reload 清桶时无碍，但承诺的 Redis Store 通常不清空，规则重排会让索引指向不同语义的桶。

**改进:** key 改为按 `(source, endpoint)` 内容寻址（如 `rl:<source>:<endpoint>`），保证规则语义稳定。

---

## 四、可维护性

### [P2] `localStore` 在热 Reload 期间的并发安全未声明

**位置:** `:80,173`

本地存储维护 `map[string]*rate.Limiter`，每请求走 `GetLimiter`，`Reload`"即时生效，清空旧桶"。全文未提及并发保护。`OnChange` 在请求处理过程中触发的 Reload 与并发 `GetLimiter` 读写构成 race（`go test -race` 必报）。

**改进:** 明确并发策略——用 `atomic.Pointer[map[string]*rate.Limiter]` 原子替换整张表（热路径无锁，推荐），或整表 `sync.Mutex` 保护。

### [P3] `Authorization` 头解析重复造轮子

**位置:** `:92`

真实格式是 `NSP-HMAC-SHA256 AK=<ak>, Signature=<sig>`，"纯字符串解析 `AK=<value>`"若不处理 `, ` 分隔符易把 Signature 一起吞掉。`auth` 已有正确实现的 `parseAuthHeader`（私有，`auth/aksk.go:397`）。

**改进:** 让 `auth` 导出 `AccessKeyFromHeader`，由提取器复用，避免解析逻辑分叉（同时顺带解决 pre-auth 取 AK 的来源问题）。

---

## 已确认的设计决策（设计文档修订依据）

| 维度 | 决策 |
|------|------|
| 限流位置 / source 信任 | **双层**：pre-auth 按裸头/IP 粗粒度防护（保护 Auth），post-auth 按已认证 AK 精确配额 |
| Limiter 接口 / 响应头 | 保持 `Allow() bool`；响应头只设 `X-RateLimit-Limit` + `Retry-After`，不承诺 Remaining/Reset |
| endpoint 匹配 | 增加前缀匹配（末尾 `*` 表示前缀，如 `/api/v1/*`），给中间特异性分 |
| tie-break | 同分取配置顺序首条 |
| Reload | 返回 `error`；示例比较新旧配置、未变跳过；桶按 `(source,endpoint)` 内容寻址复用 |
| 参数校验 | `rate<0` / `rate==0` / `burst<=0` 在 `New`/`Reload` 报错 |
| 并发 | `localStore` 用 `atomic.Pointer` 原子整表替换 |
| 命名 | Store 抽象说明为新模式，不套用 lock |
| Store key | 改为 `rl:<source>:<endpoint>` 内容寻址 |
| 复用 | 提取器复用 `auth` 导出的 AK 解析（`auth.AccessKeyFromHeader`） |
