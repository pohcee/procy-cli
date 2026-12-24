#!/bin/bash

# This script is not meant to be executed directly.
# It has the functions of the commands when they were in Bash (until 1.9.0), for scripts that source it. The commands
# don't use it any more (see procy-run.sh), and it isn't changed any more.

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
    if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
        cat <<EOF
Usage: $0
  Shared helper library for the procy-* scripts.
  This file is meant to be sourced by other scripts, not executed directly.
EOF
        exit 0
    fi
    echo "This script should be sourced, not executed. Use -h or --help for details." >&2
    exit 1
fi

# Make `set -e` apply inside command substitutions too, so a `fail` in a helper
# called as $(func) stops the script instead of continuing with empty output. Bash before 4.4 (macOS has 3.2) can't,
# and set -e is off in a function called with && or ||: where going on would do harm, `|| exit 1` says it again.
shopt -s inherit_errexit 2>/dev/null || true

# --- Configuration ---

# Every PROCY_* setting falls back to its legacy RPORT_* name when unset or empty, so shells, CI runners and
# release tooling that still export RPORT_HOST / RPORT_CREDENTIALS keep working. PROCY_* wins when both are set.
# Add new settings to PROCY_ENV_NAMES (the suffix after PROCY_ / RPORT_).
PROCY_ENV_NAMES=(HOST CREDENTIALS)
procy_env_fallback() {
    local name new old
    for name in "${PROCY_ENV_NAMES[@]}"; do
        new="PROCY_${name}"
        old="RPORT_${name}"
        if [ -z "${!new:-}" ] && [ -n "${!old:-}" ]; then
            printf -v "${new}" '%s' "${!old}"
        fi
    done
}
procy_env_fallback

# --- Helper Functions ---

# A function to print error messages to stderr and exit.
fail() {
    printf >&2 "❌ Error: %s\n" "$1"
    exit 1
}

# fail_with STATUS MESSAGE: fail, with the exit status of procy connect (2 refused, 4 not encrypted to the device
# under PROCY_END_TO_END).
fail_with() {
    printf >&2 "❌ Error: %s\n" "$2"
    exit "$1"
}

# --- Credentials ---
#
# procy_require_env resolves the credentials once per command, first match wins:
#   1. PROCY_CREDENTIALS (legacy RPORT_CREDENTIALS): an API user and token or password, HTTP basic, with PROCY_HOST.
#   2. PROCY_TOKEN: a bearer token, with PROCY_HOST.
#   3. PROCY_PROFILE (procy --profile NAME): a [NAME] section of ~/.config/procy/credentials (host=, credentials=).
#   4. The session stored by `procy login` (~/.config/procy/session.json), in the organization PROCY_ORG
#      (procy --org ORG, by id or name), else the default organization (procy org use ORG).
# procy --host HOST sets PROCY_HOST_ARG, which wins over PROCY_HOST and a profile's host.
#
# The resolved credentials live in shell variables only (never exported, never on a command line): curl reads
# them from a config file on a file descriptor (procy_curl).
PROCY_AUTH_TYPE=""        # basic | bearer
PROCY_AUTH_SECRET=""      # user:password (basic) or the token (bearer)
PROCY_AUTH_SOURCE=""      # credentials | token | profile | session
PROCY_AUTH_ORG=""         # session: the organization id the token is for
PROCY_AUTH_ORG_EXPLICIT=0 # session: 1 when the organization came from PROCY_ORG / --org
# Re-mint a cached organization token when it has less than this many seconds left.
PROCY_TOKEN_MIN_SECONDS=300
# The server's longest token lifetime (bearer.DefaultMaxTokenLifetime, 90 days).
PROCY_TOKEN_MAX_SECONDS=7776000

procy_config_dir() {
    printf '%s/procy' "${XDG_CONFIG_HOME:-${HOME}/.config}"
}
procy_session_file() {
    printf '%s/session.json' "$(procy_config_dir)"
}
procy_credentials_file() {
    printf '%s/credentials' "$(procy_config_dir)"
}

procy_now() {
    date +%s
}

# The API base URL of a host.
procy_api_root() {
    printf 'https://%s/api/v1' "$1"
}

# Quote a value for a curl config file ("..." with \ and " escaped).
procy_curl_quote() {
    local s="${1//\\/\\\\}"
    s="${s//\"/\\\"}"
    printf '"%s"' "$s"
}

# The curl config for an auth type (basic | bearer | none) and secret. PROCY_CURL_IPV4=1: connect over IPv4 only.
procy_curl_config() {
    local auth_type="$1" secret="$2"
    printf 'user-agent = "procy-cli"\n'
    [ -n "${PROCY_CURL_IPV4:-}" ] && printf 'ipv4\n'
    case "$auth_type" in
        basic) printf 'user = %s\n' "$(procy_curl_quote "$secret")" ;;
        bearer) printf 'header = %s\n' "$(procy_curl_quote "Authorization: Bearer ${secret}")" ;;
    esac
}

# Tell the user something while a command goes on. procy-ssh holds back procy-tunnel's stderr until it has finished,
# so it passes a file descriptor for these messages in PROCY_NOTICE_FD.
procy_notice() {
    local fd
    fd="$(procy_uint "${PROCY_NOTICE_FD:-}" 2 2 255)"
    { : >&"$fd"; } 2>/dev/null || fd=2 # not open here
    printf 'procy: %s\n' "$1" >&"$fd"
}

# Whether a curl exit status is a passing network failure (not e.g. 60, a certificate that isn't trusted).
procy_curl_transient() {
    case "$1" in
        5|6|7|16|18|28|35|52|55|56|92) return 0 ;;
        *) return 1 ;;
    esac
}

# Whether an HTTP status is a passing failure of the server. 401, 403, 423 and 429 never are: the server counts
# failed attempts and bans the address.
procy_http_transient() {
    case "$1" in
        408|500|502|503|504) return 0 ;;
        *) return 1 ;;
    esac
}

# Wait before try TRY + 1: 0.5, 1, 2, 4 s and up to half of that more at random.
procy_retry_pause() {
    local ms=$((500 << ($1 - 1))) random
    random="$(od -An -N2 -tu2 /dev/urandom 2>/dev/null | tr -d '[:space:]')" || true
    ms=$((ms + $(procy_uint "$random" "$RANDOM") % (ms / 2)))
    sleep "$(printf '%d.%03d' $((ms / 1000)) $((ms % 1000)))" 2>/dev/null || sleep 1 # a sleep without fractions
}

# A GET is tried up to PROCY_CURL_TRIES times (default and most: 4). No new try starts after PROCY_CURL_SECONDS.
PROCY_CURL_SECONDS=20

