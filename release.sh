#!/bin/sh
# Build release binaries into dist/.  Usage: ./release.sh 1.0.0
set -e
cd "$(dirname "$0")"
version="${1:?usage: ./release.sh <version>}"
rm -rf dist
mkdir dist
for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/amd64; do
  os="${target%/*}"
  arch="${target#*/}"
  ext=""
  [ "$os" = windows ] && ext=".exe"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
    -ldflags="-s -w -X main.version=$version" -o "dist/pgpeek_${os}_${arch}${ext}" .
done
cd dist
if command -v sha256sum >/dev/null; then sha256sum pgpeek_* > checksums.txt
else shasum -a 256 pgpeek_* > checksums.txt; fi
