#!/bin/bash
# For a clone of this repository: runs the procy program, as the command of this file's name (see procy-utils.sh).
set -euo pipefail
# shellcheck source=procy-utils.sh
source "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/procy-utils.sh"
procy_run "$@"
