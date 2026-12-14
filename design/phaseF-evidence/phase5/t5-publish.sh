#!/usr/bin/env bash
# T5 重发布脚本（本机执行）：在干净 worktree 里跑 grail ci --publish
# 用法: t5-publish.sh <worktree_dir> <project>
# 令牌只从节点侧 grail-origin 凭据文件读取，只打印长度，不落盘明文。
set -u
DIR="$1"; PROJECT="$2"
SSH="sshpass -p <REDACTED> ssh -o StrictHostKeyChecking=no root@www.lan"
export GRAIL_ROOT_PUBLIC_KEY='Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0='
read -r GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN <<<"$($SSH 'python3 -c "import json;c=json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"));print(c[\"publish_tokens\"][0][\"token\"],c[\"read_tokens\"][0][\"token\"])"')"
export GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN
echo "tokens: pub=${#GRAIL_PUBLISH_TOKEN} read=${#GRAIL_READ_TOKEN}"
cd "$DIR" || exit 2
echo "worktree: $(git rev-parse HEAD) dirty=$(git status --porcelain | wc -l)"
LOG=/tmp/phaseT5/publish-${PROJECT}.log
/tmp/phaseF1/out/grail ci --config delivery.yaml --environment production --project "$PROJECT" --publish > "$LOG" 2>&1
echo "RC=$?"
cat "$LOG"
echo "--- artifact sha:"
sha256sum "$DIR/build/$PROJECT" 2>/dev/null
