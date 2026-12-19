#!/usr/bin/env bash
# Usage: dev/release/notes.sh X.Y.Z   Prints release notes: the early-software notice, then that version's CHANGELOG section.
set -euo pipefail
cd "$(dirname "$0")/../.."
v=${1:?usage: notes.sh X.Y.Z}
repo=${GITHUB_REPOSITORY:-apjapj/walpin}   # the notes are shown on GitHub, so links must be absolute
cat <<NOTICE
**Early software. Not yet for production use.** See the [limits](https://github.com/$repo/blob/v$v/docs/limits.md) and the [production-readiness list](https://github.com/$repo/blob/v$v/docs/production-readiness.md).
Check the downloads against \`SHA256SUMS\`.

NOTICE
awk -v v="$v" '$0 ~ "^## " v "( |$)" {p=1; next} /^## / {p=0} p' CHANGELOG.md