# procy_curl METHOD URL AUTH_TYPE SECRET [JSON_BODY]
# One HTTP request. Prints the response body, a newline and the HTTP status code. Without a complete answer it prints
# no body and the status 000, and returns curl's exit status.
# A GET that fails in passing is repeated, and says so on stderr. Other methods are sent once: the server may have
# done what they ask although its answer got lost.
procy_curl() {
    local method="$1" url="$2" host tries=1 try=1 started="$SECONDS" left response code rc why
    host="${url#https://}"
    host="${host%%/*}"
    [ "$method" == GET ] && tries="$(procy_uint "${PROCY_CURL_TRIES:-}" 4 1 4)"
    while :; do
        left=$((PROCY_CURL_SECONDS - (SECONDS - started)))
        rc=0
        response="$(procy_curl_once "$left" "$@")" || rc=$?
        if [ "$rc" -ne 0 ]; then
            procy_curl_transient "$rc" || break
            why="no answer from ${host} (curl error ${rc})"
        else
            code="${response: -3}"
            procy_http_transient "$code" || break
            why="${host} answered HTTP ${code}"
        fi
        [ "$try" -ge "$tries" ] && break
        [ $((SECONDS - started)) -ge "$PROCY_CURL_SECONDS" ] && break
        procy_notice "${why}; trying again ($((try + 1)) of ${tries})..."
        procy_retry_pause "$try"
        try=$((try + 1))
    done
    if [ "$rc" -ne 0 ]; then
        printf '\n000'
        return "$rc"
    fi
    printf '%s' "$response"
}

# procy_curl_once SECONDS_LEFT METHOD URL AUTH_TYPE SECRET [JSON_BODY]: one try of procy_curl. The credentials reach
# curl through a config file on a file descriptor (-K <(...), printf is a shell builtin) and the body through stdin,
# so neither shows in the process list.
procy_curl_once() {
    local left="$1" method="$2" url="$3" auth_type="$4" secret="$5"
    [ "$left" -lt 3 ] && left=3
    local -a limits
    limits=(--connect-timeout $((left < 10 ? left : 10)))
    if [ "$method" == GET ]; then
        # give up when nothing arrives for 12 s; a long answer over a slow connection may take its time
        limits+=(--speed-limit 1 --speed-time $((left < 12 ? left : 12)))
    else
        limits+=(--max-time 60)
    fi
    if [ $# -ge 6 ]; then
        curl -s -X "$method" -w "\n%{http_code}" "${limits[@]}" -K <(procy_curl_config "$auth_type" "$secret") \
            -H "Content-Type: application/json" --data-binary @- "$url" <<<"$6"
    else
        curl -s -X "$method" -w "\n%{http_code}" "${limits[@]}" -K <(procy_curl_config "$auth_type" "$secret") "$url"
    fi
}

# The message of an API error body: {"errors":[{"code","title","detail"}]} or the older {"error":{"text"}}.
procy_error_text() {
    jq -r '(.errors[0]? | .title // .detail // .code) // .error.text // .error // .' <<<"$1" 2>/dev/null || printf '%s' "$1"
}
# The error code of an API error body (authorization_pending, ...).
procy_error_code() {
    jq -r '(.errors[0]?.code) // .error.code // .error // empty' <<<"$1" 2>/dev/null || true
}

# Check the required settings, resolve the credentials and set PROCY_URL_ROOT, the API base URL.
procy_require_env() {
    procy_resolve_credentials
    readonly PROCY_URL_ROOT="https://${PROCY_HOST}/api/v1"
}

procy_resolve_credentials() {
    local host_arg="${PROCY_HOST_ARG:-}"
    PROCY_AUTH_ORG=""
    PROCY_AUTH_ORG_EXPLICIT=0
    if [ -n "${PROCY_CREDENTIALS:-}" ] || [ -n "${PROCY_TOKEN:-}" ]; then
        local name=PROCY_CREDENTIALS
        [ -z "${PROCY_CREDENTIALS:-}" ] && name=PROCY_TOKEN
        procy_check_unused_selectors "$name"
        PROCY_HOST="${host_arg:-${PROCY_HOST:-}}"
        [ -z "${PROCY_HOST}" ] && fail "PROCY_HOST environment variable not set (legacy name: RPORT_HOST)."
        if [ "$name" == PROCY_CREDENTIALS ]; then
            PROCY_AUTH_TYPE=basic PROCY_AUTH_SECRET="${PROCY_CREDENTIALS}" PROCY_AUTH_SOURCE=credentials
        else
            PROCY_AUTH_TYPE=bearer PROCY_AUTH_SECRET="${PROCY_TOKEN}" PROCY_AUTH_SOURCE=token
        fi
        return 0
    fi
    if [ -n "${PROCY_PROFILE:-}" ]; then
        [ -n "${PROCY_ORG:-}" ] && fail "--org / PROCY_ORG needs a session (procy login): profile '${PROCY_PROFILE}' is an API token bound to one organization."
        procy_load_profile "${PROCY_PROFILE}"
        PROCY_HOST="${host_arg:-${PROCY_PROFILE_HOST:-${PROCY_HOST:-}}}"
        [ -z "${PROCY_HOST}" ] && fail "Profile '${PROCY_PROFILE}' has no host= and PROCY_HOST is not set."
        PROCY_AUTH_TYPE=basic PROCY_AUTH_SECRET="${PROCY_PROFILE_CREDENTIALS}" PROCY_AUTH_SOURCE=profile
        return 0
    fi
    if [ -f "$(procy_session_file)" ]; then
        procy_session_use
        return 0
    fi
    [ -z "${host_arg:-${PROCY_HOST:-}}" ] && fail "PROCY_HOST environment variable not set (legacy name: RPORT_HOST). Sign in with 'procy login --host HOST', or set PROCY_HOST and PROCY_CREDENTIALS."
    fail "PROCY_CREDENTIALS environment variable not set (legacy name: RPORT_CREDENTIALS). Sign in with 'procy login', or set PROCY_CREDENTIALS, PROCY_TOKEN or PROCY_PROFILE."
}

# An API token is bound to one organization and one set of credentials: a profile or an organization asked for
# as well would silently be ignored, so a profile is reported and an organization refused (it could pick a
# different device of the same name).
procy_check_unused_selectors() {
    local name="$1"
    [ -n "${PROCY_ORG:-}" ] && fail "--org / PROCY_ORG needs a session (procy login): ${name} is an API token bound to one organization. Unset ${name} to use the session."
    if [ -n "${PROCY_PROFILE:-}" ]; then
        printf >&2 "procy: %s is set, so it is used instead of profile '%s'.\n" "$name" "${PROCY_PROFILE}"
    fi
    return 0
}

# Read profile NAME from the credentials file (INI: [name] host=..., credentials=user:token) into
# PROCY_PROFILE_HOST and PROCY_PROFILE_CREDENTIALS.
procy_load_profile() {
    local profile="$1" file
    file="$(procy_credentials_file)"
    [ -f "$file" ] || fail "Profile '${profile}': no credentials file ${file}."
    if [ -n "$(find "$file" -prune \( -perm -004 -o -perm -040 \) 2>/dev/null)" ]; then
        printf >&2 "procy: warning: %s is readable by other users; run: chmod 600 %s\n" "$file" "$file"
    fi
    PROCY_PROFILE_HOST=""
    PROCY_PROFILE_CREDENTIALS=""
    local line section="" found=0 key value
    while IFS= read -r line || [ -n "$line" ]; do
        line="${line%$'\r'}"
        # trim
        line="${line#"${line%%[![:space:]]*}"}"
        line="${line%"${line##*[![:space:]]}"}"
        case "$line" in
            ''|'#'*|';'*) continue ;;
            '['*']')
                section="${line#[}"
                section="${section%]}"
                section="${section#"${section%%[![:space:]]*}"}"
                section="${section%"${section##*[![:space:]]}"}"
                [ "$section" == "$profile" ] && found=1
                continue
                ;;
        esac
        [ "$section" == "$profile" ] || continue
        [[ "$line" == *=* ]] || continue
        key="${line%%=*}"
        value="${line#*=}"
        key="${key%"${key##*[![:space:]]}"}"
        value="${value#"${value%%[![:space:]]*}"}"
        case "$key" in
            host) PROCY_PROFILE_HOST="$value" ;;
            credentials) PROCY_PROFILE_CREDENTIALS="$value" ;;
        esac
    done <"$file"
    [ "$found" -eq 1 ] || fail "Profile '${profile}' not found in ${file}."
    [ -n "${PROCY_PROFILE_CREDENTIALS}" ] || fail "Profile '${profile}' in ${file} has no credentials=."
    return 0
}

