#!/usr/bin/env bash
# T4 任务二：发布 Cupbearer c822413 修复版（grail ci --publish，干净 worktree，channel=ci）
# 使用 /tmp/phaseF1/out/grail（干净 Grail 检出 93716e9 构建，含 envelope verify 修复）
set -u
# 脱敏（第六段方案a）：口令不落盘，运行前 export SSHPASS=<root@www.lan 口令>（值见工作区 AGENTS.md 生产环境节）
SSH="sshpass -e ssh -o StrictHostKeyChecking=no root@www.lan"
export GRAIL_ROOT_PUBLIC_KEY='Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0='
read -r GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN <<<"$($SSH 'python3 -c "import json;c=json.load(open(\"/www/wwwroot/grail-origin/credentials.json\"));print(c[\"publish_tokens\"][0][\"token\"],c[\"read_tokens\"][0][\"token\"])"')"
export GRAIL_PUBLISH_TOKEN GRAIL_READ_TOKEN
echo "tokens: pub=${#GRAIL_PUBLISH_TOKEN} read=${#GRAIL_READ_TOKEN}"
cd /tmp/phaseT4/clean-Cupbearer || exit 2
echo "worktree: $(git rev-parse HEAD) dirty=$(git status --porcelain | wc -l)"
/tmp/phaseF1/out/grail ci \
  --config delivery.yaml --environment production --project ha-cupbearer --publish \
  > /tmp/phaseT4/publish.log 2>&1
echo "RC=$?"
tail -25 /tmp/phaseT4/publish.log
echo "--- artifact in worktree:"
sha256sum /tmp/phaseT4/clean-Cupbearer/build/hasd 2>/dev/null
