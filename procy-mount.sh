#!/bin/bash
# For a clone of this repository: runs the procy program, as the command of this file's name (see procy-run.sh).
set -euo pipefail
# shellcheck source=procy-run.sh
source "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/procy-run.sh"
procy_run "$@"
