#!/usr/bin/env bash
# Prints a version's section of CHANGELOG.md, without the heading.
#
#   scripts/release-notes.sh v1.0.0
set -euo pipefail

version="${1:?usage: $0 vX.Y.Z}"
cd "$(dirname "$0")/.."
notes=$(awk -v version="$version" '/^## / { found = $2 == version; next } found' CHANGELOG.md)
if [[ -z "$notes" ]]; then
	echo "CHANGELOG.md has no section for $version" >&2
	exit 1
fi
echo "$notes"
