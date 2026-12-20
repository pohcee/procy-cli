#!/bin/bash

# Bash completion for procy-cli: procy, the procy-* commands and their deprecated rport-* names.

# Caches client names to avoid slow API calls on every tab press.
# Cache is stored in /tmp and expires after 5 minutes (300 seconds).
_procy_get_clients() {
    # With `procy --org ORG` / `--profile NAME` (_procy_main_completion sets _PROCY_COMP_ORG / _PROCY_COMP_PROFILE)
    # the clients of that organization or profile, each cached on its own.
    local org="${_PROCY_COMP_ORG:-}" profile="${_PROCY_COMP_PROFILE:-}"
    local cache_key=""
    [ -n "$org" ] && cache_key+="-org-${org//[^A-Za-z0-9_.-]/_}"
    [ -n "$profile" ] && cache_key+="-profile-${profile//[^A-Za-z0-9_.-]/_}"
    local cache_file="/tmp/procy-clients${cache_key}.cache"
    local cache_ttl=300 # 5 minutes in seconds

    if [ -f "$cache_file" ] && [ "$(($(date +%s) - $(date +%s -r "$cache_file")))" -lt "$cache_ttl" ]; then
        cat "$cache_file"
    else
        # The --nostatus flag is assumed to be a faster, completion-friendly version.
        # Redirect stderr to /dev/null to prevent API error messages from breaking completion.
        # One try only: the terminal waits while this runs.
        # Prefer procy-clients; fall back to the legacy name if only that is on PATH.
        local clients_cmd=procy-clients
        command -v procy-clients >/dev/null 2>&1 || clients_cmd=rport-clients
        local clients
        clients=$(PROCY_CURL_TRIES=1 PROCY_ORG="${org:-${PROCY_ORG:-}}" PROCY_PROFILE="${profile:-${PROCY_PROFILE:-}}" \
            "$clients_cmd" --nostatus 2>/dev/null | jq -cr '.data[]?.name | select(. != null)')
        if [ -n "$clients" ]; then
            echo "$clients" >"$cache_file"
            echo "$clients"
        fi
    fi
}

# Organization names (and ids) from the session of `procy login`; profile names from the credentials file.
_procy_get_orgs() {
    local session="${XDG_CONFIG_HOME:-${HOME}/.config}/procy/session.json"
    [ -f "$session" ] && jq -r '.organizations // [] | .[] | .name, .id' "$session" 2>/dev/null
}
_procy_get_profiles() {
    local file="${XDG_CONFIG_HOME:-${HOME}/.config}/procy/credentials"
    [ -f "$file" ] && sed -n 's/^[[:space:]]*\[[[:space:]]*\([^]]*[^][:space:]]\)[[:space:]]*\][[:space:]]*$/\1/p' "$file"
}

_procy_completion() {
    local cur command
    COMPREPLY=()
    cur="${COMP_WORDS[COMP_CWORD]}"
    # The subcommand without its procy-/rport- prefix (and any path), so both names behave the same.
    command="${COMP_WORDS[0]##*/}"
    command="${command#procy-}"
    command="${command#rport-}"

    # For scp/rsync, if one argument already contains a colon, we're done with clients.
    if [[ "$command" == "scp" || "$command" == "rsync" ]]; then
        local word
        for word in "${COMP_WORDS[@]}"; do
            if [[ "$word" == *:* && "$word" != "$cur" ]]; then
                return 0 # Fallback to default (file) completion
            fi
        done
    fi

    # For sshfs, client completion is only for the first argument.
    if [[ "$command" == "sshfs" && ${COMP_CWORD} -gt 1 ]]; then
        return 0
    fi

    if [[ "$command" == "credentials" && "$cur" == -* ]]; then
        # shellcheck disable=SC2207 # a fixed word
        COMPREPLY=($(compgen -W "--json" -- "${cur}"))
        return 0
    fi

    case "$command" in
        mount|unmount|mounts) _procy_drive_completion "$command" "$cur"; return 0 ;;
        forward|connect)
            if [[ "$cur" == -* ]]; then
                local opts="--end-to-end --local --print-port"
                [ "$command" == connect ] && opts="--stdio --check --end-to-end --scheme --quiet"
                # shellcheck disable=SC2207 # fixed words
                COMPREPLY=($(compgen -W "$opts" -- "$cur"))
                return 0
            fi
            case "${COMP_WORDS[COMP_CWORD - 1]}" in --local|--scheme) return 0 ;; esac
            # the device is the first word that isn't an option
            local i
            for ((i = 1; i < COMP_CWORD; i++)); do
                case "${COMP_WORDS[i]}" in
                    --local|--scheme) i=$((i + 1)) ;;
                    -*) ;;
                    *) return 0 ;;
                esac
            done
            ;;
    esac

    local opts
    opts=$(_procy_get_clients)
    # shellcheck disable=SC2207 # client names contain no whitespace
    COMPREPLY=($(compgen -W "${opts}" -- "${cur}"))
    return 0
}

