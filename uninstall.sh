#!/bin/bash

# Uninstaller for procy-cli.
# Removes symlinks (procy-* and the deprecated rport-* names), shell completion, and cache files.

set -euo pipefail

# --- Configuration ---
# Default installation directory for the scripts.
readonly BIN_DIR="${HOME}/.local/bin"
# ---

# --- Helper Functions ---
info() {
    printf "✅ %s\n" "$1"
}

warn() {
    printf "⚠️ %s\n" "$1"
}

# is_ours LINK FILE...: the link leads to one of the files, also if the file is gone.
is_ours() {
    local link="$1" to file
    to="$(readlink "$link")"
    shift
    for file in "$@"; do
        if [ "$to" == "$file" ] || [ "$link" -ef "$file" ]; then return 0; fi
    done
    return 1
}
# ---

main() {
    local SRC_DIR
    SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

    info "Starting procy-cli uninstallation..."
    echo

    local base="${XDG_DATA_HOME:-${HOME}/.local/share}/procy"
    local bin="${base}/bin"
    # The program of the commands of a release, and that of clones, which is also the one until 1.9.0. A clone leaves
    # those of an installed release.
    local programs=("${bin}/procy" "${bin}/procy-drive") release_stays=""
    if [ ! "${SRC_DIR}" -ef "${base}/cli" ]; then
        programs=("${bin}/procy-drive")
        if [ -e "${bin}/procy" ]; then
            programs=()
            release_stays=1
        fi
    fi

    # 1. Remove symbolic links from BIN_DIR
    info "Removing script symlinks from '${BIN_DIR}'..."
    local script_path
    for script_path in "${SRC_DIR}"/procy.sh "${SRC_DIR}"/procy-*.sh "${SRC_DIR}"/rport-*.sh; do
        if [ -f "${script_path}" ]; then
            local command_name
            command_name=$(basename "${script_path}" .sh)
            # Don't try to uninstall utility scripts that were never installed as commands
            if [[ "${command_name}" == "procy-utils" || "${command_name}" == "procy-run" ]]; then
                continue
            fi
            local symlink_path="${BIN_DIR}/${command_name}"
            if [ -L "${symlink_path}" ]; then
                if is_ours "${symlink_path}" "${script_path}" ${programs[@]+"${programs[@]}"}; then
                    rm -f "${symlink_path}"
                    info "  - Removed '${command_name}'"
                else
                    warn "  - '${symlink_path}' stays: it leads to $(readlink "${symlink_path}"), which isn't of this installation."
                fi
            fi
        fi
    done
    echo

    # 2. Remove shell completion from profile
    info "Removing shell completion..."
    local shell_profile=""
    local current_shell
    current_shell="$(basename "${SHELL:-bash}")"

    if [[ "${current_shell}" == "bash" ]]; then
        shell_profile="${HOME}/.bashrc"
    elif [[ "${current_shell}" == "zsh" ]]; then
        shell_profile="${HOME}/.zshrc"
    fi

    if [ -n "${release_stays}" ]; then
        info "It stays, as '${base}' has the commands of a release. Its own uninstaller removes it: ${base}/cli/uninstall.sh"
    elif [ -n "${shell_profile}" ] && [ -f "${shell_profile}" ]; then
        # Use sed to remove the lines. -i.bak creates a backup, which is safer.
        local completion_line_pattern="source .*completion.sh"
        # Current header and the one older (rport-scripts) installs wrote.
        local completion_header_pattern="# procy-cli shell completion"
        local legacy_header_pattern="# rport-scripts shell completion"
        local path_header_pattern="# procy-cli commands"
        if grep -q -e "^${path_header_pattern}\$" -e "${completion_header_pattern}" -e "${legacy_header_pattern}" -e "${completion_line_pattern}" "${shell_profile}"; then
            sed -i.bak -e "/^${path_header_pattern}\$/{N;d;}" -e "/${completion_header_pattern}/d" -e "/${legacy_header_pattern}/d" -e "/${completion_line_pattern}/d" "${shell_profile}"
            info "The lines of procy were removed from '${shell_profile}'."
            info "A backup of your original profile was created at '${shell_profile}.bak'."
        fi
    fi
    echo

    # 3. Remove cache file
    info "Removing client cache files..."
    local cache_file
    for cache_file in "/tmp/procy-clients.cache" "/tmp/rport-clients.cache" "${XDG_CACHE_HOME:-${HOME}/.cache}"/procy/clients-*; do
        if [ -f "$cache_file" ]; then
            rm -f "$cache_file"
            info "  - Removed '${cache_file}'"
        fi
    done
    echo

    # 4. Remove the program, unless drives use it or have files that aren't saved yet
    local drives_left=""
    local program drive_program=""
    for program in ${programs[@]+"${programs[@]}"}; do
        if [ -x "${program}" ]; then
            drive_program="${program}"
            break
        fi
    done
    if [ -n "${drive_program}" ]; then
        if [ "$("${drive_program}" mounts --json 2>/dev/null)" == "[]" ]; then
            rm -f "${programs[@]}"
            info "Removed the program."
        else
            drives_left=1
        fi
        echo
    fi

    # 5. Final instructions
    info "Uninstallation complete!"
    echo
    warn "Please perform the following manual steps:"
    echo "  - Remove the Procy environment variables (PROCY_HOST, PROCY_CREDENTIALS, or the legacy RPORT_HOST, RPORT_CREDENTIALS) from your shell profile."
    if [ -n "${drives_left}" ]; then
        echo "  - Drives are still mapped, or have files that aren't saved yet. Look with '${drive_program} mounts', unmap them"
        echo "    with '${drive_program} unmount --all --forget', and remove ${bin}."
    fi
    local config_dir="${XDG_CONFIG_HOME:-${HOME}/.config}/procy"
    if [ -f "${config_dir}/session.json" ]; then
        echo "  - You are still signed in: ${config_dir}/session.json holds your session. End it on Procy's website (or with"
        echo "    'procy logout' if this computer has another procy), then remove ${config_dir}."
    elif [ -f "${config_dir}/credentials" ]; then
        echo "  - ${config_dir}/credentials holds your profiles' API tokens; remove it if you no longer need them."
    fi
    if [ "${SRC_DIR}" == "${XDG_DATA_HOME:-${HOME}/.local/share}/procy/cli" ]; then
        echo "  - After that, delete the folder of the commands: rm -r '${SRC_DIR}'"
    fi
    echo "  - For all changes to take effect, start a new shell or run: source ${shell_profile:-~/.bashrc}"
    echo
}

main "$@"