#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ -e dist ]]; then
  echo "dist 已存在，请保留既有产物并在新的干净目录构建" >&2
  exit 1
fi
commit=$(git rev-parse --verify HEAD)
if [[ -n "$(git status --porcelain)" ]]; then
  echo "需要干净的候选提交，避免构建内容与记录不符" >&2
  exit 1
fi
python3 -B scripts/check_notices.py
goreleaser check
if [[ "${1:-}" == --tag ]]; then
  git describe --exact-match --tags HEAD
  goreleaser release --skip=publish,announce
else
  goreleaser release --snapshot --skip=publish
fi
{
  echo "commit $commit"
  go version
  goreleaser --version | grep GitVersion
} > dist/build-info.txt
python3 scripts/verify-candidate.py
