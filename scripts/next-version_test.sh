#!/usr/bin/env bash
# Tests for next-version.sh: each case builds a throwaway repo, commits the
# given messages after an optional tag, and checks the computed version.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/next-version.sh
fails=0

# Keep the developer's git config (signing, tag defaults) out of the fixtures.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

# check NAME WANT TAG [MESSAGE...] — TAG "" means no prior tag.
check() {
	local name=$1 want=$2 tag=$3
	shift 3
	local dir
	dir=$(mktemp -d)
	(
		cd "$dir"
		git init -q
		git config user.email test@example.com
		git config user.name test
		git commit -q --allow-empty -m "chore: initial"
		[[ -z $tag ]] || git tag "$tag"
		for msg in "$@"; do git commit -q --allow-empty -m "$msg"; done
		"$script"
	) >"$dir.out" || true
	local got
	got=$(cat "$dir.out")
	rm -rf "$dir" "$dir.out"
	if [[ $got != "$want" ]]; then
		echo "FAIL $name: got $got, want $want"
		fails=$((fails + 1))
	else
		echo "ok   $name"
	fi
}

check "seed without tag" 0.1.0 ""
check "seed ignores commits" 0.1.0 "" "feat: x"
check "rerun on tagged HEAD" 0.1.0 v0.1.0
check "fix → patch" 0.1.1 v0.1.0 "fix(web): x (#1)"
check "docs → patch" 0.1.1 v0.1.0 "docs: x"
check "non-conventional → patch" 0.1.1 v0.1.0 "Merge stuff"
check "feat → minor" 0.2.0 v0.1.3 "fix: a" "feat(daemon): b" "chore: c"
check "bang pre-1.0 → minor" 0.2.0 v0.1.3 "fix: a" "refactor(api)!: b"
check "BREAKING CHANGE pre-1.0 → minor" 0.2.0 v0.1.3 $'fix: a\n\nBREAKING CHANGE: gone'
check "bang ≥1.0 → major" 2.0.0 v1.4.2 "feat: a" "fix!: b"
check "BREAKING-CHANGE ≥1.0 → major" 2.0.0 v1.4.2 $'chore: a\n\nBREAKING-CHANGE: gone'
check "feat ≥1.0 → minor" 1.5.0 v1.4.2 "feat: a"
check "feature word is not feat" 1.4.3 v1.4.2 "feature: a"

if ((fails > 0)); then
	echo "$fails failure(s)"
	exit 1
fi