# The names of the profiles in the credentials file, one per line.
procy_profile_names() {
    local file
    file="$(procy_credentials_file)"
    [ -f "$file" ] || return 0
    sed -n 's/^[[:space:]]*\[[[:space:]]*\([^]]*[^][:space:]]\)[[:space:]]*\][[:space:]]*$/\1/p' "$file"
}

# procy_uint VALUE DEFAULT [MIN MAX]: VALUE if it is a plain decimal integer (clamped to MIN..MAX), else DEFAULT.
# Every number that comes from the server or a file goes through it before $(( )) or [[ -lt ]], which would
# evaluate an expression such as a[$(cmd)].
procy_uint() {
    local v="$1" min="${3:-}" max="${4:-}"
    [[ "$v" =~ ^[0-9]{1,15}$ ]] || v="$2"
    v=$((10#$v))
    [ -n "$min" ] && [ "$v" -lt "$min" ] && v="$min"
    [ -n "$max" ] && [ "$v" -gt "$max" ] && v="$max"
    printf '%s' "$v"
}

# Strip control characters (terminal escapes) from server text before it is printed.
procy_printable() {
    printf '%s' "$1" | LC_ALL=C tr -d '\000-\037\177'
}

# --- Session (procy login) ---
#
# session.json (0600, in a 0700 directory):
#   {"version": 1, "host", "username", "token", "organization" (the session token's organization id),
#    "expires" (epoch seconds), "expires_at" (as the server sent it), "default_organization" (id),
#    "organizations": [{"id", "name"}] (cached GET /me/organizations),
#    "org_tokens": {"<org id>": {"token", "expires"}} (minted with POST /me/organization)}

procy_session_read() {
    local file
    file="$(procy_session_file)"
    [ -f "$file" ] || fail "Not signed in: run 'procy login'."
    local s
    s="$(cat "$file")"
    jq -e '.token and .host' >/dev/null 2>&1 <<<"$s" || fail "The session file ${file} is unreadable: run 'procy login' again."
    printf '%s' "$s"
}

# Write the session JSON atomically, 0600 in a 0700 directory.
procy_session_write() {
    local dir file tmp
    dir="$(procy_config_dir)"
    file="$(procy_session_file)"
    (umask 077 && mkdir -p "$dir") || fail "Cannot create ${dir}."
    chmod 700 "$dir"
    tmp="$(umask 077 && mktemp "${dir}/.session.XXXXXX")" || fail "Cannot write in ${dir}."
    if ! printf '%s\n' "$1" >"$tmp" || ! chmod 600 "$tmp" || ! mv -f "$tmp" "$file"; then
        rm -f "$tmp"
        fail "Cannot write ${file}."
    fi
}

# procy_session_locked CMD [args...]: run CMD holding the session lock (flock on .session.lock in the config
# directory), so concurrent procy commands don't lose each other's changes. Without flock(1) CMD runs unlocked.
procy_session_locked() {
    local dir
    dir="$(procy_config_dir)"
    (umask 077 && mkdir -p "$dir") || fail "Cannot create ${dir}."
    if ! command -v flock >/dev/null 2>&1; then
        "$@"
        return
    fi
    (
        flock -w 10 9 || printf >&2 "procy: warning: could not lock %s; going on without the lock.\n" "${dir}/.session.lock"
        "$@"
    ) 9>>"${dir}/.session.lock"
}

# procy_session_update JQ_FILTER [jq args...]: transform the stored session (read-modify-write under the lock).
procy_session_update() {
    procy_session_locked procy_session_update_unlocked "$@"
}
procy_session_update_unlocked() {
    local filter="$1"
    shift
    local s
    s="$(procy_session_read)"
    s="$(jq -c "$@" "$filter" <<<"$s")" || fail "Cannot update the session."
    procy_session_write "$s"
}

# The session's expiry in epoch seconds (0 when missing or not a number).
procy_session_expires() {
    procy_uint "$(procy_session_get .expires)" 0
}

procy_session_get() {
    procy_session_read | jq -r "$1 // empty"
}

# Use the stored session: sets PROCY_HOST and the credentials for PROCY_ORG, else the default organization.
procy_session_use() {
    local host
    host="$(procy_session_get .host)"
    if [ -n "${PROCY_HOST_ARG:-}" ] && [ "${PROCY_HOST_ARG}" != "$host" ]; then
        fail "Signed in to ${host}, not ${PROCY_HOST_ARG}: run 'procy login --host ${PROCY_HOST_ARG}'."
    fi
    PROCY_HOST="$host"
    PROCY_AUTH_SOURCE=session
    PROCY_AUTH_TYPE=bearer
    procy_session_check_expiry
    local org
    if [ -n "${PROCY_ORG:-}" ]; then
        org="$(procy_session_resolve_org "${PROCY_ORG}")"
        PROCY_AUTH_ORG_EXPLICIT=1
    else
        org="$(procy_session_get '.default_organization // .organization')"
    fi
    procy_session_select_org "$org"
}

procy_session_check_expiry() {
    local expires
    expires="$(procy_session_expires)"
    if [ "$expires" -le "$(($(procy_now) + 60))" ]; then
        fail "Your session for $(procy_session_get .host) has expired: run 'procy login'."
    fi
    return 0
}

# Switch the credentials to organization ORG_ID (the session token's own, or a minted organization token).
procy_session_select_org() {
    local org="$1" token
    if [ -z "$org" ] || [ "$org" == "$(procy_session_get .organization)" ]; then
        token="$(procy_session_get .token)"
        org="$(procy_session_get .organization)"
    else
        token="$(procy_session_org_token "$org")"
    fi
    PROCY_AUTH_SECRET="$token"
    PROCY_AUTH_ORG="$org"
}

# procy_session_org_token ORG_ID: a token for an organization, cached in the session until it has less than
# PROCY_TOKEN_MIN_SECONDS left, else minted with POST /me/organization for the rest of the session's lifetime.
procy_session_org_token() {
    local org="$1" now cached
    now="$(procy_now)"
    cached="$(procy_session_cached_org_token "$org")"
    if [ -n "$cached" ]; then
        printf '%s' "$cached"
        return 0
    fi
    local lifetime
    lifetime=$(($(procy_session_expires) - now))
    [ "$lifetime" -gt "$PROCY_TOKEN_MAX_SECONDS" ] && lifetime="$PROCY_TOKEN_MAX_SECONDS"
    [ "$lifetime" -lt 60 ] && fail "Your session for $(procy_session_get .host) has expired: run 'procy login'."
    local token
    token="$(procy_session_mint_org_token "$org" "$lifetime")" || exit 1
    procy_session_cache_org_token "$org" "$token" "$((now + lifetime))"
    printf '%s' "$token"
}

# A cached token for ORG_ID with more than PROCY_TOKEN_MIN_SECONDS left, or nothing.
procy_session_cached_org_token() {
    local now
    now="$(procy_now)"
    procy_session_read | jq -r --arg o "$1" --argjson min "$((now + PROCY_TOKEN_MIN_SECONDS))" \
        '.org_tokens[$o] // empty | select((.expires | type) == "number" and .expires > $min) | .token | strings'
}

# procy_session_cache_org_token ORG_ID TOKEN EXPIRES
procy_session_cache_org_token() {
    # shellcheck disable=SC2016 # a jq filter: $o is a jq variable
    # the token reaches jq through its environment, not its command line
    PROCY_JQ_TOKEN="$2" procy_session_update '.org_tokens[$o] = {token: $ENV.PROCY_JQ_TOKEN, expires: $e}' \
        --arg o "$1" --argjson e "$(procy_uint "$3" 0)"
}

# procy_session_mint_org_token ORG_ID [LIFETIME] [soft]: a new token for an organization (not cached). Without
# LIFETIME the server's default (short) lifetime. With "soft", prints the reason and returns 3 when there is no token
# (no membership, sign-in policy, no answer), unless no other request would work either.
procy_session_mint_org_token() {
    local org="$1" lifetime="${2:-}" soft="${3:-}"
    local host session_token query=""
    host="$(procy_session_get .host)"
    session_token="$(procy_session_get .token)"
    [ -n "$lifetime" ] && query="?token-lifetime=$(procy_uint "$lifetime" 0)"
    local response code body rc=0
    response="$(procy_curl POST "$(procy_api_root "$host")/me/organization${query}" bearer "$session_token" \
        "$(jq -nc --arg o "$org" '{organization: $o}')")" || rc=$?
    if [ "$rc" -ne 0 ]; then
        [ -n "$soft" ] && { printf 'no answer, curl error %s' "$rc"; return 3; }
        fail "Cannot reach ${host} (curl error ${rc})."
    fi
    code="$(procy_uint "$(tail -n1 <<<"$response")" 0)"
    body="$(sed '$ d' <<<"$response")"
    case "$code" in
        401) fail "Your session for ${host} has expired or was revoked: run 'procy login'." ;;
        423|429) procy_fail_banned "$code" ;;
    esac
    local token reason
    token="$(jq -r '(.data // .).token // empty | strings' <<<"$body" 2>/dev/null || true)"
    if [[ "$code" -lt 200 || "$code" -ge 300 || -z "$token" ]]; then
        reason="HTTP ${code} - $(procy_printable "$(procy_error_text "$body")")"
        [ -n "$soft" ] && { printf '%s' "$reason"; return 3; }
        fail "Cannot use organization ${org}: ${reason}"
    fi
    printf '%s' "$token"
}

