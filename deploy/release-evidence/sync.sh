#!/bin/sh
set -eu

state=/var/lib/corematch-release-evidence
repo="$state/repo"
script_dir=$(dirname "$0")

# The first import seeds main. Subsequent pushes use normal fast-forward
# semantics. A failed push leaves the local evidence commits ready to retry.
python3 "$script_dir/collect.py" \
    /www/wwwroot/grail-origin/data \
    /www/wwwroot/hasd/data/deploy/deliveries/records \
    "$state/root-public-key.txt" "$repo" \
    --runs /www/wwwroot/hasd/data/deploy/runs

git -C "$repo" add -- grail cupbearer
if ! git -C "$repo" diff --cached --quiet; then
    git -C "$repo" commit -m "Archive Grail releases and Cupbearer deployment evidence"
fi
git -C "$repo" fetch origin main
if ! git -C "$repo" rebase origin/main; then
    git -C "$repo" rebase --abort
    exit 1
fi
git -C "$repo" push origin HEAD:refs/heads/main
