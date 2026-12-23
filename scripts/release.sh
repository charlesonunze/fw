#!/usr/bin/env bash
# Tags a release of every fw module at HEAD, all with one version, and
# prints the commands that push the tags. It doesn't push.
#
# Before a release, name its section of CHANGELOG.md after the version, and
# make the adapters and the gRPC transport require that version of fw.
#
#   scripts/release.sh v1.0.0
#   scripts/release.sh v1.0.0-rc.1
set -euo pipefail

version="${1:-}"
if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$ ]]; then
	echo "usage: $0 vX.Y.Z or vX.Y.Z-rc.N" >&2
	exit 2
fi
cd "$(git rev-parse --show-toplevel)"
if [[ -n "$(git status --porcelain)" ]]; then
	echo "the working tree has uncommitted changes" >&2
	exit 1
fi
scripts/release-notes.sh "$version" >/dev/null

export GOWORK=off # with a go.work file, go list -m names every module
fw=$(go list -m)
for module in adapters/chi adapters/gin transport/grpc; do
	required=$(cd "$module" && go list -m -f '{{ .Version }}' "$fw")
	if [[ "$required" != "$version" ]]; then
		echo "$module requires fw $required, not $version" >&2
		exit 1
	fi
done

module_tags=()
for module in adapters/chi adapters/gin transport/grpc cmd/fw; do
	module_tags+=("$module/$version")
done
for tag in "${module_tags[@]}" "$version"; do
	if git rev-parse --quiet --verify "refs/tags/$tag" >/dev/null; then
		echo "tag $tag already exists" >&2
		exit 1
	fi
done
for tag in "${module_tags[@]}" "$version"; do
	git tag --annotate --message "$tag" "$tag"
	echo "tagged $tag"
done

echo
echo "Push the modules' tags first. The last push starts the release workflow,"
echo "which GitHub doesn't start for a push of more than three tags."
echo "  git push --atomic origin ${module_tags[*]}"
echo "  git push origin $version"
