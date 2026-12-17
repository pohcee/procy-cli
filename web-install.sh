#!/bin/bash
# Installs or updates the procy commands for the person who runs it:
#
#   curl -fsSL https://procy.sh/install-cli | bash
#
# Only missing packages (jq, ssh, rsync, sshfs, FUSE 3) need an administrator. Each release has this file as install.sh.
#
#   PROCY_INSTALL_PACKAGES=no   installs no packages, and only tells which are missing
#   PROCY_INSTALL_FROM=FOLDER   takes the files of a release from a folder, to install without GitHub

set -euo pipefail

VERSION='@VERSION@'

fail() {
    printf >&2 '❌ Error: %s\n' "$1"
    exit 1
}

has() { command -v "$1" >/dev/null 2>&1; }

has_fuse3() { has fusermount3; }

# Installs what is missing with the system's package manager.
packages() {
    local manager="" family c
    for c in apt-get dnf yum zypper pacman; do
        if has "$c"; then
            manager="$c"
            break
        fi
    done
    case "$manager" in
        apt-get) family=debian ;;
        dnf | yum) family=redhat ;;
        zypper) family=suse ;;
        pacman) family=arch ;;
        *) family="" ;;
    esac

    local ssh=openssh sshfs=sshfs column=util-linux
    case "$family" in
        debian) ssh=openssh-client column=bsdextrautils ;;
        redhat) ssh=openssh-clients sshfs=fuse-sshfs ;;
        suse) ssh=openssh-clients ;;
    esac
    # Only the first ones are needed by all commands.
    local needed=() optional=()
    has jq || needed+=(jq)
    { has ssh && has scp; } || needed+=("$ssh")
    has column || needed+=("$column")
    has rsync || optional+=(rsync)
    has sshfs || optional+=("$sshfs")
    has_fuse3 || optional+=(fuse3)
    [ $((${#needed[@]} + ${#optional[@]})) -gt 0 ] || return 0

    if [ -n "$family" ] && [ "${PROCY_INSTALL_PACKAGES:-yes}" != no ]; then
        local sudo=()
        if [ "$(id -u)" -ne 0 ]; then
            if has sudo; then sudo=(sudo); else family=""; fi
        fi
        if [ -n "$family" ]; then
            echo "Installing packages with ${sudo[*]:+sudo }${manager}: ${needed[*]:-} ${optional[*]:-}"
            if [ "$family" == debian ]; then
                ${sudo[@]+"${sudo[@]}"} apt-get update -qq </dev/null >/dev/null 2>&1 || true
            fi
            local weak=() # dnf would install half a desktop with sshfs
            if [ "$manager" == dnf ]; then weak=(--setopt=install_weak_deps=False); fi
            # One by one, so that one that a system doesn't have isn't in the way of the others.
            local p
            for p in ${needed[@]+"${needed[@]}"} ${optional[@]+"${optional[@]}"}; do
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
        fi
    fi
    { has jq && has ssh && has scp && has column; } ||
        fail "The procy commands need these packages: ${needed[*]}. Install them, and run this again. Nothing was installed."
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
    local dir="${base}/cli" file="procy-cli.tar.gz" name want got
    mkdir -p "$base"
    TEMP="$(mktemp -d "${base}/install.XXXXXX")" # beside its place, so that it can be moved there at once
    trap 'rm -rf "$TEMP"' EXIT
    echo "Getting procy-cli ${VERSION}..."
    for name in "$file" checksums.txt; do
        if [ -n "${PROCY_INSTALL_FROM:-}" ]; then
            cp "${PROCY_INSTALL_FROM}/${name}" "${TEMP}/${name}"
        else
            curl -fsSL --retry 3 --connect-timeout 20 -o "${TEMP}/${name}" \
                "https://github.com/pohcee/procy-cli/releases/download/${VERSION}/${name}" ||
                fail "The download of ${name} failed. Run this again later. Nothing was installed."
        fi
    done
    want="$(awk -v f="$file" '$2 == f { print $1 }' "${TEMP}/checksums.txt")"
    got="$("${sum[@]}" "${TEMP}/${file}" | awk '{ print $1 }')"
    [ -n "$want" ] && [ "$want" == "$got" ] ||
        fail "The download is damaged: its checksum isn't that of the release. Nothing was installed."
    mkdir "${TEMP}/cli"
    tar -xzf "${TEMP}/${file}" -C "${TEMP}/cli" --no-same-owner

    packages

    if [ -e "$dir" ]; then mv "$dir" "${TEMP}/old"; fi
    if ! mv "${TEMP}/cli" "$dir"; then
        if [ -e "${TEMP}/old" ]; then mv "${TEMP}/old" "$dir"; fi
        fail "Couldn't write ${dir}."
    fi
    "${dir}/install.sh"
}

main "$@"
