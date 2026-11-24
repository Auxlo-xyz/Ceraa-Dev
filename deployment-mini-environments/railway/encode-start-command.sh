#!/bin/sh
# Prints the CERAA_START_B32 payload for start-command.sh: the script,
# gzipped and base32-encoded (no padding), as a single line.
#
# Usage: ./encode-start-command.sh
# Paste the output line as the Railway variable CERAA_START_B32, and set
# the Start command to the line in start-command-wrapper.txt. Never type
# or hand-edit the encoded value; regenerate it with this script instead.
set -e
dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
gzip -9 -c "$dir/start-command.sh" | base32 -w0 | tr -d '='
