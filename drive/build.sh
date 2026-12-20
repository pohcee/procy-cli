#!/bin/bash

# Builds the files of a release: the procy commands for Linux and macOS, the programs for Linux, macOS and Windows, the
# installers, the licenses of what the programs contain, and the checksums. Drives are only in the programs for 64-bit
# Linux and Windows; FreeBSD has the device commands (procy service).
# Usage: drive/build.sh VERSION FOLDER

set -euo pipefail

VERSION="$1"
mkdir -p "$2"
OUT="$(cd "$2" && pwd)"
cd "$(dirname "${BASH_SOURCE[0]}")"

[[ "$VERSION" =~ ^[0-9A-Za-z.+-]+$ ]] || { echo "This isn't a version: ${VERSION}" >&2; exit 1; }

build() { # OS ARCH GOARM FILE
    CGO_ENABLED=0 GOOS="$1" GOARCH="$2" GOARM="$3" go build -trimpath -buildvcs=false \
        -ldflags "-s -w -X github.com/pohcee/procy-cli/drive/internal/cli.Version=${VERSION}" -o "${OUT}/$4" ./cmd/procy-drive
}
# procy-<os>-<arch>: the names of the one program, that the server's client archives take (procy-server's
# fetch-procy.sh). The procy-drive-* and procy-windows-*.exe names stay for the Bash commands of released installers.
build linux amd64 "" procy-linux-amd64
build linux arm64 "" procy-linux-arm64
build linux arm 6 procy-linux-armv6
build linux arm 7 procy-linux-armv7
build linux 386 "" procy-linux-386
build darwin amd64 "" procy-darwin-amd64
build darwin arm64 "" procy-darwin-arm64
build freebsd amd64 "" procy-freebsd-amd64
build freebsd arm64 "" procy-freebsd-arm64
build windows amd64 "" procy-windows-amd64.exe
build windows arm64 "" procy-windows-arm64.exe
NEW=(procy-linux-amd64 procy-linux-arm64 procy-linux-armv6 procy-linux-armv7 procy-linux-386 procy-darwin-amd64
    procy-darwin-arm64 procy-freebsd-amd64 procy-freebsd-arm64 procy-windows-amd64.exe procy-windows-arm64.exe)
for pair in linux-amd64:linux-amd64 linux-arm64:linux-arm64 linux-armv6:linux-arm linux-386:linux-386 \
    darwin-amd64:darwin-amd64 darwin-arm64:darwin-arm64; do
    cp "${OUT}/procy-${pair%%:*}" "${OUT}/procy-drive-${pair##*:}"
done
OLD=(procy-drive-linux-amd64 procy-drive-linux-arm64 procy-drive-linux-arm procy-drive-linux-386 procy-drive-darwin-amd64
    procy-drive-darwin-arm64)
sed "s/@VERSION@/${VERSION}/" install.ps1 >"${OUT}/install.ps1"
sed "s/@VERSION@/${VERSION}/" ../web-install.sh >"${OUT}/install.sh"
(cd .. && tar -czf "${OUT}/procy-cli.tar.gz" --owner=0 --group=0 procy*.sh rport-*.sh completion.sh install.sh uninstall.sh \
    package.json LICENSE README.md)
cp internal/licenses/third-party.txt "${OUT}/THIRD-PARTY.txt"
cd "$OUT"
sha256sum "${NEW[@]}" "${OLD[@]}" install.ps1 install.sh procy-cli.tar.gz THIRD-PARTY.txt >checksums.txt
