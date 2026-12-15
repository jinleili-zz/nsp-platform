# 配置管理模块实现说明

## 实现概述

包 `github.com/jinleili-zz/nsp-platform/config` 使用 Viper 加载配置。`config.go` 定义接口，`viper.go` 管理配置读取与文件监听。

## 核心组件

### 1. 接口层 (`config.go`)

- **Loader 接口**: 业务代码只依赖此接口
  - `Load(target any) error` - 加载并反序列化配置
  - `OnChange(fn func(apply func(any) error))` - 注册配置变更回调
  - `Close()` - 停止监听并释放资源（可多次调用）

- **Option 结构体**: 配置选项
  - `ConfigFile` - 配置文件完整路径
  - `ConfigName` + `ConfigPaths` - 配置文件名和搜索路径
  - `ConfigType` - 配置格式（yaml/json/toml）
  - `Defaults` - 默认值映射
  - `Watch` - 是否开启热更新
  - `EnvPrefix` - 环境变量前缀

### 2. 实现层 (`viper.go`)

开启 `Watch` 后，首次读取和严格解码成功时，Loader 通过 fsnotify 监听配置文件所在目录。监听初始化失败时 `Load` 返回错误，下次加载可重试。写入、原子替换和符号链接目标切换会触发重读。防抖窗口为 50ms，回调按注册顺序串行执行。慢回调期间若再次重读，尚未派发的通知合并到最新一轮，等最后一次事件的防抖窗口结束后再派发。重读失败也可能收到通知，`apply` 读取最近一次成功载入的配置。

`Close` 可重复调用，取消待执行的防抖定时器，等待监听循环退出并关闭监听描述符。回调内可以调用 `Close`。已开始的回调可以执行完，后续回调会跳过。关闭后仍可手动 `Load`，不会重启监听。文件被移除或监听器报错时本轮监听结束，需要创建新 Loader 才能重新监听。

`Load` 和回调的 `apply` 通过同一把互斥锁保护 Viper，并使用 `UnmarshalExact` 检查未知字段。回调在锁外执行，单个回调的 panic 不影响后续回调。监听资源回收、关闭时序和回调并发用例见 `watch_test.go` 与 `callback_serialization_test.go`。

### 3. 测试覆盖 (`config_test.go`)

实现了 11 个测试用例，覆盖：

1. `Test_Load_YAML` - YAML 格式加载
2. `Test_Load_JSON` - JSON 格式加载
3. `Test_Load_DefaultValue` - 默认值使用
4. `Test_Load_EnvOverride` - 环境变量覆盖
5. `Test_Load_UnknownField` - 未知字段检测（严格模式）
6. `Test_Load_FileNotFound` - 文件不存在错误处理
7. `Test_OnChange_Triggered` - 热更新回调触发
8. `Test_OnChange_MultipleCallbacks` - 多回调按序执行
9. `Test_OnChange_WatchFalse` - Watch 关闭时回调注册
10. `Test_Close_StopsWatch` - Close 停止监听
11. `Test_OnChange_PanicRecovery` - 回调 panic 恢复

## 依赖要求

需要在 `go.mod` 中添加以下依赖：

```go
require (
    github.com/spf13/viper v1.21.0
    github.com/fsnotify/fsnotify v1.9.0
)
```

**注意**: 这些依赖已在当前 go.mod 中存在，无需额外添加。

## 使用示例

```go
type ServerConfig struct {
    Host string `mapstructure:"host"`
    Port int    `mapstructure:"port"`
}

type AppConfig struct {
    Server ServerConfig `mapstructure:"server"`
    Debug  bool         `mapstructure:"debug"`
}

func main() {
    loader, err := config.New(config.Option{
        ConfigFile: "./config/config.yaml",
        Watch:      true,
        EnvPrefix:  "NSP",
        Defaults: map[string]any{
            "server.port": 8080,
            "debug":       false,
        },
    })
    if err != nil {
        panic(err)
    }
    defer loader.Close()

    var cfg AppConfig
    if err := loader.Load(&cfg); err != nil {
        panic(err)
    }

    // 注册热更新回调
    loader.OnChange(func(apply func(target any) error) {
        var newCfg AppConfig
        if err := apply(&newCfg); err != nil {
            // 新配置解析失败，记录日志，继续使用旧配置
            return
        }
        cfg = newCfg
    })

    // 业务代码使用 cfg，不直接调用任何 viper API
}
```

## 设计亮点

1. **接口隔离**: 业务代码只依赖接口，实现层可替换
2. **严格模式**: Load 和热更新均使用 UnmarshalExact，未知字段报错，防止配置拼写错误
3. **并发安全**: Load 和热更新共享互斥锁，watcher 延迟到首次 Load 后启动
4. **错误恢复**: 单个回调 panic 不影响其他回调执行
5. **幂等关闭**: Close() 使用 sync.Once 保护，可安全多次调用
6. **K8s 兼容**: 正确处理 Kubernetes Secret 卷更新场景
7. **测试完备**: 11 个测试用例覆盖主要使用场景
