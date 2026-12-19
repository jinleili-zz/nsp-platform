# Lock 模块

> 包路径：`github.com/jinleili-zz/nsp-platform/lock`

## 功能说明

Lock 模块解决以下问题：

- **分布式互斥**：多实例部署时保证同一资源同一时刻只有一个实例操作
- **自动续约**：Watchdog 机制防止业务执行超时导致锁意外释放
- **防误删保护**：基于 Token 的释放机制，只有持有者才能释放锁
- **优雅降级**：支持阻塞等待（Acquire）和快速失败（TryAcquire）两种模式
- **Redis Cluster 支持**：生产环境直接对接 Redis 集群

---

## 租约与并发使用

每个并发调用方应通过 `client.New(name)` 取得独立对象。同一对象同时只能有一个获取过程或一份尚未释放的租约。重复获取返回 `ErrNotAcquired`，即使 Redis 上已过期也应先调用 `Release` 收尾。确认释放或收到 `ErrLockExpired` 后可以串行复用。切勿保留旧的延迟释放操作跨轮调用，公开接口无法区分同一对象上的旧调用方。

- `Acquire` 依照配置尝试，最少一次。`TryAcquire` 只尝试一次，后续 `Acquire` 仍使用原有预算。非正重试间隔表示立即重试。
- 竞争失败返回 `ErrNotAcquired`。超时或取消可用 `errors.Is` 检查上下文错误。连接、认证和服务端错误保留原始错误链。获取超时后按本次随机令牌尽力清理，若写入结果不明或清理失败，键可能保留到 TTL 到期。
- `Client.Close()` 后调用 `Acquire`、`TryAcquire`、`Renew` 或 `Release`，用 `errors.Is(err, lock.ErrClientClosed)` 判断客户端已关闭。调用方上下文已取消或超时时优先返回上下文错误。原先检查 `redis.ErrClosed` 的代码需改用 `lock.ErrClientClosed`。该错误无法确认锁已释放或过期。
- 手动续租和 Watchdog 续租串行执行。确认失锁、调用 `Release` 或关闭客户端都会停止自动续租。Redis 已确认释放成功或锁已失效时，即使调用上下文同时取消，仍返回 `nil` 或 `ErrLockExpired`。若超时或 Redis 故障导致释放结果不明，应使用新的限时上下文重试释放。客户端关闭前应先释放锁，关闭本身不会删除持有的键。

## 核心接口

```go
// Client 分布式锁客户端接口
type Client interface {
    // New 创建一个命名的分布式锁
    // name 是锁的全局唯一标识，推荐命名规范：{domain}:{resource_type}:{resource_id}
    // 示例："order:pay:ORD-123"
    New(name string, opts ...func(*LockOption)) Lock

    // Close 释放底层连接池
    Close() error
}

// Lock 分布式锁接口
type Lock interface {
    // Acquire 阻塞获取锁，直到成功、ctx 取消或超时
    // 内部按 RetryCount 和 RetryDelay 重试
    // 返回 ErrNotAcquired 表示锁竞争或当前对象仍在使用中
    // 返回 ctx.Err() 表示上下文取消或超时
    Acquire(ctx context.Context) error

    // TryAcquire 非阻塞尝试获取锁
    // 仅尝试一次，仍需等待 Redis 响应
    // 返回 ErrNotAcquired 表示锁竞争或当前对象仍在使用中
    TryAcquire(ctx context.Context) error

    // Release 释放锁
    // 只有持有者（通过 Token 标识）才能释放
    // 返回 ErrLockExpired 表示锁已过期或不属于当前持有者
    Release(ctx context.Context) error

    // Renew 续约，重置 TTL 为初始值
    // 返回 ErrLockExpired 表示锁已过期
    Renew(ctx context.Context) error

    // Name 返回锁名称
    Name() string
}
```

---

## 配置项

### LockOption

