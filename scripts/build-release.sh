#!/bin/sh
# Builds dbbackup for each supported platform into <outdir>: one .tar.gz each,
# and SHA256SUMS for all of them.
#   scripts/build-release.sh v1.0.0 dist
set -eu

version=${1:?usage: build-release.sh <version> <outdir>}
mkdir -p "${2:?usage: build-release.sh <version> <outdir>}"
out=$(cd "$2" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
	os=${target%/*}
	arch=${target#*/}
	name=dbbackup_${version}_${os}_${arch}
	mkdir -p "$work/$name"
	# No cgo, so the binary does not depend on the C library of the build machine.
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
		-ldflags "-s -w -X main.version=$version" -o "$work/$name/dbbackup" ./cmd/dbbackup
	cp LICENSE README.md "$work/$name/"
	cp -r examples "$work/$name/examples"
	tar -C "$work" -czf "$out/$name.tar.gz" "$name"
done

cd "$out"
sha256sum dbbackup_"${version}"_*.tar.gz > SHA256SUMS
