#!/usr/bin/env bash
# Tags a release of every fw module at HEAD, all with one version, and
# prints the command that pushes the tags. It doesn't push.
#
#   scripts/release.sh v0.6.0
set -euo pipefail

version="${1:-}"
if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
	echo "usage: $0 vX.Y.Z" >&2
	exit 2
fi
cd "$(git rev-parse --show-toplevel)"
if [[ -n "$(git status --porcelain)" ]]; then
	echo "the working tree has uncommitted changes" >&2
	exit 1
fi

tags=("$version")
for module in adapters/chi adapters/gin transport/grpc cmd/fw; do
	tags+=("$module/$version")
done
for tag in "${tags[@]}"; do
	if git rev-parse --quiet --verify "refs/tags/$tag" >/dev/null; then
		echo "tag $tag already exists" >&2
		exit 1
	fi
done
for tag in "${tags[@]}"; do
	git tag --annotate --message "$tag" "$tag"
	echo "tagged $tag"
done

echo
echo "Push the tags together:"
echo "  git push --atomic origin ${tags[*]}"