| 字段名 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `TTL` | `time.Duration` | `8s` | 锁自动过期时间 |
| `RetryCount` | `int` | `32` | Acquire 总尝试次数（含首次），最后一次仍有竞争时返回 ErrNotAcquired。TryAcquire 固定仅尝试 1 次 |
| `RetryDelay` | `time.Duration` | `100ms` | 重试基础间隔（实际 = RetryDelay + 随机抖动，抖动范围 [0, RetryDelay/2)） |
| `EnableWatchdog` | `bool` | `false` | 启用自动续约（每 TTL/3 续约一次） |

### RedisOption（Redis Cluster）

| 字段名 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `Addrs` | `[]string` | **必填** | Redis Cluster 节点地址列表 |
| `Username` | `string` | `""` | Redis ACL 用户名，空值时退回传统密码认证 |
| `Password` | `string` | `""` | Redis AUTH 密码 |
| `PoolSize` | `int` | `10` | 每节点连接池大小 |
| `DialTimeout` | `time.Duration` | `5s` | 连接超时 |
| `ReadTimeout` | `time.Duration` | `3s` | 读取超时 |
| `WriteTimeout` | `time.Duration` | `3s` | 写入超时 |
| `RouteByLatency` | `bool` | `false` | 读命令路由到最低延迟节点 |
| `RouteRandomly` | `bool` | `false` | 读命令随机路由到主/从节点以分散读负载；与 `RouteByLatency` 同时开启时后者优先 |

### StandaloneRedisOption（单节点，仅开发/测试）

| 字段名 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `Addr` | `string` | **必填** | Redis 地址，通过 `REDIS_ADDR` 传入 |
| `Username` | `string` | `""` | Redis ACL 用户名，空值时退回传统密码认证 |
| `Password` | `string` | `""` | Redis AUTH 密码 |
| `PoolSize` | `int` | `10` | 连接池大小 |
| `DialTimeout` | `time.Duration` | `5s` | 连接超时 |
| `ReadTimeout` | `time.Duration` | `3s` | 读取超时 |
| `WriteTimeout` | `time.Duration` | `3s` | 写入超时 |

---

## 快速使用

> **连接性检查**：`NewRedisClient` 和 `NewStandaloneRedisClient` 在返回前都会执行一次带超时（`DialTimeout`）的 Redis `PING`；若连不上会返回带上下文的错误（如 `lock: redis cluster unreachable: ...`），调用方应处理该错误。

- 生产环境使用 `lock.NewRedisClient(lock.RedisOption{...})` 连接 Redis Cluster。
- 本地开发/测试使用 `lock.NewStandaloneRedisClient(lock.StandaloneRedisOption{...})` 连接单节点 Redis。

### 基础获取/释放

```go
package main

import (
    "context"
    "errors"
    "fmt"
    "os"
    "strings"
    "time"

    "github.com/jinleili-zz/nsp-platform/lock"
)

func main() {
    // 1. 创建客户端（生产环境使用 Redis Cluster）
    client, err := lock.NewRedisClient(lock.RedisOption{
        Addrs:    strings.Split(os.Getenv("REDIS_ADDR"), ","),
        Password: os.Getenv("REDIS_PASSWORD"),
    })
    if err != nil {
        panic(err)
    }
    defer client.Close()

    // 2. 创建锁（推荐命名：{domain}:{resource_type}:{resource_id}）
    orderLock := client.New("order:pay:ORD-123",
        lock.WithTTL(10*time.Second),
    )

    // 3. 获取锁
    ctx := context.Background()
    if err := orderLock.Acquire(ctx); err != nil {
        if errors.Is(err, lock.ErrNotAcquired) {
            fmt.Println("锁被其他节点持有，稍后重试")
            return
        }
        panic(err)
    }
    defer orderLock.Release(ctx)

    // 4. 执行业务逻辑（持锁期间）
    fmt.Println("正在处理订单支付...")
    time.Sleep(500 * time.Millisecond)
    fmt.Println("支付完成")
}
```

