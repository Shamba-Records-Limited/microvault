#!/bin/sh
# Brings an instance initialised by an older image up to date: reloads every
# policy from /openbao/policies, creates app roles added since, and mounts
# KV v2 at secret/ if it is missing. Run inside the openbao container as the operator:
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
# An app role added after the first start: create it when its policy and
# its secret-ID file are both present.
for f in /run/secrets/openbao_*_secret_id; do
  [ -s "$f" ] || continue
  name=$(basename "$f" _secret_id)
  name=${name#openbao_}
  role=$(echo "$name" | tr _ -)
  case $role in operator | snapshot) continue ;; esac
  [ -f "/openbao/policies/$role.hcl" ] || continue
  if bao read "auth/approle/role/$role" >/dev/null 2>&1; then
    echo "role $role exists"
    continue
  fi
  bao write "auth/approle/role/$role" token_policies="$role" token_ttl=1h token_max_ttl=1h secret_id_ttl=0 >/dev/null
  bao write "auth/approle/role/$role/role-id" role_id="$role" >/dev/null
  bao write "auth/approle/role/$role/custom-secret-id" secret_id=@"$f" >/dev/null
  echo "role $role created"
done
if bao read sys/mounts/secret >/dev/null 2>&1; then
  echo "secret/ already mounted"
else
  bao secrets enable -path=secret -version=2 kv >/dev/null
  echo "secret/ mounted as KV v2"
fi
