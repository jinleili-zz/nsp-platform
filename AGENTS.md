# AGENTS.md

给 AI 编码 agent（Claude Code / Cursor 等）的仓库协作指引。**只记录 agent 无法从代码本身读出来的约束、约定与工作流**；具体的 API 清单、实现细节、Header 规范等请查对应模块文档（见下），不要在此维护快照。

> 一句话工作流：先按「模块清单」定位 → 用对应 `nsp-use-<module>` skill 或 `docs/modules/<module>.md` 查用法 → 改完按「文档维护要求」同步 → 任何冲突**以当前代码为准**。

---

## 仓库定位

- **是什么**：nsp-platform 是面向 Go 微服务的公共基础能力 SDK 集合。所有模块均为**根包**，无 `pkg/` 中间层。
- **Go 模块**：`github.com/jinleili-zz/nsp-platform`（见 `go.mod`）
- **Go 版本**：1.25.6（以 `go.mod` 的 go directive 为准）
- **历史路径已废弃**：旧文档里出现的 `github.com/paic/nsp-common/pkg/...`、`nsp-common/pkg/...` 已**全部不再代表当前结构**。当前导入路径统一为 `github.com/jinleili-zz/nsp-platform/<module>`。发现旧路径请视为错误并修正。

---

## 模块清单与包路径

| 模块 | 包路径 | 职责 | 详细文档 | 专属 skill |
|---|---|---|---|---|
| `auth` | `…/nsp-platform/auth` | AK/SK 的 HMAC-SHA256 签名认证、防重放、Gin 中间件 | `docs/modules/auth.md` | `nsp-use-auth` |
| `trace` | `…/nsp-platform/trace` | 轻量级分布式链路追踪（B3 Multi Header，不依赖 OTel） | `docs/modules/trace.md` | `nsp-use-trace` |
| `saga` | `…/nsp-platform/saga` | 嵌入式 SAGA 分布式事务 SDK，依赖 PostgreSQL | `docs/modules/saga.md`、`saga/README.md` | `nsp-use-saga` |
| `logger` | `…/nsp-platform/logger` | 结构化日志（zap）、访问/平台/业务三分类、trace 关联 | `docs/modules/logger.md` | `nsp-use-logger` |
| `taskqueue` | `…/nsp-platform/taskqueue`（Asynq 适配在 `taskqueue/asynqbroker`） | 异步任务投递/消费、重试、优先级、Reply、Inspector | `docs/modules/taskqueue.md` | `nsp-use-taskqueue` |
| `config` | `…/nsp-platform/config` | YAML/JSON 配置加载、环境变量覆盖、热更新（viper） | `docs/modules/config.md`、`config/README.md` | `nsp-use-config` |
| `lock` | `…/nsp-platform/lock` | 分布式锁（Redis + Watchdog 自动续期） | `docs/modules/lock.md` | `nsp-use-lock` |

**遇到模块相关问题，优先读对应 skill**（`.claude/skills/nsp-use-<module>/`），里面有 API、用法、陷阱。线上/开发期故障先查 `.claude/skills/nsp-diagnose/`（症状→根因→修复）；不确定用哪个模块先查 `nsp-platform`。

---

## 构建与测试

```bash
go build ./...          # 全量构建
go test ./...           # 全量测试（saga 子包需要 PostgreSQL，见下）
go test ./auth          # 单模块测试
```

- `auth` / `trace` / `logger` / `config` / `lock` / `taskqueue`：单元测试，无外部依赖即可跑。
- `saga`：依赖**真实 PostgreSQL**，必须设置 `TEST_DSN`。
- **测试红线**：凡是测试或示例依赖 PostgreSQL、Redis 等外部服务，相关用户名、密码、主机、端口、DSN、URL **一律从环境变量读取，不得在测试代码、脚本、命令示例中写死**。PostgreSQL 用 `TEST_DSN` / `SAGA_OBSERVER_DSN`，Redis 用 `REDIS_ADDR` 之类。
- 建表脚本：`saga/migrations/saga.sql`（全部使用 `IF NOT EXISTS` / `ADD COLUMN IF NOT EXISTS`，可重复执行）。
- 若运行环境对默认 Go build cache 目录有写限制，显式指定：`GOCACHE=/tmp/go-build go test ./...`

```bash
TEST_DSN="$TEST_DSN" go test ./saga
```

---

## Git 与 PR 规范

所有合入 GitHub 的变更必须走 Pull Request，**禁止直接推送 `main`**。

1. 从 `main` 切出新分支，命名 `<type>/<short-description>`，如 `feat/add-auth`、`fix/broker-crash`
2. 在新分支上完成开发并提交
3. `git push -u origin <branch-name>`
4. `gh pr create`（目标分支 `main`）
5. 不得 `git push origin main`

---

## Gin 中间件接入顺序

以 `examples/server/main.go` 当前代码为唯一事实来源。当前顺序：

1. `middleware.GinRecovery()`
2. `trace.TraceMiddleware(instanceId)`
3. `middleware.GinLogger()`
4. `auth.AKSKAuthMiddleware(...)`

> 这是接入约定示例，不是硬编码清单。调整文档里的接入示例时，请对照 `examples/server/main.go` 当前导入路径与顺序。

---

## 观测工具

- **`cmd/sagactl`（仓库顶层，不在 `saga/` 包内）**：SAGA 只读终端观测工具。子命令：`list` / `failed` / `show` / `watch`（ANSI 清屏自动刷新，非完整 TUI）。连接串通过 `--dsn` 或环境变量 `SAGA_OBSERVER_DSN`。
- `saga/observer`（`Reader`）与 `cmd/sagactl` 都是**只读**的：只查询，不获取执行锁，不写任何 `saga_*` 表。

---

## 示例

`examples/` 下按模块组织了若干接入示例（`saga-demo`、`server`、`testclient`、`lock-demo`、`logger-example`、`config-example`、`taskqueue-reply-demo` 等，**以实际目录为准**）。其中：

- `examples/saga-demo/main.go` 演示 `Engine.Submit` + `Query` 轮询，以及 `SubmitAndWait` 阻塞等待两种接入方式。
- 改示例文档时以当前代码为准，不要照搬旧路径。

---

## 文档维护要求

修改以下内容时，**必须同步更新对应文档**，不得只改代码不改说明：

- 导出类型、函数、方法签名 → `docs/modules/<module>.md` + 模块 `README.md`
- 包路径、import 路径 → 全部模块文档与示例
- Header 规范、状态流转、错误语义（如 saga 哨兵错误须用 `errors.Is` 判断）→ `docs/modules/<module>.md`
- 数据库表结构与迁移 → `saga/migrations/saga.sql` + `saga/README.md`
- 示例代码导入路径与中间件顺序 → `examples/`

需要保持同步的文档清单：

- `docs/modules/{auth,trace,saga,logger,taskqueue,config,lock}.md`
- `docs/{auth,trace,saga,logger,taskqueue,config,lock}.md`、`docs/overview.md`
- `saga/README.md`、`config/README.md`
- `AGENTS.md`（本文件：模块清单、构建测试命令、PR 规范等结构性内容）

---

## 兜底原则

**当代码与文档冲突时，一律以当前代码实现为准，并立即修正文档。** 这条优先级高于本文档及所有 `docs/` 内容的任何具体描述。
