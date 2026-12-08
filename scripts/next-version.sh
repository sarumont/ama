#!/usr/bin/env bash
# Prints the next release version (X.Y.Z, no "v") for HEAD, computed from the
# Conventional Commits since the last vX.Y.Z tag reachable from HEAD (#73):
#   feat                      → minor
#   fix and every other type  → patch
#   `type!:` / BREAKING CHANGE → major (minor while still 0.x)
# With no prior tag it prints the seed version, 0.1.0. When HEAD is already
# the last tag (e.g. a re-run), it prints that tag's version unchanged.
set -euo pipefail

seed=0.1.0

last=$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*' HEAD 2>/dev/null) || {
	echo "$seed"
	exit 0
}

IFS=. read -r major minor patch <<<"${last#v}"

bump=none
while IFS= read -r -d '' msg; do
	subject=${msg%%$'\n'*}
	if [[ $subject =~ ^[a-zA-Z]+(\([^\)]*\))?!: ]] || grep -qE '^BREAKING[ -]CHANGE:' <<<"$msg"; then
		bump=major
		break
	elif [[ $subject =~ ^feat(\([^\)]*\))?: ]]; then
		bump=minor
	elif [[ $bump == none ]]; then
		bump='patch'
	fi
done < <(git log -z --format=%B "$last..HEAD")

case "$bump" in
major)
	if ((major == 0)); then
		minor=$((minor + 1)) patch=0
	else
		major=$((major + 1)) minor=0 patch=0
	fi
	;;
minor) minor=$((minor + 1)) patch=0 ;;
patch) patch=$((patch + 1)) ;;
esac

echo "$major.$minor.$patch"
