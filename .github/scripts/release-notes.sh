#!/usr/bin/env bash
# Prints the section of a version in CHANGELOG.md, read from standard input, as the notes of
# its GitHub release. Relative links point to the tag. Fails when there is no such section or
# it is empty.
#
# Usage: .github/scripts/release-notes.sh vX.Y.Z < CHANGELOG.md
set -euo pipefail

version=${1:?usage: $0 vX.Y.Z < CHANGELOG.md}
notes=$(awk -v version="$version" '/^## /{p = $2 == version; next} p' |
	# Code is skipped: Section[web.Config](cfg) is Go, not a link.
	version="$version" perl -0777 -pe 's{(`+).*?\1(*SKIP)(*FAIL)|\]\((?![a-z]+:|#)}{](https://github.com/go-origo/origo/blob/$ENV{version}/}gs')
if [[ ! $notes =~ [^[:space:]] ]]; then
	echo "CHANGELOG.md has no notes for $version: rename its Unreleased section to \"## $version - YYYY-MM-DD\"" >&2
	exit 1
fi
printf '%s\n' "$notes"
