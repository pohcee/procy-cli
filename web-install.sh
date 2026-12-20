#!/bin/bash
# Installs or updates the procy commands for the person who runs it:
#
#   curl -fsSL https://procy.sh/install-cli | bash
#
# It needs no administrator. Each release has this file as install.sh.
#
#   PROCY_INSTALL_PACKAGES=yes  also installs missing packages that some commands need (ssh, rsync, sshfs, FUSE 3), for
#                               which it uses sudo; else it only tells which are missing
#   PROCY_INSTALL_FROM=FOLDER   takes the files of a release from a folder, to install without GitHub

set -euo pipefail

VERSION='@VERSION@'

fail() {
    printf >&2 '❌ Error: %s\n' "$1"
    exit 1
}

has() { command -v "$1" >/dev/null 2>&1; }

has_fuse3() { has fusermount3; }

# The name of this computer's program in a release.
program_file() {
    local os arch
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        FreeBSD) os=freebsd ;;
        *) fail "On Windows, install procy in PowerShell: irm https://procy.sh/install-cli.ps1 | iex" ;;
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

# Tells which packages are missing that some commands need, or installs them.
packages() {
    [ "$(uname -s)" = Linux ] || return 0
    local manager="" family="" c
    for c in apt-get dnf yum zypper pacman; do
        if has "$c"; then
            manager="$c"
            break
        fi
    done
    local ssh=openssh sshfs=sshfs
    case "$manager" in
        apt-get) family=debian ssh=openssh-client ;;
        dnf | yum) family=redhat ssh=openssh-clients sshfs=fuse-sshfs ;;
        zypper) family=suse ssh=openssh-clients ;;
        pacman) family=arch ;;
    esac
    local missing=()
    { has ssh && has scp; } || missing+=("$ssh")
    has rsync || missing+=(rsync)
    has sshfs || missing+=("$sshfs")
    has_fuse3 || missing+=(fuse3)
    [ ${#missing[@]} -gt 0 ] || return 0

    local sudo=()
    if [ "$(id -u)" -ne 0 ]; then
        if has sudo; then sudo=(sudo); else family=""; fi
    fi
    if [ -z "$family" ] || [ "${PROCY_INSTALL_PACKAGES:-no}" != yes ]; then
        echo "⚠️ Some commands need packages that aren't installed: ${missing[*]} (ssh, rsync and sshfs for the commands of"
        echo "   these names, fuse3 for drives)."
        return 0
    fi
    echo "Installing packages with ${sudo[*]:+sudo }${manager}: ${missing[*]}"
    if [ "$family" == debian ]; then
        ${sudo[@]+"${sudo[@]}"} apt-get update -qq </dev/null >/dev/null 2>&1 || true
    fi
    local weak=() # dnf would install half a desktop with sshfs
    if [ "$manager" == dnf ]; then weak=(--setopt=install_weak_deps=False); fi
    # One by one, so that one that a system doesn't have isn't in the way of the others.
    local p
    for p in "${missing[@]}"; do
        case "$family" in
            debian) ${sudo[@]+"${sudo[@]}"} env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "$p" ;;
            redhat) ${sudo[@]+"${sudo[@]}"} "$manager" install -y -q ${weak[@]+"${weak[@]}"} "$p" ;;
            suse) ${sudo[@]+"${sudo[@]}"} zypper --non-interactive --quiet install --no-recommends "$p" ;;
            arch) ${sudo[@]+"${sudo[@]}"} pacman -S --needed --noconfirm "$p" ;;
        esac </dev/null >"${TEMP}/log" 2>&1 || {
            tail -n 5 "${TEMP}/log"
            echo "⚠️ Couldn't install the package ${p}."
        }
    done
}

main() {
    [ -n "${HOME:-}" ] || fail "HOME isn't set."
    has curl || [ -n "${PROCY_INSTALL_FROM:-}" ] || fail "'curl' is needed. Install it, and run this again."
    has tar || fail "'tar' is needed. Install it, and run this again."
    local sum
    if has sha256sum; then
        sum=(sha256sum)
    elif has shasum; then
        sum=(shasum -a 256)
    else
        fail "'sha256sum' is needed. Install it, and run this again."
    fi

    local base="${XDG_DATA_HOME:-${HOME}/.local/share}/procy"
    local dir="${base}/cli" file="procy-cli.tar.gz" program name want got
    program="$(program_file)"
    mkdir -p "$base" "${base}/bin"
    TEMP="$(mktemp -d "${base}/install.XXXXXX")" # beside its place, so that it can be moved there at once
    trap 'rm -rf "$TEMP"' EXIT
    echo "Getting procy ${VERSION}..."
    for name in "$file" "$program" checksums.txt; do
        if [ -n "${PROCY_INSTALL_FROM:-}" ]; then
            cp "${PROCY_INSTALL_FROM}/${name}" "${TEMP}/${name}"
        else
            curl -fsSL --retry 3 --connect-timeout 20 -o "${TEMP}/${name}" \
                "https://github.com/pohcee/procy-cli/releases/download/${VERSION}/${name}" ||
                fail "The download of ${name} failed. Run this again later. Nothing was installed."
        fi
    done
    for name in "$file" "$program"; do
        want="$(awk -v f="$name" '$2 == f { print $1 }' "${TEMP}/checksums.txt")"
        got="$("${sum[@]}" "${TEMP}/${name}" | awk '{ print $1 }')"
        [ -n "$want" ] && [ "$want" == "$got" ] ||
            fail "The download is damaged: its checksum isn't that of the release. Nothing was installed."
    done
    chmod 755 "${TEMP}/${program}"
    [ "$("${TEMP}/${program}" version 2>/dev/null)" == "$VERSION" ] ||
        fail "The program doesn't run on this computer (${program}). Nothing was installed."
    mkdir "${TEMP}/cli"
    tar -xzf "${TEMP}/${file}" -C "${TEMP}/cli" --no-same-owner

    packages

    if [ -e "$dir" ]; then mv "$dir" "${TEMP}/old"; fi
    if ! mv "${TEMP}/cli" "$dir"; then
        if [ -e "${TEMP}/old" ]; then mv "${TEMP}/old" "$dir"; fi
        fail "Couldn't write ${dir}."
    fi
    # A drive that is mapped goes on with the program it was started with.
    mv -f "${TEMP}/${program}" "${base}/bin/procy" || fail "Couldn't write ${base}/bin/procy."
    # The name that it had until 1.9.0: drives that were mapped at sign-in are started with it, and clones use it.
    rm -f "${base}/bin/procy-drive"
    ln "${base}/bin/procy" "${base}/bin/procy-drive" 2>/dev/null || cp "${base}/bin/procy" "${base}/bin/procy-drive" ||
        fail "Couldn't write ${base}/bin/procy-drive."
    PROCY_PROGRAM="${base}/bin/procy" "${dir}/install.sh"
}

main "$@"
