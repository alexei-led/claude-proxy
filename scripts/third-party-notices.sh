#!/usr/bin/env bash
# Emit the license metadata selected by Go for the vendored dependency tree.
# go mod vendor includes packages for the project's supported build targets.
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go mod vendor -o "$work/vendor"
printf '%s\n' 'Go toolchain LICENSE'
cat "$(go env GOROOT)/LICENSE"
cd "$work/vendor"
# Preserve the complete files, including nested copyright and patent notices.
find . -type f \( -iname 'license*' -o -iname 'licence*' -o -iname 'notice*' \
	-o -iname 'copying*' -o -iname 'copyright*' -o -iname 'patents*' -o -iname 'authors' \) |
	LC_ALL=C sort >"$work/files"
while IFS= read -r file; do
	printf '\n\n%s\n\n' "${file#./}"
	cat "$file"
done <"$work/files"
