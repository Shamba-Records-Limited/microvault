#!/bin/sh
# Imports existing Stellar seeds into Transit, one prompt per key. Run inside
# the openbao container, where the operator role is allowed:
#   docker exec -it <container> import-keys.sh treasury server ...
# The operator secret ID is read from /run/secrets/openbao_operator_secret_id
# unless OPENBAO_SECRET_ID is set. Seeds are never echoed or put on a
# command line.
set -eu

export OPENBAO_ADDR=https://127.0.0.1:8200
export OPENBAO_CA_CERT=/openbao/tls/ca.crt
export OPENBAO_ROLE_ID=microvault-operator
if [ -z "${OPENBAO_SECRET_ID:-}" ]; then
  OPENBAO_SECRET_ID=$(cat /run/secrets/openbao_operator_secret_id)
fi
if [ -z "$OPENBAO_SECRET_ID" ]; then
  printf 'Operator secret ID: ' >&2
  stty -echo 2>/dev/null || true; read -r OPENBAO_SECRET_ID; stty echo 2>/dev/null || true; echo >&2
fi
export OPENBAO_SECRET_ID

for name in "$@"; do
  printf 'Seed for %s: ' "$name" >&2
  stty -echo 2>/dev/null || true; read -r seed; stty echo 2>/dev/null || true; echo >&2
  printf %s "$seed" | openbao-import -name "$name"
  seed=
done