# The organizations of the signed-in login as JSON [{"id","name"}], from GET /me/organizations (cached in the
# session). A server without organizations (404) has just the session's own.
procy_session_fetch_orgs() {
    local host token response code body orgs
    host="$(procy_session_get .host)"
    token="$(procy_session_get .token)"
    response="$(procy_curl GET "$(procy_api_root "$host")/me/organizations" bearer "$token")" ||
        fail "Cannot reach ${host} (curl error $?)."
    code="$(procy_uint "$(tail -n1 <<<"$response")" 0)"
    body="$(sed '$ d' <<<"$response")"
    case "$code" in
        401) fail "Your session for ${host} has expired or was revoked: run 'procy login'." ;;
        423|429) procy_fail_banned "$code" ;;
        404) orgs="$(procy_session_read | jq -c '[{id: .organization, name: .organization}]')" ;;
        2??) orgs="$(jq -c '[(.data // [])[] | {id, name}]' <<<"$body" 2>/dev/null)" || fail "Unexpected answer from ${host} for /me/organizations." ;;
        *) fail "Cannot list your organizations: HTTP ${code} - $(procy_printable "$(procy_error_text "$body")")" ;;
    esac
    # shellcheck disable=SC2016 # a jq filter: $o is a jq variable
    procy_session_update '.organizations = $orgs' --argjson orgs "$orgs"
    printf '%s' "$orgs"
}

# The cached organization list, fetched when there is none.
procy_session_orgs() {
    local orgs
    orgs="$(procy_session_read | jq -c '.organizations // empty')"
    if [ -z "$orgs" ]; then
        orgs="$(procy_session_fetch_orgs)" || exit 1
    fi
    printf '%s' "$orgs"
}

# The id of organization VALUE (an id or a name) in ORGS_JSON, or nothing.
procy_match_org() {
    jq -r --arg v "$1" '
        (map(select(.id == $v)) | if length == 1 then .[0].id else empty end)
        // (map(select(.name == $v)) | if length == 1 then .[0].id else empty end)
        // (map(select((.name // "" | ascii_downcase) == ($v | ascii_downcase))) | if length == 1 then .[0].id else empty end)
        // empty' <<<"$2"
}

# Resolve an organization id or name to its id (cached list first, then a fresh one).
procy_session_resolve_org() {
    local value="$1" id orgs
    orgs="$(procy_session_orgs)" || exit 1
    id="$(procy_match_org "$value" "$orgs")"
    if [ -z "$id" ]; then
        orgs="$(procy_session_fetch_orgs)" || exit 1
        id="$(procy_match_org "$value" "$orgs")"
    fi
    [ -z "$id" ] && fail "You are not a member of an organization '${value}' ('procy orgs' lists yours)."
    printf '%s' "$id"
}

# The display name of organization ORG_ID from the cached list ("name (id)", or just the id).
procy_org_label() {
    local org="$1"
    procy_session_read | jq -r --arg o "$org" \
        '(.organizations // [] | map(select(.id == $o)) | .[0].name) as $n | if $n and $n != $o then "\($n) (\($o))" else $o end'
}

# Revoke a bearer token (DELETE /logout). Best effort: returns 1 when the server did not confirm.
procy_revoke_token() {
    local host="$1" token="$2" code
    code="$(procy_uint "$(procy_curl DELETE "$(procy_api_root "$host")/logout" bearer "$token" | tail -n1)" 0)"
    [[ "$code" -ge 200 && "$code" -lt 300 ]]
}

# --- API ---

# A function to URL-encode a string for use in query parameters.
urlencode() {
    echo -n "$1" | jq -sRr @uri
}

