#!/usr/bin/env bash
# Says whether the pg-proxy library walpin is built on has moved on, by asking
# the upstream repository (read-only, no login). Reports a newer
# release tag, and commits after the pinned one that no tag covers. Exit 0 either
# way: a newer library is a notice, not a failure.
#   dev/check-pgproxy.sh                 # asks github.com/DataDog/pg-proxy
#   PGPROXY_REMOTE=<url or mirror> dev/check-pgproxy.sh
set -euo pipefail
cd "$(dirname "$0")/.."
remote=${PGPROXY_REMOTE:-https://github.com/DataDog/pg-proxy.git}
pinned=$(sed -n 's#^[[:space:]]*github.com/DataDog/pg-proxy \(v[^ ]*\).*#\1#p' go.mod | head -1)
[ -n "$pinned" ] || { echo "pg-proxy is not in go.mod" >&2; exit 2; }
refs=$(timeout 30 git ls-remote "$remote" HEAD 'refs/tags/v*' 2>&1) || { echo "cannot reach $remote: $refs" >&2; exit 2; }
head=$(awk '$2=="HEAD"{print substr($1,1,12)}' <<<"$refs")
latest=$(awk '$2 ~ /^refs\/tags\/v[0-9]+\.[0-9]+\.[0-9]+$/ {sub("refs/tags/","",$2); print $2}' <<<"$refs" | sort -V | tail -1)
# The commit of the pinned version. A pseudo-version ends in its first 12
# characters; a tag is looked up, and an annotated one peeled (the ^{} line).
if [[ "$pinned" =~ -([0-9a-f]{12})$ ]]; then
  commit=${BASH_REMATCH[1]}
else
  commit=$(awk -v r="refs/tags/$pinned" '$2==r{c=$1} $2==r"^{}"{p=$1} END{print substr(p?p:c,1,12)}' <<<"$refs")
fi
echo "pg-proxy: pinned $pinned (${commit:-commit unknown}); $remote has ${latest:-no release tag}, HEAD $head"
steps="diff pkg/session and pkg/link against the pinned one, rerun the proxy suite, test/drivers/run.sh and the
chaos suite, refresh docs/patches, NOTICE and docs/proxy.md (see 'Updating the library')."
if [ -n "$latest" ] && [ "$latest" != "$pinned" ] && [ "$(printf '%s\n' "$pinned" "$latest" | sort -V | tail -1)" = "$latest" ]; then
  echo "NEWER RELEASE AVAILABLE. To upgrade: go get github.com/DataDog/pg-proxy@$latest,"
  echo "$steps"
elif [ "$commit" != "$head" ]; then
  echo "UNTAGGED UPSTREAM COMMITS: HEAD is not the pinned commit. No release to move to; to see what changed:"
  echo "  git log --stat ${commit:-$pinned}..HEAD -- pkg/session pkg/link    # in a clone of $remote"
else
  echo "up to date"
fi
