#!/bin/sh
# Prepares a host for the openbao service, once, as root:
#   sudo setup-host.sh [dir] [backup-dir]
#
# Creates, readable only by the container's openbao user (uid 100):
#   seal.key              32-byte static seal key. Copy it offline now:
#                         without it the Raft data and every snapshot are
#                         unreadable.
#   tls/ca.crt, tls/server.*
#                         a private CA and the server's certificate. ca.key
#                         stays in dir/ca, root-only, to renew.
#   snapshot-secret-id    the snapshot job's AppRole secret ID.
#   operator-secret-id    the operator's secret ID. Copy it offline, then
#                         empty the file once the first start has succeeded:
#                         `: > operator-secret-id`.
#
# App secret IDs are separate: generate one per app role with
# `openssl rand -hex 32` and set it where the compose file asks for it.
#
# Refuses to run over an existing seal key.
set -eu

DIR=${1:-/etc/microvault/openbao}
BACKUPS=${2:-/var/backups/microvault/openbao}
OWNER=100:1000

if [ -e "$DIR/seal.key" ]; then
  echo "$DIR/seal.key exists; refusing to replace the seal key." >&2
  exit 1
fi

umask 077
mkdir -p "$DIR/tls" "$DIR/ca" "$BACKUPS"

openssl rand -out "$DIR/seal.key" 32
openssl rand -hex 32 | tr -d '\n' > "$DIR/snapshot-secret-id"
openssl rand -hex 32 | tr -d '\n' > "$DIR/operator-secret-id"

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
  "$DIR/operator-secret-id" "$BACKUPS"
chmod 0400 "$DIR/seal.key" "$DIR/snapshot-secret-id" \
  "$DIR/operator-secret-id" "$DIR/tls/server.key"
chmod 0444 "$DIR/tls/ca.crt" "$DIR/tls/server.crt"
chmod 0755 "$DIR" "$DIR/tls"
chmod 0700 "$DIR/ca" "$BACKUPS"

echo "Created $DIR. Copy seal.key and operator-secret-id offline now."
