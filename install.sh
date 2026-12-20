#!/bin/bash

# Installs the procy commands (procy, the procy-* names and the deprecated rport-* ones) to a local bin directory, and
# helps configure the shell environment. From a release (web-install.sh), PROCY_PROGRAM names the program, and the
# commands are links to it. From a clone, they are links to its files, which get the program when they are first used.

set -euo pipefail

# --- Configuration ---
# Default installation directory for the scripts.
# Using ~/.local/bin is a modern standard for user-installed executables.
readonly BIN_DIR="${HOME}/.local/bin"
# ---

fail() {
    printf >&2 "❌ Error: %s\n" "$1"
    exit 1
}

info() {
    printf "✅ %s\n" "$1"
}

warn() {
    printf "⚠️ %s\n" "$1"
}

main() {
    local SRC_DIR
    SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

    info "Starting procy-cli installation..."
    echo

    # 1. The programs that some commands run
    local tool
    for tool in ssh scp rsync sshfs; do
        command -v "$tool" >/dev/null || warn "'${tool}' isn't installed. Only 'procy ${tool}' needs it."
    done
    if [ -n "${PROCY_PROGRAM:-}" ]; then
        "${PROCY_PROGRAM}" version >/dev/null || fail "${PROCY_PROGRAM} doesn't run on this computer."
    else
        command -v curl >/dev/null || fail "'curl' is needed to download the program. Please install it."
    fi

    # 2. Ensure installation directory exists
    info "The commands will be installed to '${BIN_DIR}'."
    mkdir -p "${BIN_DIR}"
    echo

    # 3. Symbolic links: procy (the one command), the procy-* commands, then the deprecated rport-* names, so that
    # existing callers keep working. The program knows the command by the name it is called by.
    info "Installing the commands..."
    local script_path
    for script_path in "${SRC_DIR}"/procy.sh "${SRC_DIR}"/procy-*.sh "${SRC_DIR}"/rport-*.sh; do
        if [ -f "${script_path}" ]; then
            local script_filename
            script_filename=$(basename "${script_path}")
            # Don't install utility scripts as commands
            if [[ "${script_filename}" == "procy-utils.sh" || "${script_filename}" == "rport-utils.sh" ]]; then
                continue
            fi
            local command_name="${script_filename%.sh}"
            chmod +x "${script_path}"
            ln -sfn "${PROCY_PROGRAM:-${script_path}}" "${BIN_DIR}/${command_name}"
            if [[ "${command_name}" == rport-* ]]; then
                info "  - Installed '${command_name}' (deprecated alias of 'procy-${command_name#rport-}')"
            else
                info "  - Installed '${command_name}'"
            fi
        fi
    done
    echo

    # 4. Install shell completion
    info "Setting up shell completion..."
    local shell_profile=""
    local current_shell
    current_shell="$(basename "${SHELL:-bash}")"

    if [[ "${current_shell}" == "bash" ]]; then
        shell_profile="${HOME}/.bashrc"
    elif [[ "${current_shell}" == "zsh" ]]; then
        shell_profile="${HOME}/.zshrc"
    fi

    if [ -n "${shell_profile}" ] && [ -f "${shell_profile}" ]; then
        local completion_line="source '${SRC_DIR}/completion.sh'"
        if ! grep -qF -- "${completion_line}" "${shell_profile}"; then
            # Not also that of another folder, from which the commands were installed before. The file is written, not
            # replaced, as it may be a link.
            local profile_now
            profile_now="$(awk -v header="# procy-cli shell completion" '
                held { held = 0; if (/^source .*completion\.sh/) next; print header }
                $0 == header { held = 1; next }
                { print }
                END { if (held) print header }' "${shell_profile}")"
            if [ "${profile_now}" != "$(cat "${shell_profile}")" ]; then
                printf '%s\n' "${profile_now}" >"${shell_profile}"
            fi
            printf "\n# procy-cli shell completion\n%s\n" "${completion_line}" >> "${shell_profile}"
            info "Completion script added to '${shell_profile}'."
        fi
        if [[ ":$PATH:" != *":${BIN_DIR}:"* ]] && ! grep -qF '.local/bin' "${shell_profile}"; then
            printf '\n# procy-cli commands\n%s\n' 'export PATH="$HOME/.local/bin:$PATH"' >> "${shell_profile}"
            info "'${BIN_DIR}' added to the PATH in '${shell_profile}'."
        fi
    fi
    echo

    # 5. Final instructions
    info "Installation complete!"
    echo
    warn "Please review the following and take action if necessary:"
    if [[ ":$PATH:" != *":${BIN_DIR}:"* ]]; then
        if [ -n "${shell_profile}" ] && grep -qsF '.local/bin' "${shell_profile}"; then
            echo "  - Open a new terminal, or run this, so that your shell finds 'procy':"
        else
            echo "  - Your PATH does not include '${BIN_DIR}'. Add this to your shell profile:"
        fi
        echo "    export PATH=\"${BIN_DIR}:\$PATH\""
    fi
    local first
    first="$(PATH="${PATH}:${BIN_DIR}" command -v procy || true)"
    if [ -n "$first" ] && [ "$first" != "${BIN_DIR}/procy" ]; then
        echo "  - This computer has another procy, ${first}, which your shell finds first. If it is that of the Procy"
        echo "    client, it is updated with the client. To use the one of this installation, put ${BIN_DIR} first in PATH."
    fi
    if [ -z "${PROCY_HOST:-${RPORT_HOST:-}}" ] || [ -z "${PROCY_CREDENTIALS:-${RPORT_CREDENTIALS:-}}" ]; then
        echo "  - Sign in (opens or prints a page to approve in your browser):"
        echo "    procy login --host procy.yourcompany.com"
        echo "    For automation, use an API token instead, in your shell profile or CI settings:"
        echo "    export PROCY_HOST=procy.yourcompany.com"
        echo "    export PROCY_CREDENTIALS=youruser:yourapitoken"
    elif [ -z "${PROCY_HOST:-}" ] || [ -z "${PROCY_CREDENTIALS:-}" ]; then
        echo "  - RPORT_HOST / RPORT_CREDENTIALS still work, but consider renaming them in your shell profile"
        echo "    to PROCY_HOST / PROCY_CREDENTIALS."
    fi
    echo "  - procy mount maps a folder of a client as a drive. It needs FUSE 3 (package 'fuse3')."
    echo "  - For all changes to take effect, start a new shell or run: source ${shell_profile:-~/.bashrc}"
    echo
}

main "$@"