# 429: too many requests. 423: too many failed sign-ins from this address.
procy_fail_banned() {
    fail "Rate limited / temporarily banned (HTTP $1). Wait before retrying."
}

# Fail immediately on HTTP codes where retrying or falling back can't help.
# Each failed attempt counts toward the server's brute-force ban, so callers
# must not issue further requests after a 401, 423 or 429.
procy_check_fatal_status() {
    local http_code="$1"
    case "$http_code" in
        401)
            case "${PROCY_AUTH_SOURCE:-credentials}" in
                credentials) fail "Authentication failed (HTTP 401). Check PROCY_CREDENTIALS." ;;
                token) fail "Authentication failed (HTTP 401). Check PROCY_TOKEN." ;;
                profile) fail "Authentication failed (HTTP 401). Check the credentials of profile '${PROCY_PROFILE:-}' in $(procy_credentials_file)." ;;
                session)
                    if [ -n "${PROCY_AUTH_ORG}" ] && [ "${PROCY_AUTH_ORG}" != "$(procy_session_get .organization)" ]; then
                        # a revoked organization token: forget it, the next command mints a new one
                        # shellcheck disable=SC2016 # a jq filter: $o is a jq variable
                        procy_session_update 'del(.org_tokens[$o])' --arg o "${PROCY_AUTH_ORG}"
                        fail "Authentication failed (HTTP 401) in organization ${PROCY_AUTH_ORG}: its token was revoked; run the command again, or 'procy login'."
                    fi
                    fail "Authentication failed (HTTP 401): your session expired or was revoked. Run 'procy login'."
                    ;;
            esac
            ;;
        423|429) procy_fail_banned "$http_code" ;;
    esac
}

# A function to make authenticated API calls to the Procy server.
# Returns the response body. On HTTP errors, prints error details and fails.
procy_api() {
    local method="$1"
    local endpoint="$2"
    local response
    response=$(procy_curl "$method" "${PROCY_URL_ROOT}${endpoint}" "${PROCY_AUTH_TYPE}" "${PROCY_AUTH_SECRET}") ||
        fail "Cannot reach ${PROCY_HOST} (curl error $?)."
    local http_code
    http_code=$(procy_uint "$(tail -n1 <<<"$response")" 0)
    local body
    body=$(sed '$ d' <<<"$response")
    procy_check_fatal_status "$http_code"
    if [[ "$http_code" -lt 200 || "$http_code" -ge 300 ]]; then
        local err_msg
        err_msg=$(procy_printable "$(procy_error_text "$body")")
        fail "API request failed for ${endpoint}: HTTP ${http_code} - ${err_msg}"
    fi
    echo "$body"
}

# A function to make authenticated API calls to the Procy server without failing on errors
# (except 401/423/429, see procy_check_fatal_status).
# Returns both the HTTP status code and response body separated by newline.
# First line: HTTP status code
# Remaining lines: response body
procy_api_raw() {
    local method="$1"
    local endpoint="$2"
    local response
    response=$(procy_curl "$method" "${PROCY_URL_ROOT}${endpoint}" "${PROCY_AUTH_TYPE}" "${PROCY_AUTH_SECRET}") ||
        fail "Cannot reach ${PROCY_HOST} (curl error $?)."
    procy_check_fatal_status "$(procy_uint "$(tail -n1 <<<"$response")" 0)"
    echo "$response"
}

# procy_route_missing HTTP_CODE BODY: whether the answer means that the server doesn't have the route (an older
# server). The API's own errors, such as a 404 for an unknown client, have a JSON body with "errors"; the 404 for an
# unknown route has not. A server with CORS settings answers 405 for it.
procy_route_missing() {
    case "$1" in
        404) ! jq -e '.errors | arrays' >/dev/null 2>&1 <<<"$2" ;;
        405) return 0 ;;
        *) return 1 ;;
    esac
}

# Fail with the server's message for an unsuccessful answer of procy_api_raw.
procy_fail_response() {
    local endpoint="$1" http_code="$2" body="$3"
    fail "API request failed for ${endpoint}: HTTP ${http_code} - $(procy_printable "$(procy_error_text "$body")")"
}

# procy_ports_refusal BODY DEVICE PORT [HOST]: for the answer to a tunnel request to HOST:PORT behind DEVICE that the
# organization's public ports or the device refuse, says why and what to do instead, and ends with status 2. Returns 1
# for any other answer. With PROCY_TUNNEL_FALLBACK=1 the tunnel was the way of procy ssh, rdp and the like on a server
# that can't connect through a sign-in: then procy forward can't help either.
procy_ports_refusal() {
    local body="$1" device port="$3" host="${4:-}" target
    device="$(printf '%q' "$(procy_printable "$2")")"
    case "$(procy_error_code "$body")" in
        ERR_CODE_PUBLIC_PORTS_OFF)
            if [ -n "${PROCY_TUNNEL_FALLBACK:-}" ]; then
                fail_with 2 "This Procy server can't connect through a sign-in, and public ports are off in your organization. Ask an administrator."
            fi
            target="$port"
            if [ -n "$host" ]; then
                host="$(procy_printable "$host")"
                target="${host}:${port}"
                [[ "$host" == *:* ]] && target="[${host}]:${port}"
                [[ "$target" =~ ^[][A-Za-z0-9.:_-]+$ ]] || target="$(printf '%q' "$target")"
                host=" ${port} $(printf '%q' "$host")"
            fi
            printf >&2 '❌ Error: Public ports are off in your organization. Use procy forward %s %s instead.\n' "$device" "$target"
            # A terminal and a remote desktop need no port. Not SSH for another port or host: it may be Windows.
            if [ "$port" == 22 ] && [ -z "$host" ]; then
                printf >&2 '(procy ssh %s connects without a port.)\n' "$device"
            elif [ "$port" == 3389 ]; then
                printf >&2 '(procy rdp %s%s connects without a port.)\n' "$device" "$host"
            fi
            exit 2
            ;;
        ERR_CODE_PUBLIC_PORTS_LIST_REQUIRED | ERR_CODE_PUBLIC_PORTS_LIST_TOO_WIDE | ERR_CODE_DEVICE_REFUSES_SERVER)
            fail_with 2 "$(procy_printable "$(procy_error_text "$body")")"
            ;;
    esac
    return 1
}

# Resolve an exact client name to its id in PROCY_CLIENT_ID. Call it in the script's own shell, not in $(...):
# with a session and no organization asked for, a client not found in the default organization is looked for in
# the login's other organizations. One match is used only when confirmed at a terminal (else the command stops and
# names the organization, to pass with --org); several are an error naming them.
procy_resolve_client() {
    local client_name="$1"
    local endpoint
    endpoint="/clients?filter%5Bname%5D=$(urlencode "${client_name}")"

    local clients_json count
    clients_json=$(procy_api "GET" "$endpoint")
    count="$(procy_uint "$(echo "${clients_json}" | jq -r '.data | length')" 0)"
    if [ "$count" -eq 1 ]; then
        PROCY_CLIENT_ID="$(echo "${clients_json}" | jq -r '.data[0].id')"
        return 0
    fi
    if [ "$count" -eq 0 ] && [ "${PROCY_AUTH_SOURCE}" == session ] && [ "${PROCY_AUTH_ORG_EXPLICIT}" -eq 0 ]; then
        procy_find_client_in_other_orgs "$client_name" "$endpoint" && return 0
    fi
    fail "Unable to find exact match for client: ${client_name}"
}

