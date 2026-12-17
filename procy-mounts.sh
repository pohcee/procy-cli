#!/bin/bash

# Lists the drives of procy mount.

set -euo pipefail

# readlink -f resolves symlinks to find the true script directory
SCRIPT_DIR=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")
UTILS_FILE="${SCRIPT_DIR}/procy-utils.sh"
if [ ! -f "$UTILS_FILE" ]; then
    echo "Error: Missing procy-utils.sh. It should be in the same directory as the script." >&2
    exit 1
fi
# shellcheck source=procy-utils.sh
source "$UTILS_FILE"

usage() {
    cat <<'EOT'
Usage: procy mounts [--json]

Lists the mapped drives, how they are, and how many files are not saved on the device yet.
EOT
}

case "${1:-}" in
    -h | --help)
        usage
        exit 0
        ;;
esac
procy_drive mounts "$@"
