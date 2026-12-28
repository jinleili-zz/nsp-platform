# 查询 nsp-platform 版本和 Git 提交

业务服务升级到包含 `github.com/jinleili-zz/nsp-platform/version` 的平台版本后，可以在命令行和启动日志中共用这两个函数。

```go
import "github.com/jinleili-zz/nsp-platform/version"
```

- `version.Current() string` 读取当前二进制中的平台模块版本，保留完整伪版本，优先采用实际替换模块。
- `version.Commit() string` 返回平台 Git 提交号。完整提交号的构建方法见下文。

包只依赖标准库，首次调用时读取一次构建信息。它不会自行注册参数、打印日志或调用 Git。业务服务在 `flag.Parse()` 后、加载配置和建立连接前处理版本参数。可运行 [server 示例](../../examples/server/main.go) 查看效果。

```bash
go run ./examples/server --version
```

在业务服务已有的启动日志里加上两个字段即可。

```go
logger.Info("server starting",
    "nsp_platform_version", version.Current(),
    "nsp_platform_commit", version.Commit())
```

## 构建时写入完整提交号

在业务模块根目录执行。示例假设平台 Git 仓库位于 `../nsp-platform`，业务入口为 `./cmd/fw-worker`。将入口替换为自己的服务包路径即可。

```sh
set -eu
platform_repo=../nsp-platform
flags=$(sh "$platform_repo/version/ldflags.sh" "$platform_repo")
go build -ldflags "-s -w $flags" -o fw-worker ./cmd/fw-worker
```

[ldflags.sh](../../version/ldflags.sh) 用 `go list -m` 查询业务模块实际选中的平台来源。生成参数和构建时应保持工作区及模块配置一致。

- **正式标签**需要可信的平台 Git 仓库，且包含所选标签。脚本取标签指向的提交，支持附注标签。仓库当前分支可以领先于该标签。
- **伪版本**需要仓库包含对应的提交对象。脚本用短哈希解析出完整提交号。
- **本地 replace、go.work 和平台自身**直接使用选中的本地模块目录，读取其 Git HEAD，工作区有改动时追加 `-dirty`。该目录必须是 Git 工作树根目录。
- **版本化 replace**需要传入实际替换模块的可信仓库。脚本查询替换后的版本。

脚本在找不到仓库、标签或提交时退出并报告错误。请保留上面的独立赋值和 `set -e`，防止构建忽略解析失败。脚本依赖 Go、Git、sh、awk 和支持 `-E` 的 sed。建议在 CI 获取平台源码和标签后执行。普通 Go 模块缓存不含 Git 历史。

如果 Docker 构建上下文中没有平台仓库，可在 CI 中生成 `flags`，以 `--build-arg PLATFORM_LDFLAGS="$flags"` 传入构建阶段。构建阶段须使用与 CI 相同的依赖版本。

```dockerfile
ARG PLATFORM_LDFLAGS
RUN test -n "$PLATFORM_LDFLAGS" && \
    go build -ldflags "-s -w $PLATFORM_LDFLAGS" -o /app/fw-worker ./cmd/fw-worker
```

已有发布系统若能提供当前平台版本对应的可信提交号，也可以直接传入以下链接参数。此值优先级最高，不能使用业务仓库的提交号。

```sh
go build -ldflags "-X github.com/jinleili-zz/nsp-platform/version.gitCommit=${PLATFORM_COMMIT:?}" ./cmd/fw-worker
```

## 未注入时的行为

| 构建来源 | Current() | Commit() |
|---|---|---|
| 正式标签 | 标签版本号 | `unknown` |
| Go Git 伪版本 | 完整伪版本 | 末尾 12 位 Git 短哈希 |
| 本地路径替换 | `local (devel)` | `unknown` |
| 工作区依赖 | `devel` | `unknown` |
| 版本化替换 | `模块路径@版本 (replaced)` | 按替换后的版本解析 |
| 平台自身作为主模块 | Go 记录的主模块版本或 `devel` | 优先使用主模块 Git 信息，缺失时尝试解析伪版本 |
| 无构建信息 | `unknown` | `unknown` |
| 构建信息中无平台模块 | `not linked` | `unknown` |

当平台作为依赖时，主程序的 `vcs.revision` 属于业务仓库。模块的 `h1:` 校验值也不能用作 Git 提交号。注入的值用于排查版本，可信度取决于构建环境和所用标签。

对于尚未接入此包的旧产物，可在安装 Go 的机器上执行 `go version -m ./fw-worker`，检查平台依赖及紧随其后的 `=>` 替换信息。旧二进制无法通过升级平台仓库自动增加查询命令。