# Whether the user can be asked: stdin is a terminal and the controlling terminal can be opened (procy-ssh and
# friends capture procy-tunnel's stderr, so the question goes to /dev/tty).
procy_can_ask() {
    [ -t 0 ] && { : >/dev/tty; } 2>/dev/null
}

procy_find_client_in_other_orgs() {
    local client_name="$1" endpoint="$2"
    local orgs org token response code body minted rc not_searched=""
    local PROCY_CURL_TRIES="${PROCY_CURL_TRIES:-}"
    local -a match_orgs=() match_ids=() match_tokens=() match_minted=()
    # the caller's && turns set -e off in here, so failures are passed on by hand
    orgs="$(procy_session_fetch_orgs)" || exit 1
    while IFS= read -r org; do
        [ -z "$org" ] && continue
        [ "$org" == "${PROCY_AUTH_ORG}" ] && continue
        minted=""
        if [ "$org" == "$(procy_session_get .organization)" ]; then
            token="$(procy_session_get .token)"
        else
            token="$(procy_session_cached_org_token "$org")"
            if [ -z "$token" ]; then
                # short-lived (the server's default lifetime) and not cached unless this organization is chosen
                rc=0
                token="$(procy_session_mint_org_token "$org" "" soft)" || rc=$?
                if [ "$rc" -eq 3 ]; then
                    not_searched+="${not_searched:+, }$(procy_org_label "$org"): ${token}"
                    continue
                fi
                [ "$rc" -eq 0 ] || exit "$rc" # said already
                minted=1
            fi
        fi
        rc=0
        response="$(procy_curl GET "${PROCY_URL_ROOT}${endpoint}" bearer "$token")" || rc=$?
        if [ "$rc" -ne 0 ]; then
            not_searched+="${not_searched:+, }$(procy_org_label "$org"): no answer, curl error ${rc}"
            PROCY_CURL_TRIES=1 # the same server: don't wait as long again for every other organization
            continue
        fi
        code="$(procy_uint "$(tail -n1 <<<"$response")" 0)"
        body="$(sed '$ d' <<<"$response")"
        case "$code" in
            401|423|429) procy_check_fatal_status "$code" ;;
        esac
        if [[ "$code" -lt 200 || "$code" -ge 300 ]]; then
            not_searched+="${not_searched:+, }$(procy_org_label "$org"): HTTP ${code}"
            continue
        fi
        if [ "$(procy_uint "$(jq -r '.data | length' <<<"$body")" 0)" -eq 1 ]; then
            match_orgs+=("$org")
            match_ids+=("$(jq -r '.data[0].id' <<<"$body")")
            match_tokens+=("$token")
            match_minted+=("$minted")
        fi
    done < <(jq -r '.[].id' <<<"$orgs")

    local default_label
    default_label="$(procy_org_label "${PROCY_AUTH_ORG}")"
    [ -n "$not_searched" ] && not_searched=" Some organizations could not be searched (${not_searched})."
    case "${#match_orgs[@]}" in
        0)
            [ -z "$not_searched" ] && return 1
            fail "Client '${client_name}' is not in ${default_label}, and it may be in another organization.${not_searched} Try again, or choose one with --org ORG (or PROCY_ORG)."
            ;;
        1)
            local label answer=""
            label="$(procy_org_label "${match_orgs[0]}")"
            if ! procy_can_ask; then
                fail "Client '${client_name}' is not in ${default_label}; it is in ${label}. To use it, pass --org ${match_orgs[0]} (or PROCY_ORG=${match_orgs[0]}).${not_searched}"
            fi
            [ -n "$not_searched" ] && printf 'procy:%s\n' "$not_searched" >/dev/tty
            printf "procy: '%s' is not in %s; use the one in %s? [y/N] " "$client_name" "$default_label" "$label" >/dev/tty
            IFS= read -r answer </dev/tty || answer=""
            case "$answer" in
                y|Y|yes|YES|Yes) ;;
                *) fail "Not using '${client_name}' in ${label}. Pass --org to choose an organization." ;;
            esac
            if [ -n "${match_minted[0]}" ]; then
                # the chosen organization's search token is kept (the server's default lifetime: 10 minutes)
                procy_session_cache_org_token "${match_orgs[0]}" "${match_tokens[0]}" "$(($(procy_now) + 600))"
            fi
            PROCY_AUTH_SECRET="${match_tokens[0]}"
            PROCY_AUTH_ORG="${match_orgs[0]}"
            PROCY_CLIENT_ID="${match_ids[0]}"
            return 0
            ;;
        *)
            local labels="" o
            for o in "${match_orgs[@]}"; do labels+="${labels:+, }$(procy_org_label "$o")"; done
            fail "Client '${client_name}' is not in ${default_label}; it is in several organizations: ${labels}. Choose one with --org ORG (or PROCY_ORG).${not_searched}"
            ;;
    esac
}

# Resolve an exact client name to client id (prints it). Kept for callers that use it in $(...); there a
# cross-organization match can't switch the caller's credentials, so new code calls procy_resolve_client.
procy_get_client_id_by_name() {
    procy_resolve_client "$1"
    echo "${PROCY_CLIENT_ID}"
}

# Get all vault items metadata for a client.
procy_get_client_vault_items() {
    local client_id="$1"
    procy_api "GET" "/vault?filter%5Bclient_id%5D=${client_id}"
}

# Get a vault item id for a specific key and client.
procy_get_vault_item_id_by_key() {
    local client_id="$1"
    local key="$2"

    local vault_items_json
    vault_items_json=$(procy_get_client_vault_items "${client_id}") || exit 1

    echo "${vault_items_json}" | jq -r --arg key "${key}" '.data[]? | select(.key == $key) | .id' | head -n1
}

# Get vault value for a specific vault item id.
procy_get_vault_value_by_item_id() {
    local item_id="$1"
    local value_json
    value_json=$(procy_api "GET" "/vault/${item_id}") || exit 1
    echo "${value_json}" | jq -r '.data.value // ""'
}

# Get vault value for a specific client and key.
procy_get_client_vault_value_by_key() {
    local client_id="$1"
    local key="$2"

    local item_id
    item_id=$(procy_get_vault_item_id_by_key "${client_id}" "${key}") || exit 1
    [ -z "${item_id}" ] && fail "Client ${client_id}: Failed to look up '${key}' in vault."

    local value
    value=$(procy_get_vault_value_by_item_id "${item_id}") || exit 1
    [ -z "${value}" ] && fail "Client ${client_id}: Vault key '${key}' has no value."

    echo "${value}"
}

