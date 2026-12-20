#!/bin/bash

# For the procy*.sh and rport-*.sh files of a clone of this repository: the commands are all in one program (drive/).
# This gets it from the release of this version, and runs it. Installed from a release, procy is the program itself.
# (procy-utils.sh is the library of the commands when they were in Bash, for scripts that source it.)

# shellcheck disable=SC2317 # used by the files that source this one
fail() {
    printf >&2 '❌ Error: %s\n' "$1"
    exit 1
}

PROCY_RELEASES="https://github.com/pohcee/procy-cli/releases"
PROCY_FOLDER="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")"

# All clones share this place, and each puts the program of its version there. Drives that are mapped at sign-in are
# started from it too. The commands of a release have their own program, bin/procy, which no clone replaces.
# PROCY_DRIVE_PROGRAM names another one.
procy_program_path() {
    printf '%s' "${PROCY_DRIVE_PROGRAM:-${XDG_DATA_HOME:-${HOME}/.local/share}/procy/bin/procy-drive}"
}

procy_version() {
    sed -n 's/^ *"version": *"\([0-9A-Za-z.+-]*\)".*/\1/p' "${PROCY_FOLDER}/package.json" 2>/dev/null | head -n 1 || true
}

# The name of this computer's program in a release.
procy_program_file() {
    local os arch
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        FreeBSD) os=freebsd ;;
        *) fail "On Windows, use procy.exe. Install it in PowerShell: irm ${PROCY_RELEASES}/latest/download/install.ps1 | iex" ;;
    esac
    case "$os:$(uname -m)" in
        *:x86_64 | *:amd64) arch=amd64 ;;
        *:aarch64 | *:arm64) arch=arm64 ;;
        linux:armv7l | linux:armv8l) arch=armv7 ;;
        linux:armv6l | linux:arm) arch=armv6 ;;
        linux:i386 | linux:i486 | linux:i586 | linux:i686 | linux:x86) arch=386 ;;
        *) fail "There is no procy for this computer ($(uname -m))." ;;
    esac
    printf 'procy-%s-%s' "$os" "$arch"
}

# Downloads the program, and puts it in its place only if it has the checksum of the release.
procy_download() {
    local path="$1" version="$2" file="$3" url dir want got name
    url="${PROCY_RELEASES}/download/${version}"
    command -v curl >/dev/null || fail "'curl' is required to download procy. Please install it."
    echo "procy: downloading procy ${version}..." >&2
    mkdir -p "${path%/*}"
    dir="$(mktemp -d "${path%/*}/.download.XXXXXX")"
    # shellcheck disable=SC2064 # the directory of now
    trap "rm -rf '${dir//\'/\'\\\'\'}'" EXIT
    for name in checksums.txt "$file"; do
        curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 20 -o "${dir}/${name}" "${url}/${name}" ||
            fail "Can't download ${url}/${name}. If version ${version} was released only now, try again in a few minutes."
    done
    want="$(awk -v f="$file" '$2 == f || $2 == "*" f { print $1 }' "${dir}/checksums.txt")"
    if command -v sha256sum >/dev/null; then
        got="$(sha256sum <"${dir}/${file}")"
    else
        got="$(shasum -a 256 <"${dir}/${file}")"
    fi
    if [ -z "$want" ] || [ "${got%% *}" != "$want" ]; then
        fail "The download of procy is damaged: its checksum isn't that of the release. Nothing was installed."
    fi
    chmod 755 "${dir}/${file}"
    mv -f "${dir}/${file}" "$path"
    rm -rf "$dir"
    trap - EXIT
}

# procy_run ARGS: runs the program as the command that the calling file is named after.
procy_run() {
    local path version file name
    path="$(procy_program_path)"
    if [ -z "${PROCY_DRIVE_PROGRAM:-}" ]; then
        version="$(procy_version)"
        [ -n "$version" ] || fail "package.json is missing next to procy-run.sh, so the version of procy isn't known."
        if [ ! -x "$path" ] || [ "$("$path" version 2>/dev/null)" != "$version" ]; then
            file="$(procy_program_file)" || exit 1
            procy_download "$path" "$version" "$file" || exit 1
        fi
    fi
    [ -x "$path" ] || fail "${path} is not a program."
    # The program knows the command by the name it is called by: that of a link to the file if it is one of ours.
    name="$0"
    case "$(basename "$name" .sh)" in
        procy | procy-* | rport-*) ;;
        *) name="$(basename "$(readlink -f "$0")")" ;;
    esac
    exec -a "$name" "$path" "$@"
}
