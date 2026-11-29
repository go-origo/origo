#!/bin/sh
# Controlla e prova tutto il prototipo, con il race detector.
set -e
cd "$(dirname "$0")"
export GOPROXY=off GOTOOLCHAIN=local
mods=""
for m in */go.mod; do
	d=$(dirname "$m")
	[ "$d" = cycle ] || mods="$mods ./$d/..." # cycle non compila di proposito
done
# shellcheck disable=SC2086
go vet $mods
# shellcheck disable=SC2086
go test -race -count=1 $mods
