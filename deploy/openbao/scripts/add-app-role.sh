#!/bin/sh
# Adds an app role's secret-ID file to a host prepared by setup-host.sh, once,
# as root:
#   sudo add-app-role.sh <role> [dir]
# Then mount the file into the openbao container and the role's app, deploy,
# and run apply-config.sh inside the openbao container to create the role.
# The role config is the break-glass role on a host set up before it existed:
# mount its file into the openbao container only, run apply-config.sh, copy
# the file offline and empty it.
# Refuses to replace an existing file.
set -eu

ROLE=${1:-}
DIR=${2:-/etc/microvault/openbao}
OWNER=100:1000

case $ROLE in
  "" | snapshot | operator | *[!a-z0-9-]*)
    echo "usage: add-app-role.sh <role> [dir]" >&2
    exit 2
    ;;
esac
if [ ! -e "$DIR/seal.key" ]; then
  echo "$DIR is not set up; run setup-host.sh first." >&2
  exit 1
fi
if [ -e "$DIR/$ROLE-secret-id" ]; then
  echo "$DIR/$ROLE-secret-id exists; refusing to replace it." >&2
  exit 1
fi

umask 077
openssl rand -hex 32 | tr -d '\n' > "$DIR/$ROLE-secret-id"
chown "$OWNER" "$DIR/$ROLE-secret-id"
chmod 0400 "$DIR/$ROLE-secret-id"
if [ "$ROLE" = config ]; then
  echo "Created $DIR/$ROLE-secret-id. Copy it offline, and empty it once apply-config.sh has run."
else
  echo "Created $DIR/$ROLE-secret-id."
fi
