#!/usr/bin/env bash
# Says whether the pg-proxy library walpin is built on has moved on, by asking
# the upstream repository (read-only, no login). Exit 0 either way: a
# newer library is a notice, not a failure.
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
echo "pg-proxy: pinned $pinned; $remote has ${latest:-no release tag}, HEAD $head"
# A pseudo-version ends in the first 12 characters of its commit.
if [ "$pinned" = "${latest:-}" ] || [[ "$pinned" == *"-$head" ]]; then
  echo "up to date"
else
  echo "NEWER LIBRARY AVAILABLE. To upgrade: go get github.com/DataDog/pg-proxy@${latest:-<commit>}, diff pkg/session and"
  echo "pkg/link against the old one, rerun the proxy suite, test/drivers/run.sh and the chaos suite, refresh"
  echo "docs/patches, NOTICE and docs/proxy.md (see 'Updating the library')."
fi
