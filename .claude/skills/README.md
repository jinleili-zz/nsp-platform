# nsp-platform Agent Skills

把 nsp-platform 的使用知识封装成 **Agent Skill**，让业务方在 AI 辅助开发（如 Claude Code）时，AI 能自动按平台规范正确选用、接入、排障——而不是凭训练数据瞎写。

## 这套 skill 包含什么

| Skill | 作用 |
|-------|------|
| `nsp-platform` | **总入口/选型**：7 模块速查、lock/saga/taskqueue 选型决策、新服务标准中间件链、跨模块组合 |
| `nsp-use-logger` | 结构化日志、三分类、访问日志、trace_id 关联 |
| `nsp-use-trace` | trace_id/span_id 透传、TraceMiddleware、TracedClient |
| `nsp-use-auth` | AK/SK 签名认证、防重放、生产 Redis NonceStore |
| `nsp-use-config` | 配置加载、热更新、环境变量覆盖 |
| `nsp-use-lock` | 分布式锁、Watchdog 自动续期 |
| `nsp-use-saga` | SAGA 分布式事务、补偿、异步步轮询 |
| `nsp-use-taskqueue` | 异步任务、Reply 模型、trace 透传到 worker |
| `nsp-diagnose` | 故障诊断（症状 → 根因 → 修复） |

**触发方式**：每个 skill 的 `description` 写明了触发场景。AI 在业务方说「我要做个分布式事务」「trace_id 丢了」「搭个新服务」时自动命中对应 skill，无需手动喂文档。

## 业务方如何集成（分发）

nsp-platform 是被 `import` 的 Go 库，平台仓库的 `.claude/skills/` 不会随 `go get` 自动进入业务仓库。集成方式（按团队习惯任选其一）：

1. **复制目录**（最简单）：把需要的 `nsp-*/` 子目录复制到业务仓库的 `.claude/skills/` 下。
   ```bash
   # 在业务仓库根目录
   cp -R <nsp-platform 仓库>/.claude/skills/nsp-platform .claude/skills/
   cp -R <nsp-platform 仓库>/.claude/skills/nsp-use-* .claude/skills/
   cp -R <nsp-platform 仓库>/.claude/skills/nsp-diagnose .claude/skills/
   ```
2. **git subtree / submodule**：把 `.claude/skills/` 作为子目录引入，便于跟随平台升级。
3. **平台仓库自用**：在 nsp-platform 仓库内开发（写 example、写测试、改模块）时，本仓库的 Claude Code 已可直接使用这些 skill。

> 升级提示：skill 内容以**当前代码的导出 API** 为准。平台发版后，业务方应同步更新本地 skill 副本。

## 维护约定（重要）

- **以代码为准**：skill 中的 import 路径（根包 `github.com/jinleili-zz/nsp-platform/<module>`，**非** `pkg/`）与导出符号均核对过源码。
- **`docs/prompts/` 已过时**：仓库内 `docs/prompts/PROMPT_*.md` 残留旧的 `pkg/` 路径与旧 API 名（如 `KeyXxx`/`Mutex`/`Factory`），**不要**作为 skill 内容来源；以本目录 skill + `docs/modules/<module>.md` + 源码为准。
- **权威文档**：`docs/overview.md`（总览/中间件链/FAQ）、`docs/modules/<module>.md`（各模块完整 API）。skill 是「触发 + 关键 API + 标准接法 + 常见坑」的精炼版，深入细节请指向这些文档与 `examples/`。
- **改动模块 API 时**：同步更新对应 `nsp-use-<module>/SKILL.md` 与 `nsp-diagnose/SKILL.md`。
