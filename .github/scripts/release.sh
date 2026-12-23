#!/usr/bin/env bash
# Release origo vX.Y.Z and its nested modules, end to end, in the order
# release.yml requires:
#
#   1. tag vX.Y.Z on main (CI there must have passed);
#   2. PR making grpc, hash, cache, session, broker/redis, broker/postgres, database/postgres, database/sqlite, database/migrate and cmd/origo require vX.Y.Z,
#      merged once its checks and the root Release run pass;
#   3. tag <module>/vX.Y.Z for each of them on the merge commit, one push per tag;
#   4. PR making examples require the new versions, merged once its checks
#      and their Release runs pass.
#
# Steps overlap where nothing orders them: the proxy serves a tag as soon as it
# is pushed, so each PR is prepared and checked while the Release runs it
# depends on are still going, and the nested Release runs go side by side.
#
# Every step checks whether it is already done (tag on the remote, go.mod on
# origin/main, PR open or merged), so after a failure, fix the cause and run
# the script again. With --no-merge it stops at each PR instead of merging it.
#
# Usage: .github/scripts/release.sh [--no-merge] vX.Y.Z   (or: just release vX.Y.Z)
set -euo pipefail

merge=true
if [[ ${1:-} == --no-merge ]]; then
	merge=false
	shift
fi
version=${1:-}
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
	echo "usage: $0 [--no-merge] vX.Y.Z" >&2
	exit 2
fi

cd "$(dirname "$0")/../.."
root=github.com/go-origo/origo
# cache/redis and cache/database are not here: they require the cache release that this script tags, so
# bump and tag them by hand afterwards (see release.yml). So are mail/ses and drive/s3, after mail and drive,
# and session/database and session/redis, after session, and queue, after database/postgres and
# database/migrate: it must require the database/postgres that keeps JSON integers exact.
nested=(grpc hash cache mail drive session broker/redis broker/postgres database/postgres database/sqlite database/migrate cmd/origo)
export GOWORK=off
logs=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$logs"' EXIT

say() { printf '\n==> %s\n' "$*"; }
die() {
	echo "error: $*" >&2
	exit 1
}

for tool in git gh go jq; do
	command -v "$tool" >/dev/null || die "$tool is required"
done
[[ -z $(git status --porcelain) ]] || die "the working tree is not clean"
start=$(git branch --show-current)
git fetch -q origin main --tags

remote_tag() { git ls-remote --exit-code --tags origin "refs/tags/$1" >/dev/null 2>&1; }

# requires DIR MODULE VERSION: whether DIR/go.mod on origin/main requires MODULE at VERSION.
requires() {
	git show "origin/main:$1/go.mod" 2>/dev/null |
		grep -Eq "^[[:space:]]*(require[[:space:]]+)?$2[[:space:]]+$3([[:space:]]|$)"
}

# wait_release TAG: waits for the Release run of TAG and fails if it fails.
wait_release() {
	local tag=$1 id=""
	for _ in $(seq 60); do
		id=$(gh run list --workflow release.yml --branch "$tag" --limit 1 --json databaseId -q '.[0].databaseId // empty')
		[[ -n $id ]] && break
		sleep 5
	done
	[[ -n $id ]] || die "no Release run started for $tag"
	gh run watch "$id" --exit-status --interval 15 >/dev/null ||
		die "Release run for $tag failed: $(gh run view "$id" --json url -q .url)"
	echo "Release run for $tag passed."
}

# Background Release watchers: watching holds "pid log" pairs. They run in this
# shell, never in a command substitution, so join can wait for them.
watching=()

# watch_releases TAG...: starts wait_release for each TAG in the background.
watch_releases() {
	local tag log
	for tag in "$@"; do
		say "Watching the Release run of $tag in the background"
		log="$logs/${tag//\//_}.log"
		wait_release "$tag" >"$log" 2>&1 &
		watching+=("$! $log")
	done
}

# join: waits for every background Release watcher, failing if any failed.
join() {
	local entry failed=0
	for entry in ${watching[@]+"${watching[@]}"}; do
		if wait "${entry%% *}"; then
			cat "${entry#* }"
		else
			cat "${entry#* }" >&2
			failed=1
		fi
	done
	watching=()
	((failed == 0)) || die "a Release run failed; fix it and run the script again"
}

# wait_proxy MODULE VERSION: waits until proxy.golang.org serves MODULE@VERSION.
wait_proxy() {
	say "Waiting for proxy.golang.org to serve $1@$2"
	local tmp
	tmp=$(mktemp -d)
	for _ in $(seq 60); do
		# Outside any module, so the query never resolves to this checkout.
		if GOPROXY=https://proxy.golang.org go -C "$tmp" list -m "$1@$2" >/dev/null 2>&1; then
			rm -rf "$tmp"
			return
		fi
		sleep 10
	done
	rm -rf "$tmp"
	die "proxy.golang.org does not serve $1@$2 after 10 minutes"
}

