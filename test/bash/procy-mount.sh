#!/bin/bash

# Maps a folder of a device, or a share on its network, to a folder of this computer.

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
Usage: procy mount [options] DEVICE:FOLDER WHERE

  procy mount web-01:/var/www ~/www             a folder of a device
  procy mount web-01://nas/projects ~/projects  a share that the device can reach
  procy mount web-01://localhost/data ~/data    a share of the device itself
  procy mount 'web-01:C:\Data' ~/data          a folder of Windows (for its administrators)

DEVICE is a name or an id. Changes are kept on this computer until the device has them. If somebody else changed a file
too, both versions are kept.

Options:
  --as ACCOUNT    Sign in with this account, such as 'DOMAIN\user'. Its saved password is used if there is one.
  --read-only     Change nothing on the device.
  --at-login      Map the drive again at each sign-in to this computer.
  --              What follows are no options, for a device whose name begins with "-".
EOT
}

case "${1:-}" in
    -h | --help)
        usage
        exit 0
        ;;
esac
procy_drive mount "$@"
