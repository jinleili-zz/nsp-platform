# lockctl：分布式锁状态查看工具

## 背景

`lock` 模块当前基于 redsync + go-redis v9，同时支持 Redis Cluster（`NewRedisClient`）和单节点（`NewStandaloneRedisClient`）。锁以 Redis key 形式存在，value 为 redsync 生成的随机 token，并带有 TTL。

目前缺少一个轻量级的运维/调试工具来查看这些分布式锁的实时状态。因此需要新增一个命令行程序 `lockctl`，放在 `cmd/lockctl` 下。

## 目标

- 支持查看 Redis（单体、集群）中由 `lock` 模块创建的分布式锁状态
- 只读工具，不提供释放/删除等写操作
- 支持精确查询单个锁、按前缀扫描、watch 持续刷新
- 输出支持文本表格和 JSON 两种格式
- 与 `sagactl` 风格保持一致（子命令、flag、环境变量回退、tabwriter 输出）
- 不修改 `lock` 包公共 API，但复用其公开配置类型

## 设计决策

### 方案选择

采用 **方案 A：lockctl 直接连接 Redis 查询**。

`lockctl` 会导入 `lock` 包并复用其公开配置类型（`RedisOption`、`StandaloneRedisOption`）和默认超时/池大小等默认值，但锁状态查询直接通过 go-redis 的 `GET`/`TTL`/`SCAN` 完成，不经过 `lock.Client` / `lock.Lock` 接口，也不向 `lock` 包新增任何公共 API。

选择理由：
- 这是一个只读运维 CLI，不需要为了"复用"而扩展 lock 包公共 API
- 实现直接、测试简单、与 `sagactl` 的独立 CLI 模式一致
- 如果未来确实需要复用锁状态查询能力，可以再把查询逻辑下沉到 `lock` 包

## 架构与目录结构

新增目录：`cmd/lockctl/`

```
cmd/lockctl/
├── main.go          # 入口、flag 解析、子命令分发
├── app.go           # app 结构体、依赖注入、上下文生命周期
├── redis.go         # Redis Cluster / Standalone 客户端创建
├── inspect.go       # 锁状态查询逻辑（GET/TTL/SCAN 等）
├── render.go        # 文本表格 / JSON 输出渲染
├── watch.go         # watch 模式循环刷新
└── main_test.go     # 单元测试（使用 miniredis）
```

### 依赖关系

- `lockctl` 导入 `github.com/jinleili-zz/nsp-platform/lock`，仅使用其 `RedisOption`、`StandaloneRedisOption` 和默认超时/池大小等默认值
- `lockctl` 直接导入 `github.com/redis/go-redis/v9` 执行查询命令
- 不修改 `lock` 包任何文件

## 命令与子命令设计

```
lockctl [--mode cluster|standalone] [connection flags] <command> [args]

Commands:
  show <key>                         查看单个锁的详情
  list --prefix <prefix> [--limit N] 按前缀扫描锁
  watch <key>                        持续刷新单个锁（或 --prefix）
```

### 连接 flags（cluster 模式）

| Flag | 环境变量回退 | 说明 |
|------|--------------|------|
| `--addrs` | `REDIS_ADDRS` | 节点地址列表，逗号分隔 |
| `--username` | `REDIS_USERNAME` | ACL 用户名 |
| `--password` | `REDIS_PASSWORD` | AUTH 密码 |
| `--dial-timeout` | - | 连接超时，默认 5s |
| `--read-timeout` | - | 读取超时，默认 3s |
| `--write-timeout` | - | 写入超时，默认 3s |

### 连接 flags（standalone 模式）

| Flag | 环境变量回退 | 说明 |
|------|--------------|------|
| `--addr` | `REDIS_ADDR` | 单节点地址，如 `localhost:6379` |
| `--username` | `REDIS_USERNAME` | ACL 用户名 |
| `--password` | `REDIS_PASSWORD` | AUTH 密码 |
| 超时参数 | - | 同 cluster 模式默认值 |

### 全局 flags

| Flag | 默认值 | 说明 |
|------|--------|------|
| `--mode` | `standalone` | `cluster` 或 `standalone` |
| `--output` | `table` | `table` 或 `json` |
| `-n` / `--limit` | 100 | 扫描结果上限 |
| `--interval` | `3s` | `watch` 模式刷新间隔 |

### 使用示例

```bash
# 单节点，查看单个锁
REDIS_ADDR=localhost:6379 lockctl show order:pay:ORD-123

# 集群，按前缀扫描
lockctl --mode cluster --addrs redis-0:6379,redis-1:6379,redis-2:6379 list --prefix order:pay: --limit 20

# watch 模式
lockctl --addr localhost:6379 watch order:pay:ORD-123 --interval 2s

# JSON 输出
lockctl --addr localhost:6379 show order:pay:ORD-123 --output json
```

## Redis 连接与模式识别

`redis.go` 中定义统一的 `redisClient` 接口。接口按**业务语义**抽象，而不是暴露 SCAN 协议原语——原因见下一节。

```go
type redisClient interface {
    Get(ctx context.Context, key string) *redis.StringCmd
    TTL(ctx context.Context, key string) *redis.DurationCmd
    // ScanPrefix 在所有相关节点上扫描匹配 prefix 的 key，最多返回 limit 个。
    // standalone 实现见下方；cluster 实现见 "Cluster 模式下的前缀扫描"。
    ScanPrefix(ctx context.Context, prefix string, limit int) ([]string, error)
    Close() error
}
```

