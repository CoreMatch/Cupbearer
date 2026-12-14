#!/usr/bin/env bash
# T5：Cascade 重发布（grail 首次 publish 后回读用发布令牌撞 401，第二遍走 skip 分支提交交付）
set -u
for i in 1 2; do
  echo "===== attempt $i ====="
  /tmp/phaseT5/t5-publish.sh /tmp/phaseT5/rw/Cascade cascade > /tmp/phaseT5/attempt-$i.log 2>&1
  RC=$?
  echo "RC=$RC"
  grep -E "delivery ci-|status |skipped:|error|already published|tokens:|worktree:" /tmp/phaseT5/attempt-$i.log | head -12
  if grep -q "delivery ci-.*submitted" /tmp/phaseT5/attempt-$i.log; then
    cp /tmp/phaseT5/attempt-$i.log /tmp/phaseT5/publish-cascade.log
    exit 0
  fi
done
cp /tmp/phaseT5/attempt-2.log /tmp/phaseT5/publish-cascade.log
echo "FAILED: no delivery submitted"
tail -20 /tmp/phaseT5/attempt-2.log
exit 1
