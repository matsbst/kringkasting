#!/bin/sh
# Builds web/static/assets/styles.css with the Tailwind standalone CLI (no
# Node needed). The CLI is downloaded once into .cache/ and checked against
# the pinned SHA-256. Used locally and by the Dockerfile.
set -eu

VERSION=4.3.5
platform="$(uname -s)-$(uname -m)"
# Alpine (musl) needs Tailwind's musl builds
if [ -f /etc/alpine-release ]; then platform="$platform-musl"; fi
case "$platform" in
  Darwin-arm64) asset=tailwindcss-macos-arm64 sum=f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc ;;
  Darwin-x86_64) asset=tailwindcss-macos-x64 sum=a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf ;;
  Linux-x86_64) asset=tailwindcss-linux-x64 sum=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc ;;
  Linux-aarch64 | Linux-arm64) asset=tailwindcss-linux-arm64 sum=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad ;;
  Linux-x86_64-musl) asset=tailwindcss-linux-x64-musl sum=bb050edd13f15006d872a9bb1772b908618a8df6806d30bf095cba26a09e640b ;;
  Linux-aarch64-musl | Linux-arm64-musl) asset=tailwindcss-linux-arm64-musl sum=564dad3028c029b0c69042c66a7a79873ed7289b73fcb7b37973fbf79cb9a32f ;;
  *) echo "unsupported platform $platform" >&2; exit 1 ;;
esac

cd "$(dirname "$0")/.."
cli=".cache/tailwindcss-$VERSION-$asset"
if [ ! -x "$cli" ]; then
  mkdir -p .cache
  curl -fsSL -o "$cli.tmp" "https://github.com/tailwindlabs/tailwindcss/releases/download/v$VERSION/$asset"
  echo "$sum  $cli.tmp" | sha256sum -c - >/dev/null 2>&1 || echo "$sum  $cli.tmp" | shasum -a 256 -c - >/dev/null
  chmod +x "$cli.tmp"
  mv "$cli.tmp" "$cli"
fi
"$cli" --input web/styles.css --output web/static/assets/styles.css --minify
