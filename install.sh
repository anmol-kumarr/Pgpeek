#!/bin/sh
# Build pgpeek and put it on your PATH.
set -e
cd "$(dirname "$0")"
command -v go >/dev/null || { echo "Go is required: brew install go" >&2; exit 1; }
dir="${PGPEEK_BIN:-$HOME/.local/bin}"
mkdir -p "$dir"
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$dir/pgpeek" .
echo "Installed $dir/pgpeek"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) echo "Add to your PATH:  export PATH=\"$dir:\$PATH\"" ;;
esac