### 单节点模式（开发/测试）

仅用于本地开发或 demo，连接单个 Redis 节点：

```go
client, err := lock.NewStandaloneRedisClient(lock.StandaloneRedisOption{
    Addr: os.Getenv("REDIS_ADDR"),
})
if err != nil {
    panic(err)
}
defer client.Close()

// 之后用法与 Redis Cluster 完全一致
orderLock := client.New("order:pay:ORD-123", lock.WithTTL(10*time.Second))
```

### Redis ACL 认证

```go
client, err := lock.NewRedisClient(lock.RedisOption{
    Addrs:    strings.Split(os.Getenv("REDIS_ADDR"), ","),
    Username: os.Getenv("REDIS_USERNAME"),
    Password: os.Getenv("REDIS_PASSWORD"),
})
if err != nil {
    panic(err)
}
defer client.Close()
```

### 快速失败模式（TryAcquire）

```go
func processPayment(client lock.Client, orderID string) error {
    payLock := client.New("order:pay:"+orderID,
        lock.WithTTL(30*time.Second),
    )

    ctx := context.Background()

    // 非阻塞尝试获取锁
    if err := payLock.TryAcquire(ctx); err != nil {
        if errors.Is(err, lock.ErrNotAcquired) {
            // 锁被占用，立即返回，不等待
            return fmt.Errorf("订单 %s 正在被其他实例处理", orderID)
        }
        return err
    }
    defer payLock.Release(ctx)

    // 执行支付逻辑
    return doPayment(orderID)
}
```

### 启用 Watchdog 自动续约

```go
func longRunningTask(client lock.Client, taskID string) error {
    // 业务执行时间可能超过 TTL，启用 Watchdog 自动续约
    taskLock := client.New("task:report:"+taskID,
        lock.WithTTL(5*time.Second),
        lock.WithWatchdog(),  // 每 TTL/3 ≈ 1.67s 自动续约
    )

    ctx := context.Background()
    if err := taskLock.Acquire(ctx); err != nil {
        return err
    }
    defer taskLock.Release(ctx)  // Release 会自动停止 Watchdog

    // 执行耗时任务（可能超过 5 秒）
    fmt.Println("开始生成报表...")
    time.Sleep(15 * time.Second)  // 模拟耗时操作
    fmt.Println("报表生成完成")

    return nil
}
```

### 带超时的获取

```go
func acquireWithTimeout(client lock.Client, resourceID string) error {
    resourceLock := client.New("resource:process:"+resourceID,
        lock.WithTTL(10*time.Second),
        lock.WithRetryCount(100),
        lock.WithRetryDelay(200*time.Millisecond),
    )

    // 最多等待 5 秒
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()

    if err := resourceLock.Acquire(ctx); err != nil {
        if errors.Is(err, context.DeadlineExceeded) {
            return fmt.Errorf("等待锁超时，资源 %s 繁忙", resourceID)
        }
        return err
    }
    defer resourceLock.Release(context.Background())

    // 执行业务逻辑
    return processResource(resourceID)
}
```

---

## 与其他模块集成

### 结合 Logger 记录锁操作

```go
import (
    "github.com/jinleili-zz/nsp-platform/lock"
    "github.com/jinleili-zz/nsp-platform/logger"
)

func processWithLock(ctx context.Context, client lock.Client, orderID string) error {
    lockName := "order:pay:" + orderID
    orderLock := client.New(lockName, lock.WithTTL(10*time.Second))

    logger.InfoContext(ctx, "尝试获取分布式锁", "lock_name", lockName)

    if err := orderLock.Acquire(ctx); err != nil {
        logger.WarnContext(ctx, "获取锁失败", "lock_name", lockName, logger.FieldError, err)
        return err
    }
    defer func() {
        if err := orderLock.Release(ctx); err != nil {
            logger.ErrorContext(ctx, "释放锁失败", "lock_name", lockName, logger.FieldError, err)
        } else {
            logger.InfoContext(ctx, "锁已释放", "lock_name", lockName)
        }
    }()

    logger.InfoContext(ctx, "成功获取锁，开始处理业务", "lock_name", lockName)

    // 业务逻辑
    return nil
}
```

