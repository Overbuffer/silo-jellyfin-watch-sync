#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "usage: $0 <version>" >&2
  exit 2
fi

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
version="$1"
comparison_dir="$(mktemp -d)"
trap 'rm -rf "$comparison_dir"' EXIT

build_release() {
  cd "$root"
  make build-all VERSION="$version"
  ./scripts/package-release.sh dist
  ./scripts/generate-repository-index.sh "$version" dist dist/repository.json
}

build_release
cp -a "$root/dist" "$comparison_dir/dist"
build_release
diff -r "$comparison_dir/dist" "$root/dist"

jq -e '.plugins[0].manifest.plugin_id == "com.overbuffer.jellyfin-watch-sync"' "$root/dist/repository.json" >/dev/null
(
  cd "$root/dist"
  sha256sum -c checksums.txt
)
