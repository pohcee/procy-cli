#!/bin/bash

# Builds the files of a release: the procy commands for Linux and macOS, the programs for Linux, macOS and Windows, the
# installers, the licenses of what the programs contain, and the checksums. Drives are only in the programs for 64-bit
# Linux and Windows.
# Usage: drive/build.sh VERSION FOLDER

set -euo pipefail

VERSION="$1"
mkdir -p "$2"
OUT="$(cd "$2" && pwd)"
cd "$(dirname "${BASH_SOURCE[0]}")"

[[ "$VERSION" =~ ^[0-9A-Za-z.+-]+$ ]] || { echo "This isn't a version: ${VERSION}" >&2; exit 1; }

build() { # OS ARCH FILE
    CGO_ENABLED=0 GOOS="$1" GOARCH="$2" GOARM=6 go build -trimpath -buildvcs=false \
        -ldflags "-s -w -X github.com/pohcee/procy-cli/drive/internal/cli.Version=${VERSION}" -o "${OUT}/$3" ./cmd/procy-drive
}
build linux amd64 procy-drive-linux-amd64
build linux arm64 procy-drive-linux-arm64
build linux arm procy-drive-linux-arm
build linux 386 procy-drive-linux-386
build darwin amd64 procy-drive-darwin-amd64
build darwin arm64 procy-drive-darwin-arm64
build windows amd64 procy-windows-amd64.exe
build windows arm64 procy-windows-arm64.exe
sed "s/@VERSION@/${VERSION}/" install.ps1 >"${OUT}/install.ps1"
sed "s/@VERSION@/${VERSION}/" ../web-install.sh >"${OUT}/install.sh"
(cd .. && tar -czf "${OUT}/procy-cli.tar.gz" --owner=0 --group=0 procy*.sh rport-*.sh completion.sh install.sh uninstall.sh \
    package.json LICENSE README.md)
cp internal/licenses/third-party.txt "${OUT}/THIRD-PARTY.txt"
cd "$OUT"
sha256sum procy-drive-linux-amd64 procy-drive-linux-arm64 procy-drive-linux-arm procy-drive-linux-386 \
    procy-drive-darwin-amd64 procy-drive-darwin-arm64 procy-windows-amd64.exe procy-windows-arm64.exe install.ps1 \
    install.sh procy-cli.tar.gz THIRD-PARTY.txt >checksums.txt
