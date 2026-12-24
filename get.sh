#!/bin/sh
# Download the latest pgpeek release and install it. Needs only curl.
set -eu

main() {
  base="${PGPEEK_BASE_URL:-https://github.com/anmol-kumarr/Pgpeek/releases/latest/download}"
  dir="${PGPEEK_BIN:-$HOME/.local/bin}"

  case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) echo "Unsupported system. Download a binary from the releases page." >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) echo "Unsupported processor: $(uname -m)" >&2; exit 1 ;;
  esac
  file="pgpeek_${os}_${arch}"

  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  echo "Downloading $file ..."
  # Prefer the compressed file; older releases only have the plain one.
  if curl -fsSL "$base/$file.gz" -o "$tmp/$file.gz" 2>/dev/null; then
    gzip -d "$tmp/$file.gz"
  else
    curl -fsSL "$base/$file" -o "$tmp/$file"
  fi
  curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"

  want="$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")"
  if command -v sha256sum >/dev/null; then got="$(sha256sum "$tmp/$file" | awk '{ print $1 }')"
  else got="$(shasum -a 256 "$tmp/$file" | awk '{ print $1 }')"; fi
  if [ -z "$want" ] || [ "$want" != "$got" ]; then
    echo "Checksum mismatch; nothing was installed." >&2
    exit 1
  fi

  mkdir -p "$dir"
  chmod +x "$tmp/$file"
  mv "$tmp/$file" "$dir/pgpeek"
  echo "Installed $dir/pgpeek"
  case ":$PATH:" in
    *":$dir:"*) echo "Run: pgpeek" ;;
    *) echo "Add this to your shell profile:  export PATH=\"$dir:\$PATH\"" ;;
  esac
}

# Running from a function means a half-downloaded script does nothing.
main
