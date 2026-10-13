---
name: nsp-use-lock
description: 使用 nsp-platform 的 lock 模块（github.com/jinleili-zz/nsp-platform/lock）。当需要分布式锁、多实例互斥、防并发重复操作、Redis 锁 + Watchdog 自动续期时使用。覆盖 NewRedisClient、Client.New、Lock.Acquire/TryAcquire/Release/Renew、WithTTL/WithRetryCount/WithWatchdog。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 lock 模块

基于 Redis 的分布式锁，支持阻塞/非阻塞获取、自动重试、Watchdog 自动续期。import：`github.com/jinleili-zz/nsp-platform/lock`。

> 注意：接口名是 `Client` / `Lock` / `LockOption`（旧资料里的 `Factory`/`Mutex`/`MutexOption` 已废弃）。

## 何时用 / 不用

- **用**：多实例对**单个资源**的互斥（扣减、防重提交、定时任务抢占）。
- **不用**：跨服务的最终一致性（用 `saga`）；单进程内并发（用 `sync.Mutex`）。

## 核心 API（以代码为准）

**客户端构造**
- `NewRedisClient(opt RedisOption) (Client, error)`：Redis Cluster / Sentinel。
- `NewStandaloneRedisClient(opt StandaloneRedisOption) (Client, error)`：单节点 Redis。
- `client.New(name string, opts ...func(*LockOption)) Lock`：创建一把命名锁。
- `client.Close()`：释放连接池。

**Lock 接口**
```go
Acquire(ctx)     error   // 阻塞获取，按 RetryCount/RetryDelay 重试，耗尽返回 ErrNotAcquired
TryAcquire(ctx)  error   // 非阻塞，立即返回，失败返回 ErrNotAcquired
Release(ctx)     error   // 原子释放
Renew(ctx)       error   // 手动续期（一般用 Watchdog 自动续）
Name()           string
```

**Options**：`WithTTL(d)`、`WithRetryCount(n)`（默认 32）、`WithRetryDelay(d)`（默认 100ms + 抖动）、`WithWatchdog()`（自动续期，避免业务超 TTL 丢锁）。

**错误**：`ErrNotAcquired`（获取失败）、`ErrLockExpired`（锁已过期，Release/Renew 时可能返回）。

## 标准接法

```go
client, _ := lock.NewRedisClient(lock.RedisOption{ /* addrs, username, password, ... */ })
defer client.Close()

mu := client.New("order:pay:ORD-123",                 // 命名规范 {domain}:{type}:{id}
    lock.WithTTL(10*time.Second),
    lock.WithWatchdog(),                               // 业务可能超 10s，开启自动续期
)

ctx, cancel := context.WithTimeout(ctx, 5*time.Second) // 别让 Acquire 无限重试
defer cancel()

if err := mu.Acquire(ctx); err != nil {
    if errors.Is(err, lock.ErrNotAcquired) { /* 别人持有，放弃或降级 */ }
    return err
}
defer mu.Release(context.Background())                 // 注意：释放别用已 cancel 的 ctx
// ... 临界区业务 ...
```

## 常见坑

- **`Acquire` 一直阻塞**：默认重试 32 次、每次约 100–150ms，总计约 3.2–4.8s。务必给 `ctx` 设 Deadline，超出返回 `ErrNotAcquired`。
- **业务没跑完锁就没了**：TTL 设得太短；用 `WithWatchdog()` 自动续期，或把 TTL 设为略大于业务最长耗时。
- **程序崩溃后锁不释放**：靠 TTL 自动过期；TTL 不要设过长，否则其他节点要等很久。
- **锁名冲突/无语义**：用 `{domain}:{resource_type}:{resource_id}` 规范命名。
- **Release 报 `ErrLockExpired`**：锁已过期被别人抢走——业务可能已重复执行，需评估幂等。

## 深入

权威文档 `docs/modules/lock.md`；可运行示例 `examples/lock-demo/`、`examples/lock-demo2/`。选型见 `nsp-platform` skill；排障见 `nsp-diagnose`。
