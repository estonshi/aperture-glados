#!/bin/sh
# 从 aperture-desktop 的类型生成协议 B 契约测试用的 JSON Schema（dev-docs/09-milestones-testing.md §10 第 5 条）；App 改了 events.ts 就重跑。
# usage: gen-schema.sh [aperture-desktop 仓库目录]
set -eu
app=${1:-$HOME/Documents/repo/aperture-desktop}
here=$(cd "$(dirname "$0")" && pwd)
npx -y ts-json-schema-generator@2.9.0 --path "$app/packages/protocol/src/events.ts" --tsconfig "$app/packages/protocol/tsconfig.json" \
  --type AgentEvent --no-top-ref -o "$here/agent-event.schema.json"
echo "generated from aperture-desktop $(git -C "$app" rev-parse --short HEAD)"
