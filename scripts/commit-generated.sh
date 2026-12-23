#!/usr/bin/env bash
# Commit generated files from an artifact directory onto the checked-out branch
# and push. Only the paths named are taken; everything else in the artifact is
# ignored, since the job that made it ran third-party code.
#
#   scripts/commit-generated.sh <artifact dir> <commit message> <path>...
set -euo pipefail

from=$1
message=$2
shift 2

links=$(find "$from" -type l)
if [ -n "$links" ]; then
	echo "refusing an artifact with symbolic links: $links" >&2
	exit 1
fi
for path in "$@"; do
	if [ -d "$from/$path" ]; then
		mkdir -p "$path"
		cp -R "$from/$path/." "$path/"
	else
		cp "$from/$path" "$path"
	fi
done

if [ -z "$(git status --porcelain -- "$@")" ]; then
	echo "already in sync: $*"
	exit 0
fi
git config user.name 'github-actions[bot]'
git config user.email '41898282+github-actions[bot]@users.noreply.github.com'
git add -- "$@"
git commit -m "$message"
# Another workflow's commit can land between the checkout and this push.
git push || { git pull --rebase --autostash && git push; }