# procy_get_client_ssh_username CLIENT_ID CLIENT_NAME: the username for SSH to a client. The server picks it (the
# default SSH credential, else the ssh-user vault entry). Only when the server is too old for that, or the user may not
# ask it, the ssh-user vault entry is read here; every other failure stops the command.
procy_get_client_ssh_username() {
    local client_id="$1" client_name="$2"
    local endpoint="/clients/${client_id}/ssh-username"
    local response http_code body
    response=$(procy_api_raw "GET" "$endpoint") || exit 1
    http_code=$(procy_uint "$(tail -n1 <<<"$response")" 0)
    body=$(sed '$ d' <<<"$response")
    local username
    if [ "$http_code" -eq 403 ] || procy_route_missing "$http_code" "$body"; then
        username="$(procy_get_client_vault_value_by_key "${client_id}" "ssh-user")" || exit 1
        procy_check_ssh_username "$client_name" "$username"
        echo "$username"
        return
    fi
    [[ "$http_code" -ge 200 && "$http_code" -lt 300 ]] || procy_fail_response "$endpoint" "$http_code" "$body"

    username=$(jq -r '.data.username // ""' <<<"$body" 2>/dev/null) || fail "Unexpected answer from ${PROCY_HOST} for ${endpoint}."
    [ -z "$username" ] && fail "No SSH username is saved for client ${client_name}. Add an SSH credential to it in Procy."
    procy_check_ssh_username "$client_name" "$username"
    echo "$username"
}

# procy_check_ssh_username CLIENT_NAME USERNAME: fails unless USERNAME can be used for SSH, wherever it came from. It
# becomes a line of procy_ssh_via's output, part of "user|host|port", and an ssh or scp argument: so no leading -, no |
# and no control character (a newline among them).
procy_check_ssh_username() {
    [[ -z "$2" || "$2" == -* || "$2" == *"|"* || "$2" =~ [[:cntrl:]] ]] &&
        fail "Client ${1}: the SSH username '$(procy_printable "$2")' can't be used."
    return 0
}

# Build a JSON object of all vault key/value pairs for a client.
procy_get_client_metadata_json() {
    local client_id="$1"
    local vault_items_json
    vault_items_json=$(procy_get_client_vault_items "${client_id}") || exit 1

    local item_count
    item_count=$(echo "${vault_items_json}" | jq -r '.data | length')
    if [ "${item_count}" -eq 0 ]; then
        echo "{}"
        return 0
    fi

    local metadata_json='{}'
    local item_line
    while IFS= read -r item_line; do
        local item_id
        item_id=$(echo "${item_line}" | jq -r '.id')
        local item_key
        item_key=$(echo "${item_line}" | jq -r '.key')
        local item_value
        item_value=$(procy_get_vault_value_by_item_id "${item_id}") || exit 1

        metadata_json=$(jq -nc \
            --argjson obj "${metadata_json}" \
            --arg key "${item_key}" \
            --arg value "${item_value}" \
            '$obj + {($key): $value}')
    done < <(echo "${vault_items_json}" | jq -c '.data[]')

    echo "${metadata_json}"
}

# The version of this CLI, or nothing if package.json isn't next to this file.
procy_version() {
    sed -n 's/^ *"version": *"\([0-9A-Za-z.+-]*\)".*/\1/p' "${BASH_SOURCE[0]%/*}/package.json" 2>/dev/null | head -n 1 || true
}

# --- End Helper Functions ---
# --- Drives ---
#
# procy mount, unmount and mounts are done by the program procy-drive (drive/ in this repository). It is downloaded from
# the release of this version when a drive is mapped for the first time. PROCY_DRIVE_PROGRAM names another one.

PROCY_DRIVE_RELEASES="https://github.com/pohcee/procy-cli/releases"

# It has one place for all versions, as the drives that are mapped at sign-in are started from there.
procy_drive_path() {
    printf '%s' "${PROCY_DRIVE_PROGRAM:-${XDG_DATA_HOME:-${HOME}/.local/share}/procy/bin/procy-drive}"
}

# The name of this computer's build of the program ("linux-amd64"), for connections: Linux (64- and 32-bit) and
# macOS. Fails where there is none.
procy_go_system() {
    local os arch
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) fail "On Windows, use procy.exe. Install it in PowerShell: irm ${PROCY_DRIVE_RELEASES}/latest/download/install.ps1 | iex" ;;
    esac
    case "$os:$(uname -m)" in
        *:x86_64 | *:amd64) arch=amd64 ;;
        *:aarch64 | *:arm64) arch=arm64 ;;
        linux:armv6l | linux:armv7l | linux:armv8l | linux:arm) arch=arm ;;
        linux:i386 | linux:i486 | linux:i586 | linux:i686 | linux:x86) arch=386 ;;
        *) fail "There is no procy-drive for this computer ($(uname -m))." ;;
    esac
    printf '%s-%s' "$os" "$arch"
}

# The build for drives: Linux, 64-bit only.
procy_drive_system() {
    case "$(uname -s)" in
        Linux) ;;
        Darwin) fail "Drives work on Linux and Windows, not on macOS yet. procy sshfs may do instead." ;;
        *) fail "On Windows, drives need procy.exe. Install it in PowerShell: irm ${PROCY_DRIVE_RELEASES}/latest/download/install.ps1 | iex" ;;
    esac
    case "$(uname -m)" in
        x86_64 | amd64 | aarch64 | arm64) procy_go_system ;;
        *) fail "There is no procy-drive for this computer ($(uname -m)). Drives need 64-bit Linux." ;;
    esac
}

