#!/bin/sh
# Joins request fragments in name order into one initialize block:
#   assemble-init.sh <fragment-dir> <out-file>
set -eu
{
  echo 'initialize "setup" {'
  for f in "$1"/*.hcl; do
    sed 's/^/  /' "$f"
    echo
  done
  echo '}'
} > "$2"