# open_bump BRANCH TITLE "DIRS" MODULE@VERSION...: prints the URL of the open PR on
# BRANCH, creating it (go get, tidy, vet, test in each of DIRS) when there is none.
open_bump() {
	local branch=$1 title=$2 dirs=$3 url dir
	shift 3
	url=$(gh pr list --head "$branch" --state open --json url -q '.[0].url // empty')
	if [[ -n $url ]]; then
		echo "$url"
		return
	fi
	say "$title" >&2
	git switch -q -C "$branch" origin/main
	for dir in $dirs; do
		go -C "$dir" get "$@" >&2
		go -C "$dir" mod tidy
		go -C "$dir" vet ./... >&2
		go -C "$dir" test -count=1 ./... >&2
	done
	# shellcheck disable=SC2046 # one go.mod and go.sum per directory
	git add -- $(for dir in $dirs; do printf '%s/go.mod %s/go.sum ' "$dir" "$dir"; done)
	git commit -q -m "chore(release): $title"
	git push -q -u origin "$branch"
	git switch -q --detach origin/main
	gh pr create --base main --head "$branch" --title "chore(release): $title" \
		--body "Release step of \`.github/scripts/release.sh $version\`: $title."
}

# wait_checks URL: waits for the PR's checks and fails if any fails.
wait_checks() {
	say "Waiting for the checks of $1"
	for _ in $(seq 30); do
		[[ -n $(gh pr checks "$1" --json name -q '.[].name' 2>/dev/null) ]] && break
		sleep 5
	done
	gh pr checks "$1" --watch --interval 30 >/dev/null || die "checks failed on $1"
}

# land URL: merges the PR with a merge commit and updates origin/main.
land() {
	if ! $merge; then
		echo "Checks passed. Merge $1, then run this script again."
		exit 0
	fi
	say "Merging $1"
	gh pr merge "$1" --merge --delete-branch >/dev/null
	git fetch -q origin main
}

# 1. Root tag, its Release run watched in the background.
if remote_tag "$version"; then
	echo "$version is already tagged."
else
	sha=$(git rev-parse origin/main)
	say "Tagging $version on main ($(git log -1 --format='%h %s' "$sha"))"
	ci=$(gh run list --workflow ci.yml --commit "$sha" --limit 1 --json conclusion -q '.[0].conclusion // empty')
	[[ $ci == success ]] || die "CI on main ($sha) is '${ci:-not run}', not success"
	git tag -a "$version" "$sha" -m "origo $version"
	git push -q origin "refs/tags/$version"
	watch_releases "$version"
fi

# 2. Nested modules require the root release; prepared while its Release run goes.
pending=()
for dir in "${nested[@]}"; do
	requires "$dir" "$root" "$version" || pending+=("$dir")
done
if ((${#pending[@]} > 0)); then
	wait_proxy "$root" "$version"
	url=$(open_bump "release/$version-nested" "require origo $version in ${pending[*]}" "${pending[*]}" "$root@$version")
	echo "PR: $url"
	wait_checks "$url"
	join
	land "$url"
else
	join
	echo "Nested modules require $root $version."
fi

# 3. Nested tags, all on the main commit that has the bump, one push each:
# GitHub starts no workflow for the tags of a push that carries more than three.
git fetch -q origin main
sha=$(git rev-parse origin/main)
tags=()
for dir in "${nested[@]}"; do
	if remote_tag "$dir/$version"; then
		echo "$dir/$version is already tagged."
	else
		git tag -a "$dir/$version" "$sha" -m "origo $dir/$version"
		tags+=("$dir/$version")
	fi
done
if ((${#tags[@]} > 0)); then
	say "Tagging ${tags[*]} on main ($(git log -1 --format=%h "$sha"))"
	for tag in "${tags[@]}"; do
		git push -q origin "refs/tags/$tag"
	done
	watch_releases "${tags[@]}"
fi

# 4. Examples require the released modules; prepared while the nested Release runs go.
example_modules=("$root" "$root/grpc" "$root/database/postgres" "$root/database/migrate")
example_bump=()
for module in "${example_modules[@]}"; do
	requires examples "$module" "$version" || example_bump+=("$module@$version")
done
if ((${#example_bump[@]} > 0)); then
	for module in "${example_modules[@]:1}"; do
		wait_proxy "$module" "$version"
	done
	url=$(open_bump "release/$version-examples" "require origo $version in examples" examples "${example_bump[@]}")
	echo "PR: $url"
	wait_checks "$url"
	join
	land "$url"
else
	join
	echo "Examples require $root $version."
fi

git switch -q "${start:-main}" 2>/dev/null || git switch -q main
say "origo $version is released: $(gh release view "$version" --json url -q .url 2>/dev/null || echo "tag $version")"