# Downloads the program, and puts it in its place only if it has the checksum of the release.
procy_drive_download() {
    local path="$1" version="$2" system="$3" file url dir want got
    file="procy-drive-${system}"
    url="${PROCY_DRIVE_RELEASES}/download/${version}"
    command -v curl >/dev/null || fail "'curl' is required but not installed. Please install it."
    echo "procy: downloading procy-drive ${version}..." >&2
    mkdir -p "${path%/*}"
    dir="$(mktemp -d "${path%/*}/.download.XXXXXX")"
    # shellcheck disable=SC2064 # the directory of now
    trap "rm -rf '${dir//\'/\'\\\'\'}'" EXIT
    local name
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
        fail "The download of procy-drive is damaged: its checksum isn't that of the release. Nothing was installed."
    fi
    chmod 755 "${dir}/${file}"
    mv -f "${dir}/${file}" "$path"
    rm -rf "$dir"
    trap - EXIT
}

# Runs procy-drive. Without it nothing can be mapped, so only mount needs the download.
procy_drive() {
    local path version
    path="$(procy_drive_path)"
    if [ ! -x "$path" ] && [ "$1" != mount ]; then
        case " $* " in
            " unmount "*) fail "No drives are mapped." ;;
            *" --json "*) echo "[]" ;;
            *) echo "No drives are mapped." ;;
        esac
        return 0
    fi
    if [ -z "${PROCY_DRIVE_PROGRAM:-}" ]; then
        version="$(procy_version)"
        if [ ! -x "$path" ] || { [ "$1" == mount ] && [ -n "$version" ] && [ "$("$path" version 2>/dev/null)" != "$version" ]; }; then
            [ -n "$version" ] || fail "package.json is missing next to procy-utils.sh, so the version of procy-drive isn't known."
            local system
            system="$(procy_drive_system)" || exit 1
            procy_drive_download "$path" "$version" "$system" || exit 1
        fi
    fi
    exec "$path" "$@"
}

# procy_go_program: the path of the program for connections (procy forward, connect and the commands built on them),
# downloaded from the release of this version if it isn't there or is another version. Fails where there is none.
procy_go_program() {
    local path version
    path="$(procy_drive_path)"
    if [ -z "${PROCY_DRIVE_PROGRAM:-}" ]; then
        version="$(procy_version)"
        [ -n "$version" ] || fail "package.json is missing next to procy-utils.sh, so the version of procy-drive isn't known."
        if [ ! -x "$path" ] || [ "$("$path" version 2>/dev/null)" != "$version" ]; then
            local system
            system="$(procy_go_system)" || exit 1
            procy_drive_download "$path" "$version" "$system" || exit 1
        fi
    fi
    [ -x "$path" ] || fail "${path} is not a program."
    printf '%s' "$path"
}

# Runs the program for connections.
procy_go() {
    local path
    path="$(procy_go_program)" || exit 1
    exec "$path" "$@"
}

# --- Connections for SSH ---
#
# procy ssh, scp, rsync and sshfs reach the device through `procy-drive connect --stdio` as SSH's ProxyCommand: no port
# is opened on the server. Only where that can't be (no program for this computer, or a server too old for it), they
# use a tunnel for this computer's address, as before, and say so. A refused connection is never tried another way.

# Whether connections must be encrypted to the device (PROCY_END_TO_END=1, the program's --end-to-end). The legacy
# name RPORT_END_TO_END counts when PROCY_END_TO_END is empty, as in the program (connect.EnvEndToEnd).
procy_end_to_end() {
    local v="${PROCY_END_TO_END:-${RPORT_END_TO_END:-}}"
    v="${v#"${v%%[![:space:]]*}"}"
    v="${v%"${v##*[![:space:]]}"}"
    v="$(printf '%s' "$v" | tr '[:upper:]' '[:lower:]')"
    case "$v" in
        "" | 0 | false | no) return 1 ;;
    esac
    return 0
}

# A word quoted for the shell that runs a ProxyCommand ('...'), with % doubled, as ssh expands %h and the like.
procy_proxy_quote() {
    local s="'${1//\'/\'\\\'\'}'"
    printf '%s' "${s//%/%%}"
}

# procy_proxy_command PROGRAM ORG SCHEME CLIENT_ID: the ProxyCommand for SSH to port 22 of a device. ORG is passed as
# --org when not empty (a device found in another organization of the session).
procy_proxy_command() {
    local program="$1" org="$2" scheme="$3" id="$4" command
    command="$(procy_proxy_quote "$program")"
    [ -n "$org" ] && command+=" --org $(procy_proxy_quote "$org")"
    command+=" connect --stdio --scheme ${scheme} -- $(procy_proxy_quote "$id") 22"
    printf '%s' "$command"
}

# procy_ssh_via DEVICE SCHEME: how SSH reaches a device (SCHEME: ssh, scp, rsync or sshfs, for the activity). Prints
# lines: "connect", the organization (or nothing), the SSH username, the host name for SSH, and the ProxyCommand;
# or "tunnel" and the organization, when the caller is to use procy-tunnel as before. Fails with the reason when the
# device can't be reached; run it in $(...).
procy_ssh_via() {
    local name="$1" scheme="$2" org="" program rc=0 why errors
    procy_require_env
    procy_resolve_client "$name"
    # The device may be in another organization of the session: the program, and procy-tunnel, must look there too.
    if [ "${PROCY_AUTH_SOURCE}" == session ] && [ -n "${PROCY_AUTH_ORG}" ] && [ "${PROCY_AUTH_ORG_EXPLICIT}" -eq 0 ] &&
        [ "${PROCY_AUTH_ORG}" != "$(procy_session_get '.default_organization // .organization')" ]; then
        org="${PROCY_AUTH_ORG}"
    fi
    errors="$(mktemp)"
    # shellcheck disable=SC2064 # the file of now
    trap "rm -f '${errors//\'/\'\\\'\'}'" EXIT

    program="$(procy_go_program 2>"$errors")" || rc=$?
    if [ "$rc" -ne 0 ]; then
        why="$(sed -n 's/^❌ Error: //p' "$errors" | tail -n1)"
        [ -n "$why" ] || why="$(tail -n1 "$errors")"
    elif [[ "$program" =~ [[:cntrl:]] ]]; then
        fail "The path of procy-drive has a control character: $(procy_printable "$program")."
    else
        # the program's own messages (such as that it was downloaded) are passed on
        grep -v '^$' "$errors" >&2 || true
        "$program" ${org:+--org "$org"} connect --check -- "${PROCY_CLIENT_ID}" 22 >/dev/null 2>"$errors" || rc=$?
        case "$rc" in
            0)
                local user
                user="$(procy_get_client_ssh_username "${PROCY_CLIENT_ID}" "$name")" || exit 1
                # each value is one line of the output, whatever its source
                procy_check_ssh_username "$name" "$user"
                [[ "$org" =~ [[:cntrl:]] ]] && fail "The organization has a control character: $(procy_printable "$org")."
                printf 'connect\n%s\n%s\n%s\n%s\n' "$org" "$user" "procy-${PROCY_CLIENT_ID//[^A-Za-z0-9._-]/-}" \
                    "$(procy_proxy_command "$program" "$org" "$scheme" "${PROCY_CLIENT_ID}")"
                return 0
                ;;
            3) why="This Procy server can't connect through a sign-in yet." ;;
            *)
                # refused (2), not encrypted under --end-to-end (4), or an error (1): never another way
                why="$(sed -n 's/^\(❌ \)\{0,1\}Error: //p' "$errors" | tail -n1)"
                grep -v -e '^$' -e 'Error: ' "$errors" >&2 || true
                [ -n "$why" ] || why="Can't connect to ${name} (procy-drive exit ${rc})."
                case "$rc" in
                    2 | 4) fail_with "$rc" "$why" ;;
                esac
                fail "$why"
                ;;
        esac
    fi
    procy_end_to_end && fail_with 4 "${why} PROCY_END_TO_END is set, so no tunnel is used."
    printf '%s; using a tunnel.\n' "${why%.}" >&2
    printf 'tunnel\n%s\n' "$org"
}

# procy_read_via OUTPUT: sets VIA to the lines of procy_ssh_via's OUTPUT; fails unless they are as many as it prints
# (5 for connect; 1 or 2 for tunnel), so that no value can add a line of its own.
procy_read_via() {
    local line
    VIA=()
    while IFS= read -r line; do VIA+=("$line"); done <<<"$1"
    case "${VIA[0]:-}:${#VIA[@]}" in
        connect:5) return 0 ;;
        tunnel:1 | tunnel:2)
            # for procy-tunnel: if public ports refuse its tunnel, there is no other way
            export PROCY_TUNNEL_FALLBACK=1
            return 0
            ;;
    esac
    fail "Unexpected answer about how to reach the device: $(procy_printable "$1")"
}
