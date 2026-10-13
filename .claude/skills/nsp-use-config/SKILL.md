---
name: nsp-use-config
description: 使用 nsp-platform 的 config 模块（github.com/jinleili-zz/nsp-platform/config）。当需要加载 YAML/JSON 配置、环境变量覆盖默认值、配置热更新（文件 watch + 回调）、严格校验时使用。覆盖 New/Option、Loader.Load/OnChange/Close、EnvPrefix、热更新回调 panic 隔离。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 config 模块

基于 viper 的统一配置加载：文件 + 默认值 + 环境变量覆盖 + 热更新回调。import：`github.com/jinleili-zz/nsp-platform/config`。

## 何时用 / 不用

- **用**：单服务本地配置（YAML/JSON）；需要环境变量覆盖；需要热更新回调。
- **不用**：需要配置中心（Apollo/Nacos/Consul KV）集中下发与多实例实时同步。

## 核心 API（以代码为准）

**入口**：`New(opt Option) (Loader, error)`

**Loader 接口**
```go
type Loader interface {
    Load(target any) error                              // 每次重新读盘并 unmarshal 到 target(必须是指针)
    OnChange(fn func(apply func(any) error))            // 注册热更新回调
    Close()                                             // 释放 watcher，必须 defer
}
```

**Option 字段**
```go
type Option struct {
    ConfigFile   string         // 完整路径，如 "./config/config.yaml"；与下面 Name/Paths 二选一，优先级更高
    ConfigName   string         // 文件名(无扩展名)，如 "config"；须配合 Paths
    ConfigPaths  []string       // 搜索目录，按序首个命中
    ConfigType   string         // "yaml" / "json" ...
    Defaults     map[string]any // 内置默认值
    Watch        bool           // 是否开启热更新
    EnvPrefix    string         // 环境变量前缀，如 "NSP" → NSP_SERVER_PORT 覆盖 server.port
}
```

## 标准接法

```go
loader, err := config.New(config.Option{
    ConfigFile: "./config/config.yaml",
    EnvPrefix:  "NSP",
    Watch:      true,
})
if err != nil { panic(err) }
defer loader.Close()

var cfg AppConfig
if err := loader.Load(&cfg); err != nil { panic(err) }   // 热更新在首次 Load 成功后才启动

loader.OnChange(func(apply func(any) error) {            // 文件变更 → 重新解析
    var fresh AppConfig
    if err := apply(&fresh); err != nil {
        logger.Platform().Error("config reload failed", logger.FieldError, err)
        return
    }
    // 用 fresh 更新运行时组件（热替换连接池、阈值等）
})
```

## 常见坑

- **热更新不生效**：① `Option.Watch` 未设 `true`；② 没先成功调过一次 `Load`（watcher 在首次 Load 成功后启动）；③ 文件系统不支持 `fsnotify`（某些 NFS 挂载不支持 inotify）；④ 改完没等 50ms 去抖窗口。
- **环境变量不生效**：前缀+下划线+大写格式不对，如 `server.port` 应写 `NSP_SERVER_PORT`（`EnvPrefix=NSP`）。
- **未知字段报错**：开启了严格模式（`UnmarshalExact`）——核对结构体 `mapstructure` tag 与配置字段名。
- **回调 panic 拖垮进程**：平台已对热更新回调做 panic 隔离（仅记录不退出），但自定义回调内仍建议 `defer/recover`。
- **goroutine 泄漏**：漏了 `defer loader.Close()`。

## 深入

权威文档 `docs/modules/config.md`、`config/README.md`；可运行示例 `examples/config-example/`。选型见 `nsp-platform` skill；排障见 `nsp-diagnose`。
