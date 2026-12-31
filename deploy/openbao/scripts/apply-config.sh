#!/bin/sh
# Brings an instance initialised by an older image up to date: reloads every
# policy from /openbao/policies, creates app roles added since, and mounts
# KV v2 at secret/ if it is missing. Run inside the openbao container as the
# config role:
#   docker exec -it <container> apply-config.sh
# The config secret ID is read from /run/secrets/openbao_config_secret_id
# unless OPENBAO_CONFIG_SECRET_ID is set, and asked for when both are empty.
# On an instance initialised before the config role existed, the role is
# created first as the operator, from that file; the operator's secret ID is
# asked for then. Safe to run more than once.
set -eu

export BAO_ADDR=https://127.0.0.1:8200
export BAO_CACERT=/openbao/tls/ca.crt
CONFIG_FILE=/run/secrets/openbao_config_secret_id
OPERATOR_FILE=/run/secrets/openbao_operator_secret_id

hidden() {
  printf '%s: ' "$1" >&2
  stty -echo 2>/dev/null || true
  IFS= read -r v
  stty echo 2>/dev/null || true
  echo >&2
  printf %s "$v"
}
# secret <env value> <file> <prompt>
secret() {
  v=$1
  [ -n "$v" ] || v=$(cat "$2" 2>/dev/null || true)
  [ -n "$v" ] || v=$(hidden "$3")
  printf %s "$v"
}
login() {
  printf %s "$2" | bao write -field=token auth/approle/login role_id="$1" secret_id=- 2>/dev/null
}

config_id=$(secret "${OPENBAO_CONFIG_SECRET_ID:-}" "$CONFIG_FILE" "Config secret ID")
if ! BAO_TOKEN=$(login microvault-config "$config_id"); then
  if [ ! -s "$CONFIG_FILE" ]; then
    echo "the config login is refused and $CONFIG_FILE is empty; mount the config secret ID file to create the role" >&2
    exit 1
  fi
  echo "the config login is refused; creating the config role as the operator" >&2
  operator_id=$(secret "${OPENBAO_SECRET_ID:-}" "$OPERATOR_FILE" "Operator secret ID")
  BAO_TOKEN=$(login microvault-operator "$operator_id") || { echo "the operator login is refused" >&2; exit 1; }
  operator_id=
  export BAO_TOKEN
  bao policy write config /openbao/policies/config.hcl >/dev/null
  bao write auth/approle/role/config token_policies=config token_ttl=15m token_max_ttl=1h secret_id_ttl=0 \
    secret_id_bound_cidrs=127.0.0.1/32 token_bound_cidrs=127.0.0.1/32 >/dev/null
  bao write auth/approle/role/config/role-id role_id=microvault-config >/dev/null
  bao write auth/approle/role/config/custom-secret-id secret_id=@"$CONFIG_FILE" >/dev/null
  bao token revoke -self >/dev/null
  echo "role config created"
  config_id=$(cat "$CONFIG_FILE")
  BAO_TOKEN=$(login microvault-config "$config_id") || { echo "the new config role refuses its secret ID" >&2; exit 1; }
fi
export BAO_TOKEN
config_id=

bao policy write config /openbao/policies/config.hcl >/dev/null
echo "policy config reloaded"
for f in /openbao/policies/*.hcl; do
  name=$(basename "$f" .hcl)
  [ "$name" = config ] && continue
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
  case $role in operator | snapshot | config) continue ;; esac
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
bao token revoke -self >/dev/null
