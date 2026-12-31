#!/bin/sh
# Replaces the secret ID of the operator or config role: adds a new one,
# destroys every other secret ID of that role, and prints the new one once to
# copy offline. Run inside the openbao container as the config role:
#   docker exec -it <container> rotate-secret-id.sh operator|config
# The config secret ID is read as apply-config.sh does. Rotating config
# signs in with the secret ID being replaced.
set -eu

ROLE=${1:-}
case $ROLE in
  operator | config) ;;
  *)
    echo "usage: rotate-secret-id.sh operator|config" >&2
    exit 2
    ;;
esac

export BAO_ADDR=https://127.0.0.1:8200
export BAO_CACERT=/openbao/tls/ca.crt

hidden() {
  printf '%s: ' "$1" >&2
  stty -echo 2>/dev/null || true
  IFS= read -r v
  stty echo 2>/dev/null || true
  echo >&2
  printf %s "$v"
}
login() {
  printf %s "$2" | bao write -field=token auth/approle/login role_id="$1" secret_id=- 2>/dev/null
}

config_id=${OPENBAO_CONFIG_SECRET_ID:-}
[ -n "$config_id" ] || config_id=$(cat /run/secrets/openbao_config_secret_id 2>/dev/null || true)
[ -n "$config_id" ] || config_id=$(hidden "Config secret ID")
BAO_TOKEN=$(login microvault-config "$config_id") || { echo "the config login is refused" >&2; exit 1; }
export BAO_TOKEN
config_id=

new=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
keep=$(printf %s "$new" | bao write -field=secret_id_accessor "auth/approle/role/$ROLE/custom-secret-id" secret_id=-)
login "microvault-$ROLE" "$new" >/dev/null || { echo "the new secret ID does not log in; nothing destroyed" >&2; exit 1; }

destroyed=0
for accessor in $(bao list -format=json "auth/approle/role/$ROLE/secret-id" | tr -d '[]",' ); do
  [ "$accessor" = "$keep" ] && continue
  bao write "auth/approle/role/$ROLE/secret-id-accessor/destroy" secret_id_accessor="$accessor" >/dev/null
  destroyed=$((destroyed + 1))
done
bao token revoke -self >/dev/null 2>&1 || true

echo "$destroyed old $ROLE secret ID(s) destroyed. New $ROLE secret ID, copy it offline now (it is stored nowhere else):" >&2
printf '%s\n' "$new" >&2
new=
