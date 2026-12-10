#!/bin/sh
# Finish a release on a Mac: test, build the macOS binaries from the tag, add
# them to the draft release the release workflow made, and publish it.
#   scripts/release-mac.sh v0.3.0      (or: make release-mac VERSION=v0.3.0)
#   DRY_RUN=1 scripts/release-mac.sh v0.3.0   test and build only; touches nothing on GitHub
set -eu
dry="${DRY_RUN:-}"

tag="${1:-}"
case "$tag" in v[0-9]*) ;; *) echo "usage: $0 vX.Y.Z" >&2; exit 1 ;; esac
repo="gfuener/quack-back"
[ "$(uname -s)" = Darwin ] || { echo "run this on macOS" >&2; exit 1; }
cd "$(git rev-parse --show-toplevel)"

if [ -z "$dry" ]; then
draft=$(gh release view "$tag" --repo "$repo" --json isDraft --jq .isDraft 2>/dev/null || echo missing)
[ "$draft" = true ] || {
  echo "no draft release $tag (status: $draft). Push the tag and wait for the release workflow first." >&2
  exit 1
}
fi

work=$(mktemp -d)
cleanup() { git worktree remove --force "$work/src" >/dev/null 2>&1 || true; rm -rf "$work"; }
trap cleanup EXIT
git fetch -q origin "refs/tags/$tag:refs/tags/$tag" 2>/dev/null || true
git worktree add -q --detach "$work/src" "$tag"

echo "Testing $tag on macOS..."
(cd "$work/src" && go vet ./... && go test ./...)

mkdir -p "$work/dist"
for arch in arm64 amd64; do
  cc=cc
  [ "$arch" = amd64 ] && cc="clang -arch x86_64"   # Apple Silicon cross-compiles Intel
  name="quackback_${tag#v}_darwin_${arch}"
  mkdir -p "$work/dist/$name"
  (cd "$work/src" && CGO_ENABLED=1 GOOS=darwin GOARCH="$arch" CC="$cc" \
    go build -trimpath -ldflags "-s -w -X main.version=$tag" -o "$work/dist/$name/quackback" ./cmd/quackback)
  cp "$work/src/LICENSE" "$work/src/README.md" "$work/dist/$name/"
  tar -C "$work/dist" -czf "$work/dist/$name.tar.gz" "$name"
  file "$work/dist/$name/quackback"
done
host=$(uname -m); [ "$host" = x86_64 ] && host=amd64
"$work/dist/quackback_${tag#v}_darwin_${host}/quackback" version

# Checksums: the Linux ones from the draft, plus the macOS ones.
if [ -n "$dry" ]; then : > "$work/checksums.txt"; else
  gh release download "$tag" --repo "$repo" --pattern checksums.txt --dir "$work"
fi
grep -v '_darwin_' "$work/checksums.txt" > "$work/checksums.new" || true
(cd "$work/dist" && shasum -a 256 ./*.tar.gz | sed 's# \./# #') >> "$work/checksums.new"
mv "$work/checksums.new" "$work/checksums.txt"
cat "$work/checksums.txt"

if [ -n "$dry" ]; then echo "DRY_RUN: built and tested $tag; nothing uploaded"; exit 0; fi
gh release upload "$tag" --repo "$repo" --clobber "$work"/dist/*.tar.gz "$work/checksums.txt"
gh release edit "$tag" --repo "$repo" --draft=false --latest
echo "Published https://github.com/$repo/releases/tag/$tag"
