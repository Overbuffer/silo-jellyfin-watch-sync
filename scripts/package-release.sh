#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "usage: $0 <asset-directory>" >&2
  exit 2
fi

asset_dir="$1"
for binary in plugin-linux-amd64 plugin-linux-arm64 plugin-darwin-arm64; do
  if [[ ! -f "$asset_dir/$binary" ]]; then
    echo "missing release binary: $asset_dir/$binary" >&2
    exit 1
  fi
  tar -C "$asset_dir" \
    --sort=name \
    --mtime='@0' \
    --owner=0 \
    --group=0 \
    --numeric-owner \
    -cf - "$binary" | gzip -n > "$asset_dir/$binary.tar.gz"
done

(
  cd "$asset_dir"
  sha256sum plugin-* > checksums.txt
  sha256sum -c checksums.txt
)
