# shellcheck shell=bash
# Completes procy's commands in bash and zsh. The program itself knows how: see procy completion.

_procy_load_completion() {
    local program="${PROCY_DRIVE_PROGRAM:-${XDG_DATA_HOME:-${HOME}/.local/share}/procy/bin/procy-drive}" shell=bash
    [ -n "${ZSH_VERSION:-}" ] && shell=zsh
    [ -x "$program" ] || program="$(command -v procy)" || return 0
    eval "$("$program" completion "$shell" 2>/dev/null)"
}
_procy_load_completion
unset -f _procy_load_completion
