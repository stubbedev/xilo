#!/usr/bin/env bash
set -euo pipefail

version=v4.3.5

die() {
	echo "install-tailwind: $*" >&2
	exit 1
}

[[ $# -eq 1 ]] || die "usage: install-tailwind.sh <destination>"
dest=$1

machine=$(uname -m)
case "$machine" in
x86_64) arch=x64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "no pinned Tailwind CLI for $machine" ;;
esac

case "$(uname -s)" in
Linux)
	libc=
	for loader in /lib/ld-musl-*.so.1; do
		[[ -e $loader ]] && libc=-musl
	done
	asset=tailwindcss-linux-$arch$libc
	;;
Darwin) asset=tailwindcss-macos-$arch ;;
*) die "no pinned Tailwind CLI for $(uname -s)" ;;
esac

case "$asset" in
tailwindcss-linux-x64) want=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc ;;
tailwindcss-linux-x64-musl) want=bb050edd13f15006d872a9bb1772b908618a8df6806d30bf095cba26a09e640b ;;
tailwindcss-linux-arm64) want=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad ;;
tailwindcss-linux-arm64-musl) want=564dad3028c029b0c69042c66a7a79873ed7289b73fcb7b37973fbf79cb9a32f ;;
tailwindcss-macos-x64) want=a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf ;;
tailwindcss-macos-arm64) want=f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc ;;
*) die "no pinned checksum for $asset" ;;
esac
url=https://github.com/tailwindlabs/tailwindcss/releases/download/$version/$asset

sha256() {
	if command -v sha256sum >/dev/null; then
		sha256sum "$1"
	else
		shasum -a 256 "$1"
	fi
}

tmp=$(mktemp "$dest.XXXXXX")
trap 'rm -f "$tmp"' EXIT

curl -fsSL --proto '=https' --connect-timeout 30 --max-time 300 -o "$tmp" "$url" ||
	die "download of $url failed"

got=$(sha256 "$tmp")
got=${got%% *}
[[ $got == "$want" ]] || die "$url has sha256 $got, expected $want"

chmod 0755 "$tmp"
mv -f "$tmp" "$dest"
trap - EXIT
echo "install-tailwind: installed $asset $version to $dest"
