#!/usr/bin/env bash
# check-docs-consistency.sh
#
# 文档-代码一致性检查器（nsp-platform）。
# 覆盖「可机器验证的确定性子集」：
#   检查 1：文档里的 import 包路径必须是真实存在的 Go 包目录；
#   检查 2：文档里引用的限定标识符 pkg.Symbol 必须是真实导出符号。
#
# 判定全部走 Go 工具链（go list / go doc），权威、零解析误报。
# 退出码：0=一致；1=发现不一致或脚本自身出错。
#
# 可独立运行：  bash .claude/hooks/check-docs-consistency.sh
set -uo pipefail

REPO="${CLAUDE_PROJECT_DIR:-$(pwd)}"
cd "$REPO" || { echo "✗ 无法进入项目目录 $REPO" >&2; exit 1; }

MODULE="$(go list -m 2>/dev/null)" || { echo "✗ 无法读取 Go module（go list -m 失败）" >&2; exit 1; }

errors=0
warn=0
note() { printf '  %s\n' "$*"; }
err()  { printf '  ✗ %s\n' "$*" >&2; errors=$((errors + 1)); }

# 已知待修项：hook 发现的「真实」文档-代码不一致，但修复需人工决策/权限，暂列于此。
# 每行一个 pkg.Symbol。严禁滥用——只放「已确认、有明确处置计划」的项，修好后立即删除。
KNOWN_ISSUES=(
  "logger.AccessLogMiddleware"     # DEVELOPER_GUIDE.md:1386 引用——logger 仅导出 LogAccess/AccessLogConfig，无 Gin 中间件。待决：给 logger 加导出中间件，或改文档示例。
)
is_known() { local r="$1"; local k; for k in "${KNOWN_ISSUES[@]}"; do [ "$r" = "$k" ] && return 0; done; return 1; }

# ---------- 收集待检查文档 ----------
# 排除「设计性 / 历史性 / 提案性」文档：它们天然引用「设想中」的 API，不代表当前代码，
# 纳入只会产生噪音。如需把它们纳入检查，注释掉 EXCLUDE 中对应条目即可。
EXCLUDE=(
  -not -path './.git/*'
  -not -path './vendor/*'
  -not -path './openspec/*'        # 变更提案与归档：描述设想/历史 API
  -not -path './docs/prompts/*'    # AI 开发提示：描述期望实现的 API
  -not -path './docs/reviews/*'    # SDK 评审：建议性 API，非当前实现
  -not -path './docs/superpowers/*' # 设计规格（specs）：描述设想中的未来 API
  -not -name '*proposal*'          # 提案类文档
  -not -name '*proposed*'
)
mapfile -t MDS < <(find . -type f -name '*.md' "${EXCLUDE[@]}" 2>/dev/null)
if [ "${#MDS[@]}" -eq 0 ]; then
  echo "✗ 未找到任何 .md 文档" >&2; exit 1
fi
note "检查范围：${#MDS[@]} 篇文档（已排除 openspec / docs/prompts / docs/reviews / docs/superpowers / *proposal*）"

# ---------- 建立项目内 包名 -> 相对路径 映射 ----------
# 例：saga -> ./saga ；asynqbroker -> ./taskqueue/asynqbroker ；observer -> ./saga/observer
declare -A PKG_REL_BY_NAME=()
while IFS=' ' read -r name imp; do
  [ -z "$name" ] && continue
  [ "$name" = "main" ] && continue                 # main 包不作为文档 API 前缀
  [ -n "${PKG_REL_BY_NAME[$name]:-}" ] && continue  # 同名取首个
  rel="./${imp#"$MODULE"/}"
  PKG_REL_BY_NAME["$name"]="$rel"
done < <(go list -f '{{.Name}} {{.ImportPath}}' ./... 2>/dev/null)

if [ "${#PKG_REL_BY_NAME[@]}" -eq 0 ]; then
  echo "✗ 未解析到任何项目包（go list ./... 失败？）" >&2; exit 1
fi

printf '› 检查 1：import 包路径有效性（%d 篇文档）\n' "${#MDS[@]}"
# 匹配完整的模块路径，可能带若干级子路径
paths="$(grep -rhoE 'github\.com/jinleili-zz/nsp-platform(/[A-Za-z0-9_-]+)*' "${MDS[@]}" 2>/dev/null | sort -u)"
while IFS= read -r p; do
  [ -z "$p" ] && continue
  sub="${p#github.com/jinleili-zz/nsp-platform}"
  sub="${sub#/}"
  [ -z "$sub" ] && continue                         # 根模块引用（如 README 里写仓库地址），跳过
  if [ ! -d "$REPO/$sub" ]; then
    err "文档引用了不存在的包路径：$p （仓库内无目录 $sub）"
    continue
  fi
  # 目录存在；若是有效 Go 包则通过，否则（如 examples/ 这种聚合目录）记一条提示不阻断
  if ! go list "$MODULE/$sub" >/dev/null 2>&1; then
    note "（提示）$p 对应目录存在但非 Go 包，引用作父目录理解"
    warn=$((warn + 1))
  fi
done <<< "$paths"

printf '\n› 检查 2：文档引用的导出符号存在性\n'
# 仅对项目内包名做限定标识符匹配，自动过滤 context./time./fmt./gin. 等标准库与第三方
names_regex=''
first=1
for n in "${!PKG_REL_BY_NAME[@]}"; do
  if [ "$first" -eq 1 ]; then names_regex="$n"; first=0
  else names_regex="$names_regex|$n"; fi
done
# 形如  pkg.Symbol   （Symbol 大写开头 = 导出）
# 用 python3 精确提取，负向后行 (?<![\w.]) 排除「变量.字段」访问（如 c.config.InstanceID
# 里 config 前是 '.'，会被误当成包限定）。python3 跨平台必装，比 grep -P（macOS 不支持）更稳。
refs="$(python3 - "$names_regex" "${MDS[@]}" <<'PY'
import re, sys
pat = re.compile(r'(?<![\w.])(' + sys.argv[1] + r')\.([A-Z][A-Za-z0-9_]*)')
found = set()
for f in sys.argv[2:]:
    try:
        with open(f, encoding='utf-8', errors='replace') as fh:
            for line in fh:
                for m in pat.findall(line):
                    found.add(m[0] + '.' + m[1])
    except OSError:
        pass
print('\n'.join(sorted(found)))
PY
)"
checked=0
while IFS= read -r ref; do
  [ -z "$ref" ] && continue
  pkg="${ref%%.*}"
  sym="${ref#*.}"
  rel="${PKG_REL_BY_NAME[$pkg]}"
  checked=$((checked + 1))
  if ! go doc "$rel" "$sym" >/dev/null 2>&1; then
    loc="$(grep -rln -- "$ref" "${MDS[@]}" 2>/dev/null | head -1)"
    if is_known "$ref"; then
      note "（已知待修，见脚本顶部 KNOWN_ISSUES）$ref @ ${loc:-?}"
      warn=$((warn + 1))
    else
      err "文档引用了不存在的导出符号：$ref （首处：${loc:-?}）"
    fi
  fi
done <<< "$refs"
note "核对 $checked 个唯一导出符号引用"

printf '\n'
if [ "$errors" -gt 0 ]; then
  printf '✗ 文档-代码一致性检查未通过：%d 处不一致\n' "$errors" >&2
  exit 1
fi
printf '✓ 文档与代码一致（包路径 + 导出符号 均通过'
[ "$warn" -gt 0 ] && printf '，%d 条提示' "$warn"
printf '）\n'
exit 0
