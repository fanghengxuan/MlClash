#!/bin/sh
# 新发布只能创建尚不存在的版本 tag；无法确认 404 时也失败。

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
version=${1:-}
repo=${GITHUB_REPOSITORY:-}
[ -n "$version" ] || { echo "缺少发布版本" >&2; exit 2; }
[ -n "$repo" ] || { echo "缺少 GITHUB_REPOSITORY" >&2; exit 2; }
expected=$(cat "$ROOT/plugin/version")
[ "$version" = "$expected" ] || {
	echo "发布版本 $version 与 plugin/version=$expected 不一致" >&2
	exit 1
}
tag="v$version"
set +e
output=$(gh api "repos/$repo/git/ref/tags/$tag" 2>&1)
rc=$?
set -e
if [ "$rc" -eq 0 ]; then
	echo "拒绝覆盖已存在的 tag：$tag" >&2
	exit 1
fi
if ! printf '%s\n' "$output" | grep -Fq "HTTP 404"; then
	echo "无法确认 tag $tag 不存在，拒绝发布：$output" >&2
	exit 1
fi
echo "发布 tag $tag 不存在，可以继续"
