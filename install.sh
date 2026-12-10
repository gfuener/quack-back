#!/bin/sh
# Install the latest quackback release.
#   curl -fsSL https://raw.githubusercontent.com/gfuener/quack-back/main/install.sh | sh
# Options (env): QUACKBACK_VERSION=v0.1.0  QUACKBACK_INSTALL_DIR=~/.local/bin
set -eu

repo="gfuener/quack-back"
dir="${QUACKBACK_INSTALL_DIR:-$HOME/.local/bin}"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in darwin|linux) ;; *) echo "unsupported OS: $os" >&2; exit 1 ;; esac
arch=$(uname -m)
case "$arch" in x86_64|amd64) arch=amd64 ;; arm64|aarch64) arch=arm64 ;; *) echo "unsupported arch: $arch" >&2; exit 1 ;; esac

version="${QUACKBACK_VERSION:-}"
if [ -z "$version" ]; then
  version=$(curl -fsSL "https://api.github.com/repos/$repo/releases/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -1)
fi
[ -n "$version" ] || { echo "could not determine latest version" >&2; exit 1; }

name="quackback_${version#v}_${os}_${arch}"
base="https://github.com/$repo/releases/download/$version"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading quackback $version ($os/$arch)..."
curl -fsSL "$base/$name.tar.gz" -o "$tmp/$name.tar.gz"
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"
expected=$(grep " $name.tar.gz\$" "$tmp/checksums.txt" | awk '{print $1}')
if command -v sha256sum >/dev/null 2>&1; then actual=$(sha256sum "$tmp/$name.tar.gz" | awk '{print $1}')
else actual=$(shasum -a 256 "$tmp/$name.tar.gz" | awk '{print $1}'); fi
[ "$expected" = "$actual" ] || { echo "checksum mismatch" >&2; exit 1; }

tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
mkdir -p "$dir"
install -m 0755 "$tmp/$name/quackback" "$dir/quackback"
echo "Installed $dir/quackback"
case ":$PATH:" in *":$dir:"*) ;; *) echo "Note: add $dir to your PATH" ;; esac
echo "Next: quackback setup claude --write   (or codex / opencode)"
