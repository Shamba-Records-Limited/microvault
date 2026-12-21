#!/bin/sh
# Brings an instance initialised by an older image up to date: mounts KV v2
# at secret/ if it is missing and reloads every policy from
# /openbao/policies. Run inside the openbao container as the operator:
#   docker exec -it <container> apply-config.sh
# Safe to run more than once.
set -eu

export BAO_ADDR=https://127.0.0.1:8200
export BAO_CACERT=/openbao/tls/ca.crt
if [ -z "${OPENBAO_SECRET_ID:-}" ]; then
  OPENBAO_SECRET_ID=$(cat /run/secrets/openbao_operator_secret_id 2>/dev/null || true)
fi
if [ -z "$OPENBAO_SECRET_ID" ]; then
  printf 'Operator secret ID: ' >&2
  stty -echo 2>/dev/null || true; read -r OPENBAO_SECRET_ID; stty echo 2>/dev/null || true; echo >&2
fi
BAO_TOKEN=$(printf %s "$OPENBAO_SECRET_ID" |
  bao write -field=token auth/approle/login role_id=microvault-operator secret_id=-)
export BAO_TOKEN
OPENBAO_SECRET_ID=

bao policy write operator /openbao/policies/operator.hcl >/dev/null
echo "policy operator reloaded"
for f in /openbao/policies/*.hcl; do
  name=$(basename "$f" .hcl)
  [ "$name" = operator ] && continue
  bao policy write "$name" "$f" >/dev/null
  echo "policy $name reloaded"
done
if bao read sys/mounts/secret >/dev/null 2>&1; then
  echo "secret/ already mounted"
else
  bao secrets enable -path=secret -version=2 kv >/dev/null
  echo "secret/ mounted as KV v2"
fi
