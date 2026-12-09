#!/bin/bash
#
# Builds the macOS deployment package: universal (Apple silicon and Intel)
# binaries of bazel-remote and xcode-cas-proxy, with their install scripts.
#
#   deploy/macos/package.sh [OUTPUT_DIR]
#
# Writes OUTPUT_DIR/bazel-remote-macos-<version>.tar.gz (default OUTPUT_DIR:
# dist) and prints its path on the last line.

set -euo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd)"
OUT="${1:-$REPO/dist}"
cd "$REPO"

command -v go >/dev/null || { echo "Go is needed to build the package: brew install go" >&2; exit 1; }
command -v lipo >/dev/null || { echo "lipo is needed: xcode-select --install" >&2; exit 1; }

COMMIT=$(git rev-parse HEAD 2>/dev/null || echo unknown)
TAGS=$(git tag --points-at HEAD 2>/dev/null | sort -h | paste -sd "," - || true)
VERSION=$(git describe --tags --always --dirty 2>/dev/null || date +%Y%m%d)
NAME="bazel-remote-macos-$VERSION"
STAGE="$(mktemp -d)/$NAME"
mkdir -p "$STAGE/client" "$OUT"

build() { # package output-path cgo
	local pkg=$1 out=$2 cgo=$3
	for arch in arm64 amd64; do
		echo "Building $(basename "$out") for $arch..." >&2
		CGO_ENABLED=$cgo GOOS=darwin GOARCH=$arch go build -trimpath \
			-ldflags "-s -w -X main.gitCommit=$COMMIT -X main.gitTags=$TAGS" \
			-o "$out-$arch" "$pkg"
	done
	lipo -create -output "$out" "$out-arm64" "$out-amd64"
	rm -f "$out-arm64" "$out-amd64"
	# An ad-hoc signature, which Apple silicon requires.
	codesign --force --sign - "$out" >/dev/null 2>&1
}

build . "$STAGE/bazel-remote" 1
build ./cmd/xcode-cas-proxy "$STAGE/client/xcode-cas-proxy" 0

cp deploy/macos/install.sh deploy/macos/README.md "$STAGE/"
cp cmd/xcode-cas-proxy/install.sh "$STAGE/client/install-xcode-cas-proxy.sh"
cp cmd/xcode-cas-proxy/README.md "$STAGE/client/README.md"
echo "$VERSION ($COMMIT)" >"$STAGE/VERSION"
chmod +x "$STAGE/install.sh" "$STAGE/client/install-xcode-cas-proxy.sh"

TARBALL="$OUT/$NAME.tar.gz"
# No macOS extended attributes (._ files) in the archive.
COPYFILE_DISABLE=1 tar -C "$(dirname "$STAGE")" -czf "$TARBALL" "$NAME"
rm -rf "$(dirname "$STAGE")"
echo "$TARBALL"