- `--mode=cluster`：使用 `redis.NewClusterClient`
- `--mode=standalone`：使用 `redis.NewClient`
- 启动时执行 `Ping` 验证连通性，与 `lock` 包工厂函数行为一致

### Cluster 模式下的前缀扫描

`ClusterClient.Scan` 不会自动遍历所有 master——它只在路由到的单个节点上执行 `SCAN`。要让 `list` 看到整个集群的锁，`ScanPrefix` 的 cluster 实现必须显式遍历每个 master：

- 通过 `ClusterClient.ForEachMaster(ctx, fn)` 拿到每个 master 的 `*redis.Client`
- 每个 master 上使用 `SCAN cursor MATCH <prefix>* COUNT 100` 循环扫描，直到 cursor 归零
- 合并所有节点结果并去重
- 使用 `--limit` 控制最终返回数量；超过时截断并标记 truncated

> 为什么不把 `Scan` 直接放进接口？因为 `Scan` 的语义在 cluster 与 standalone 之间不等价：cluster 上它只扫一个节点。如果接口暴露 `Scan`，调用方就必须知道底层是哪种客户端、在接口外做类型断言，这会破坏接口抽象。`ScanPrefix` 把"扫描整个集群"这件事下沉到实现内部，调用方只关心业务结果。

#### standalone 实现
单节点上循环 `SCAN cursor MATCH <prefix>* COUNT 100` 直到 cursor 归零，按 `--limit` 截断。

#### cluster 实现
```go
func (c *clusterClient) ScanPrefix(ctx context.Context, prefix string, limit int) ([]string, error) {
    seen := make(map[string]struct{})
    var keys []string
    err := c.client.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
        var cursor uint64
        for {
            if ctx.Err() != nil { return ctx.Err() }
            batch, next, err := node.Scan(ctx, cursor, prefix+"*", 100).Result()
            if err != nil { return err }
            for _, k := range batch {
                if _, dup := seen[k]; dup { continue }
                seen[k] = struct{}{}
                keys = append(keys, k)
                if limit > 0 && len(keys) >= limit { return errStopScan }
            }
            if next == 0 { return nil }
            cursor = next
        }
    })
    // errStopScan 用于早停；其他错误向上传递。
    if err != nil && !errors.Is(err, errStopScan) { return nil, err }
    return keys, nil
}
```

## 数据模型与输出

### 内部结构体

```go
type lockStatus struct {
    Key      string        `json:"key"`
    Exists   bool          `json:"exists"`
    Value    string        `json:"value,omitempty"`
    TTL      time.Duration `json:"ttl"`
    TTLHuman string        `json:"ttl_human,omitempty"`
}
```

### 字段说明

| 字段 | 来源 | 说明 |
|------|------|------|
| `key` | 命令参数 / SCAN | 锁的 Redis key |
| `exists` | GET 是否返回 nil | key 是否存在 |
| `value` | GET | redsync 写入的随机 token |
| `ttl` | TTL | 剩余过期时间 |
| `ttl_human` | 格式化 | 人眼友好的 TTL 字符串 |

### 输出示例

**show 表格输出：**

```
lock: order:pay:ORD-123
  exists: true
  value:  abc123...
  ttl:    6.8s
```

**list 表格输出：**

```
locks (prefix=order:pay:, limit=20):
KEY                     EXISTS   TTL
order:pay:ORD-123       true     6.8s
order:pay:ORD-124       false    -
```

**JSON 输出：**

```json
{
  "key": "order:pay:ORD-123",
  "exists": true,
  "value": "abc123...",
  "ttl": 6800000000,
  "ttl_human": "6.8s"
}
```

### 关于持有者信息

redsync 的 token 是随机值，没有嵌入 holder 信息，因此 `lockctl` 不尝试解析"哪台实例持有该锁"。判断锁是否被持有的依据是：`exists=true && ttl > 0`。

## 错误处理

| 场景 | 行为 |
|------|------|
| Redis 连接失败 | 立即返回错误，exit code 1 |
| key 不存在 | `exists=false`，TTL 显示 `-`，exit code 0 |
| Cluster 模式下 key 不在当前 slot | go-redis 自动路由，无需处理 |
| SCAN 返回空结果 | 输出 `no locks found`，exit code 0 |
| `--limit` 达到上限 | 输出 `output truncated to N results`，与 `sagactl` 一致 |
| watch 模式下连接断开 | 单次刷新失败打印 warning，继续下一次；连续 3 次失败或上下文取消后退出 |
| 用户按下 Ctrl-C | 优雅退出 watch 循环 |

## 测试策略

| 测试类型 | 方法 | 覆盖点 |
|----------|------|--------|
| 单元测试 | `miniredis/v2` 启动本地 Redis | show / list / watch 基本路径 |
| 参数解析测试 | 直接调用 `app.run([]string{...})` | flag 组合、默认值、缺失必填项 |
| 渲染测试 | 注入 `bytes.Buffer` | table / JSON 输出格式 |
| Cluster 模式 | fake `redisClient` 接口注入 | 多节点 SCAN 合并、去重、limit |
| 错误路径 | 注入返回错误的 fake client | 连接失败、SCAN 失败、watch 失败退出 |

测试约定：
- 使用 `miniredis` 作为本地 Redis 替身，与 `lock` 包测试一致
- 不在测试中写死 Redis 地址、密码或 DSN
- Cluster 协议由 go-redis 自身保证，`lockctl` 只做简单封装

## 不变的部分

- `lock` 包公共 API 不变
- `lock` 包的锁获取/释放语义不变
- 不引入新的外部依赖（go-redis、miniredis 已存在）
