#!/bin/sh
# Writes the licences of Go and of every library in the svc binary to
# packaging/THIRD_PARTY_LICENSES, which has to go wherever the binary does.
set -eu
cd "$(dirname "$0")/.."
out=packaging/THIRD_PARTY_LICENSES
add() { # name, directory
	found=
	for f in "$2"/LICENSE* "$2"/LICENCE* "$2"/COPYING* "$2"/NOTICE* "$2"/PATENTS*; do
		[ -f "$f" ] || continue
		found=1
		printf '\n==== %s: %s ====\n\n' "$1" "$(basename "$f")"
		cat "$f"
	done
	[ -n "$found" ] || { echo "no licence found for $1" >&2; return 1; }
}
mods=$(GOOS=linux go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/svc | sort -u)
{
	echo "The svc binary contains the following software."
	goroot=$(go env GOROOT)
	[ -f "$goroot/LICENSE" ] || goroot=/usr/share/licenses/go # some distributions move it
	add "Go" "$goroot"
	echo "$mods" | while read -r name dir; do add "$name" "$dir"; done
} > "$out"
