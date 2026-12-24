#!/usr/bin/env bash
# Keeps the packages of every release in the public Nix cache that flake.nix
# names in its nixConfig.
#
#   release-cache.sh build <tag>    build what this machine's system can build
#   release-cache.sh verify <tag>   download every package as a user would
#   release-cache.sh requeue        rebuild every release that misses a package
set -euo pipefail

: "${GITHUB_REPOSITORY:?}"
workflow=nix-cache.yml
upstream=https://cache.nixos.org
runners='["x86_64-linux","aarch64-linux","aarch64-darwin"]'
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

flake_config() {
	nix eval --raw --file "$root/flake.nix" "nixConfig.$1" --apply 'builtins.concatStringsSep " "'
}

# Lists the documented packages of a release as JSON, without those only a
# system with no runner could build: riscv64-linux before v2.0.5.
packages() {
	# shellcheck disable=SC2016
	nix eval --json "github:$GITHUB_REPOSITORY/$1#packages" --apply '
    packages: builtins.concatLists (builtins.attrValues (builtins.mapAttrs (host: named:
      map (name: {
        attr = "${host}.${name}";
        inherit (named.${name}) system;
        path = named.${name}.outPath;
      }) ["default" "xilo-cli"]) packages))' |
		jq --argjson runners "$runners" 'map(select(.system | IN($runners[])))'
}

# Prints the store paths of a release. A tag never moves, so one evaluation is
# enough for as long as OUTPUTS_DIR is kept.
paths() {
	local file="$OUTPUTS_DIR/$1"
	if [ ! -s "$file" ]; then
		packages "$1" | jq -r '.[].path' >"$file.new"
		mv "$file.new" "$file"
	fi
	cat "$file"
}

# Reads store paths and prints those the cache does not have. Asking for a path
# also counts as using it, which is what keeps it from expiring.
missing() {
	local cache=$1 path base status
	while read -r path; do
		base=${path##*/}
		status=$(curl --silent --show-error --retry 5 --retry-connrefused --max-time 60 \
			--output /dev/null --write-out '%{http_code}' "$cache/${base%%-*}.narinfo")
		case $status in
		200) ;;
		404) printf '%s\n' "$path" ;;
		*)
			printf '::error::%s answered %s for %s\n' "$cache" "$status" "$path" >&2
			return 1
			;;
		esac
	done
}

read_installables() {
	installables=()
	local line
	while read -r line; do
		installables+=("$line")
	done
}

build() {
	local tag=$1 system attrs
	system=$(nix eval --impure --raw --expr builtins.currentSystem)
	attrs=$(packages "$tag" | jq -r --arg system "$system" --arg flake "github:$GITHUB_REPOSITORY/$tag" \
		'.[] | select(.system == $system) | "\($flake)#packages.\(.attr)"')
	if [ -z "$attrs" ]; then
		echo "$tag has no package that is built on $system"
		return
	fi
	read_installables <<<"$attrs"
	nix build --no-link --print-build-logs "${installables[@]}"
}

verify() {
	local tag=$1 store wanted
	store=$(mktemp -d)
	wanted=$(packages "$tag" | jq -r '.[].path')
	read_installables <<<"$wanted"
	nix build --no-link --store "$store" --max-jobs 0 --builders '' \
		--option substituters "$(flake_config extra-substituters) $upstream" \
		--option extra-trusted-public-keys "$(flake_config extra-trusted-public-keys)" \
		--option narinfo-cache-negative-ttl 0 \
		"${installables[@]}"
	printf 'the cache has all %d packages of %s\n' "${#installables[@]}" "$tag"
}

requeue() {
	shopt -s inherit_errexit
	: "${OUTPUTS_DIR:?}"
	mkdir -p "$OUTPUTS_DIR"
	local cache running tags tag known lost
	cache=$(flake_config extra-substituters)
	running=$(gh run list --workflow "$workflow" --limit 100 --json displayTitle,status \
		--jq '.[] | select(.status != "completed") | .displayTitle')
	tags=$(gh release list --limit 1000 --exclude-drafts --exclude-pre-releases --json tagName \
		--jq '.[].tagName | select(test("^v([2-9]|[1-9][0-9]+)[.]"))')
	for tag in $tags; do
		known=$(paths "$tag")
		lost=$(missing "$cache" <<<"$known")
		if [ -z "$lost" ]; then
			echo "$tag: complete"
		elif grep -qxF "Nix cache $tag" <<<"$running"; then
			echo "$tag: being built"
		else
			printf '::warning::%s is not complete in the cache, building it again: %s\n' "$tag" "${lost//$'\n'/ }"
			gh workflow run "$workflow" --field tag="$tag"
		fi
	done
}

case "${1-}" in
build | verify) "$1" "${2:?a release tag is needed}" ;;
requeue) requeue ;;
*)
	echo "usage: ${0##*/} build <tag> | verify <tag> | requeue" >&2
	exit 2
	;;
esac