# Completion for the drives: procy mount DEVICE:FOLDER WHERE, procy unmount WHERE, procy mounts.
_procy_drive_completion() {
    local cur="$2" i words=0
    if [[ "$cur" == -* ]]; then
        local opts="--json"
        [ "$1" == mount ] && opts="--as --read-only --at-login"
        [ "$1" == unmount ] && opts="--all --now --forget"
        # shellcheck disable=SC2207 # fixed words
        COMPREPLY=($(compgen -W "$opts" -- "$cur"))
        return 0
    fi
    [ "${COMP_WORDS[COMP_CWORD - 1]}" == --as ] && return 0
    case "$1" in
        mount)
            # A colon makes words of its own: web-01 : /var/www
            for ((i = 1; i < COMP_CWORD; i++)); do
                if [[ "${COMP_WORDS[i]}" == *:* ]]; then words=1; fi
            done
            if [ "$words" -eq 0 ]; then
                # shellcheck disable=SC2207 # client names contain no whitespace
                COMPREPLY=($(compgen -W "$(_procy_get_clients)" -- "$cur"))
            elif [[ "${COMP_WORDS[COMP_CWORD - 1]}" != *: ]]; then
                while IFS= read -r i; do COMPREPLY+=("$i"); done < <(compgen -d -- "$cur")
            fi
            ;;
        unmount)
            local program="${PROCY_DRIVE_PROGRAM:-${XDG_DATA_HOME:-${HOME}/.local/share}/procy/bin/procy-drive}"
            [ -x "$program" ] || return 0
            while IFS= read -r i; do COMPREPLY+=("$i"); done < <("$program" mounts --json 2>/dev/null |
                jq -r --arg cur "$cur" '.[].mount | select(startswith($cur))' 2>/dev/null)
            ;;
    esac
}

# Completion for `procy [--org ORG] [--profile NAME] [--host HOST] <command> [args]`.
_procy_main_completion() {
    local cur prev i cmd_index=0 org="" profile=""
    COMPREPLY=()
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD - 1]:-}"
    local commands="login logout whoami orgs org help version clients ssh rdp scp rsync sshfs forward connect service tunnel mount unmount mounts status metadata credentials"

    # Find the command word, skipping the global options and their values.
    i=1
    while [ "$i" -lt "${COMP_CWORD}" ]; do
        case "${COMP_WORDS[i]}" in
            --org) org="${COMP_WORDS[i + 1]:-}"; i=$((i + 2)); continue ;;
            --profile) profile="${COMP_WORDS[i + 1]:-}"; i=$((i + 2)); continue ;;
            --host) i=$((i + 2)); continue ;;
            --org=*) org="${COMP_WORDS[i]#--org=}" ;;
            --profile=*) profile="${COMP_WORDS[i]#--profile=}" ;;
            -*) ;;
            *) cmd_index=$i; break ;;
        esac
        i=$((i + 1))
    done

    if [ "$cmd_index" -eq 0 ]; then
        # shellcheck disable=SC2207 # names contain no whitespace
        case "$prev" in
            --org) COMPREPLY=($(compgen -W "$(_procy_get_orgs)" -- "$cur")) ;;
            --profile) COMPREPLY=($(compgen -W "$(_procy_get_profiles)" -- "$cur")) ;;
            --host) ;;
            *)
                if [[ "$cur" == -* ]]; then
                    COMPREPLY=($(compgen -W "--org --profile --host --help --version" -- "$cur"))
                else
                    COMPREPLY=($(compgen -W "$commands" -- "$cur"))
                fi
                ;;
        esac
        return 0
    fi

    local cmd="${COMP_WORDS[cmd_index]}"
    local pos=$((COMP_CWORD - cmd_index))
    # shellcheck disable=SC2207 # names contain no whitespace
    case "$cmd" in
        help) [ "$pos" -eq 1 ] && COMPREPLY=($(compgen -W "$commands" -- "$cur")) ;;
        org)
            if [ "$pos" -eq 1 ]; then
                COMPREPLY=($(compgen -W "use show" -- "$cur"))
            elif [ "$pos" -eq 2 ] && [ "${COMP_WORDS[cmd_index + 1]}" == use ]; then
                COMPREPLY=($(compgen -W "$(_procy_get_orgs)" -- "$cur"))
            fi
            ;;
        login) COMPREPLY=($(compgen -W "--host --lifetime --no-browser" -- "$cur")) ;;
        orgs) COMPREPLY=($(compgen -W "--json" -- "$cur")) ;;
        status) COMPREPLY=($(compgen -W "--switches" -- "$cur")) ;;
        service) [ "$pos" -eq 1 ] && COMPREPLY=($(compgen -W "status start stop restart logs install update uninstall" -- "$cur")) ;;
        ssh|rdp|scp|rsync|sshfs|forward|connect|tunnel|mount|unmount|mounts|metadata|credentials)
            # The procy-<cmd> completion, on the words from the command on.
            local COMP_WORDS=("procy-${cmd}" "${COMP_WORDS[@]:cmd_index + 1}")
            local COMP_CWORD=$pos
            local _PROCY_COMP_ORG="$org" _PROCY_COMP_PROFILE="$profile"
            _procy_completion
            ;;
    esac
    return 0
}
complete -F _procy_main_completion procy procy.sh

complete -F _procy_completion \
    procy-ssh procy-rdp procy-scp procy-rsync procy-sshfs procy-tunnel procy-mount procy-unmount procy-mounts \
    procy-metadata procy-credentials \
    rport-ssh rport-scp rport-rsync rport-sshfs rport-tunnel rport-metadata
