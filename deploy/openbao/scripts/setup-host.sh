#!/bin/sh
# Prepares a host for the openbao service, once, as root:
#   sudo APP_ROLES="microvault" setup-host.sh [dir] [backup-dir]
#
# Creates, readable only by the container's openbao user (uid 100):
#   seal.key              32-byte static seal key. Copy it offline now:
#                         without it the Raft data and every snapshot are
#                         unreadable.
#   tls/ca.crt, tls/server.*
#                         a private CA and the server's certificate. ca.key
#                         stays in dir/ca, root-only, to renew.
#   snapshot-secret-id    the snapshot job's AppRole secret ID.
#   operator-secret-id    the operator's secret ID (import keys, write
#                         secrets).
#   config-secret-id      the config role's secret ID (policies, roles,
#                         secret IDs; root-equivalent).
#                         Copy both offline, then empty both files once the
#                         first start has succeeded: `: > operator-secret-id`.
#
#   <role>-secret-id      one per app role in APP_ROLES (default microvault).
#                         Mount each into the openbao container and into that
#                         role's app only. App containers must also run as
#                         uid 100 to read it.
#
# Refuses to run over an existing seal key.
set -eu

DIR=${1:-/etc/microvault/openbao}
BACKUPS=${2:-/var/backups/microvault/openbao}
OWNER=100:1000
APP_ROLES=${APP_ROLES:-microvault}

if [ -e "$DIR/seal.key" ]; then
  echo "$DIR/seal.key exists; refusing to replace the seal key." >&2
  exit 1
fi

for role in $APP_ROLES; do
  case $role in
    snapshot | operator | config | *[!a-z0-9-]*)
      echo "Invalid app role: $role" >&2
      exit 1
      ;;
  esac
done

umask 077
mkdir -p "$DIR/tls" "$DIR/ca" "$BACKUPS"

openssl rand -out "$DIR/seal.key" 32
openssl rand -hex 32 | tr -d '\n' > "$DIR/snapshot-secret-id"
openssl rand -hex 32 | tr -d '\n' > "$DIR/operator-secret-id"
openssl rand -hex 32 | tr -d '\n' > "$DIR/config-secret-id"
for role in $APP_ROLES; do
  openssl rand -hex 32 | tr -d '\n' > "$DIR/$role-secret-id"
  chown "$OWNER" "$DIR/$role-secret-id"
  chmod 0400 "$DIR/$role-secret-id"
done

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -days 3650 -subj "/CN=Microvault OpenBao CA" \
  -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -addext "subjectKeyIdentifier=hash" \
  -keyout "$DIR/ca/ca.key" -out "$DIR/tls/ca.crt" 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj "/CN=openbao" \
  -keyout "$DIR/tls/server.key" -out "$DIR/ca/server.csr" 2>/dev/null
printf '%s\n' \
  "subjectAltName=DNS:openbao,DNS:localhost,IP:127.0.0.1" \
  "basicConstraints=critical,CA:FALSE" \
  "keyUsage=critical,digitalSignature" \
  "extendedKeyUsage=serverAuth" \
  "subjectKeyIdentifier=hash" \
  "authorityKeyIdentifier=keyid,issuer" > "$DIR/ca/server.ext"
openssl x509 -req -in "$DIR/ca/server.csr" -days 825 \
  -CA "$DIR/tls/ca.crt" -CAkey "$DIR/ca/ca.key" \
  -CAserial "$DIR/ca/ca.srl" -CAcreateserial \
  -extfile "$DIR/ca/server.ext" -out "$DIR/tls/server.crt" 2>/dev/null

chown -R "$OWNER" "$DIR/tls" "$DIR/seal.key" "$DIR/snapshot-secret-id" \
  "$DIR/operator-secret-id" "$DIR/config-secret-id" "$BACKUPS"
chmod 0400 "$DIR/seal.key" "$DIR/snapshot-secret-id" \
  "$DIR/operator-secret-id" "$DIR/config-secret-id" "$DIR/tls/server.key"
chmod 0444 "$DIR/tls/ca.crt" "$DIR/tls/server.crt"
chmod 0755 "$DIR" "$DIR/tls"
chmod 0700 "$DIR/ca" "$BACKUPS"

echo "Created $DIR. Copy seal.key, operator-secret-id and config-secret-id offline now."