### 在 Gin Handler 中使用

```go
import (
    "net/http"

    "github.com/gin-gonic/gin"
    "github.com/jinleili-zz/nsp-platform/lock"
    "github.com/jinleili-zz/nsp-platform/logger"
)

type PaymentHandler struct {
    lockClient lock.Client
}

func (h *PaymentHandler) Pay(c *gin.Context) {
    orderID := c.Param("order_id")
    ctx := c.Request.Context()

    payLock := h.lockClient.New("order:pay:"+orderID,
        lock.WithTTL(30*time.Second),
        lock.WithWatchdog(),
    )

    // 非阻塞尝试，避免用户长时间等待
    if err := payLock.TryAcquire(ctx); err != nil {
        if errors.Is(err, lock.ErrNotAcquired) {
            c.JSON(http.StatusConflict, gin.H{
                "code":    409,
                "message": "订单正在处理中，请勿重复提交",
            })
            return
        }
        logger.ErrorContext(ctx, "获取锁异常", logger.FieldError, err)
        c.JSON(http.StatusInternalServerError, gin.H{"code": 500, "message": "系统繁忙"})
        return
    }
    defer payLock.Release(ctx)

    // 处理支付
    if err := h.processPayment(ctx, orderID); err != nil {
        c.JSON(http.StatusBadRequest, gin.H{"code": 400, "message": err.Error()})
        return
    }

    c.JSON(http.StatusOK, gin.H{"code": 0, "message": "支付成功"})
}
```

---

## 注意事项

### 锁命名规范

推荐格式：`{domain}:{resource_type}:{resource_id}`

```go
// 正确示例
"order:pay:ORD-123"          // 订单支付
"inventory:deduct:SKU-456"   // 库存扣减
"user:bindphone:U-789"       // 用户绑定手机
"task:report:TASK-001"       // 任务处理

// 错误示例
"lock1"                      // 无语义，难以追踪
"order-pay-ORD-123"          // 使用连字符，不便解析
```

### 性能提示

- **TTL 设置**：略大于业务最长执行时间，避免误过期
- **Watchdog 使用**：执行时间不确定时启用，但会增加 Redis 负载
- **连接池大小**：按并发量调整，默认 10 通常足够

### 常见错误

```go
// 错误：忘记释放锁
func bad1(client lock.Client) {
    l := client.New("demo:lock")
    l.Acquire(ctx)
    // 缺少 defer l.Release(ctx)
    doSomething()
}  // 锁会在 TTL 后自动过期，但期间其他实例无法获取

// 正确：始终 defer Release
func good1(client lock.Client) {
    l := client.New("demo:lock")
    if err := l.Acquire(ctx); err != nil {
        return err
    }
    defer l.Release(ctx)
    doSomething()
}

// 正确：Release 使用 Background context 确保能正常释放
func good2(client lock.Client, ctx context.Context) {
    l := client.New("demo:lock")
    if err := l.Acquire(ctx); err != nil {
        return err
    }
    defer l.Release(context.Background())
    doSomething()
}
```

---

## 错误类型

| 错误 | 说明 | 处理建议 |
|------|------|----------|
| `ErrNotAcquired` | 锁竞争或当前对象仍在使用中 | 重试或返回"资源繁忙" |
| `ErrLockExpired` | 锁已过期或不属于当前持有者 | 检查 TTL 设置，考虑启用 Watchdog |
| `ErrClientClosed` | 客户端已关闭，无法确认锁的归属 | 停止使用该客户端。后续操作需要新客户端，原锁可能保留至 TTL 到期 |
