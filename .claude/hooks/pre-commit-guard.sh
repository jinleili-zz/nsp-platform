#!/usr/bin/env bash
# pre-commit-guard.sh
#
# Claude Code PreToolUse hook：在 `git commit` 之前强制通过
#   1) go build     2) go vet     3) 单元测试（跳过 TestIntegration 集成测试）
#   4) 文档-代码一致性检查
#
# 阻止机制：检测到 `git commit` 命令则依次跑检查，任一失败 → exit 2，
# Claude Code 会把 stderr 反馈给模型并阻止该次工具调用。
# 非 `git commit` 的 Bash 命令一律 exit 0 放行，零额外开销。
set -uo pipefail

REPO="${CLAUDE_PROJECT_DIR:-$(pwd)}"
cd "$REPO" || { echo "✗ pre-commit guard: 无法进入项目目录 $REPO" >&2; exit 2; }

# ---------- 解析 hook stdin（JSON）----------
INPUT="$(cat)" || exit 0
if command -v jq >/dev/null 2>&1; then
  tool_name="$(printf '%s' "$INPUT" | jq -r '.tool_name // empty' 2>/dev/null)"
  command_str="$(printf '%s' "$INPUT" | jq -r '.tool_input.command // empty' 2>/dev/null)"
else
  # jq 缺失时降级到 python3（macOS 默认无 jq，但预装 python3）
  tool_name="$(printf '%s' "$INPUT" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("tool_name",""))' 2>/dev/null)"
  command_str="$(printf '%s' "$INPUT" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("tool_input",{}).get("command",""))' 2>/dev/null)"
fi

# 只处理 Bash 工具
[ "$tool_name" = "Bash" ] || exit 0

# 只拦截 `git commit`（排除 commit-tree、git log 等含 commit 字样但非提交的命令）
if ! printf '%s' "$command_str" | grep -Eq '(^|[[:space:]])git[[:space:]]+commit([[:space:]]|$)'; then
  exit 0
fi

echo "────────  pre-commit guard：提交前检查  ────────" >&2

# run <标题> <命令...>：执行并打印进度，失败返回非零
run() {
  local title="$1"; shift
  printf '\n▸ %s\n  $ %s\n' "$title" "$*" >&2
  if "$@" >&2 2>&1; then
    printf '  ✓ 通过\n' >&2
    return 0
  fi
  printf '  ✗ 失败（详见上方输出）\n' >&2
  return 1
}

fail=0
run "go build ./..."                       go build ./...                                          || fail=1
[ "$fail" -eq 0 ] && run "go vet ./..."    go vet ./...                                            || fail=1
# 单元测试只覆盖核心库包：排除 examples/example 演示目录（其测试常硬依赖 Redis/Postgres 等
# 外部服务，如 example/lock_demo2 连不上 Redis 会 panic，不属于平台库单元测试范畴）。
[ "$fail" -eq 0 ] && core_pkgs="$(go list ./... 2>/dev/null | grep -vE '/examples?(/|$)' || true)"
[ "$fail" -eq 0 ] && run "单元测试 go test（核心包；跳过 TestIntegration）" \
        go test -count=1 -skip 'TestIntegration' -timeout 180s $core_pkgs                 || fail=1
[ "$fail" -eq 0 ] && run "文档-代码一致性检查" \
        bash "$REPO/.claude/hooks/check-docs-consistency.sh"                              || fail=1

echo "" >&2
if [ "$fail" -ne 0 ]; then
  cat >&2 <<'MSG'
✗ pre-commit guard 未通过，本次 `git commit` 已被阻止。
  请按上方输出修复后重试。
  · 单元测试失败 → 修代码/测试；
  · 文档一致性失败 → 文档引用了不存在的包路径或导出符号，按提示修正
    （已确认待决项见 check-docs-consistency.sh 顶部 KNOWN_ISSUES）。
MSG
  exit 2
fi
echo "✓ pre-commit guard 全部通过，允许提交。" >&2
exit 0
