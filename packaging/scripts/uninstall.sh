#!/bin/sh
# Remove only the installed executable. Configuration and conversations stay.
set -eu
install_dir=${STARSCODE_INSTALL_DIR:-"${HOME}/.local/bin"}
rm -f "${install_dir}/starscode"
printf 'Removed %s/starscode. The configuration directory, including platform/v2/ data, was kept.\n' "$install_dir"
