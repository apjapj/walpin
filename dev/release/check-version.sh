#!/usr/bin/env bash
# Usage: dev/release/check-version.sh vX.Y.Z[-suffix]
# A release tag must equal v + the VERSION file, and CHANGELOG.md must have that version's section.
set -euo pipefail
cd "$(dirname "$0")/../.."
tag=${1:?usage: check-version.sh vX.Y.Z}
want="v$(tr -d '[:space:]' < VERSION)"
[ "$tag" = "$want" ] || { echo "tag $tag does not match VERSION ($want)" >&2; exit 1; }
grep -qE "^## ${want#v}( |$)" CHANGELOG.md || { echo "CHANGELOG.md has no section for ${want#v}" >&2; exit 1; }
echo "ok: $tag"
