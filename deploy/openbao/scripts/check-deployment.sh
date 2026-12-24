#!/bin/sh
# Checks a running openbao service the way an app uses it:
#   check-deployment.sh <container> <network> <role-id> <secret-id> <key>... [-- <kv-path>...]
# The keys must already be imported and the KV paths written; the role must
# be able to sign with each key and read each path, and no other path. A
# role may have no keys.
# Creates and changes nothing.
set -eu

CONTAINER=$1
NETWORK=$2
ROLE=$3
SECRET=$4
shift 4
KEYS=""
while [ $# -gt 0 ] && [ "$1" != "--" ]; do
  KEYS="$KEYS $1"
  shift
done
[ $# -gt 0 ] && shift
KV_PATHS="$*"
IMAGE=$(docker inspect "$CONTAINER" --format '{{.Config.Image}}')
CA=$(docker exec "$CONTAINER" cat /openbao/tls/ca.crt)
# shellcheck disable=SC2086
set -- $KEYS
FIRST=${1:-treasury}
failures=0

bao_net() {
  docker run --rm --network "$NETWORK" -e CA="$CA" \
    -e BAO_ADDR=https://openbao:8200 --entrypoint /bin/sh "$IMAGE" \
    -c 'printf "%s\n" "$CA" > /tmp/ca.crt && export BAO_CACERT=/tmp/ca.crt && '"$1"
}

check() {
  if out=$(bao_net "$3" 2>&1); then result=ok; else result=denied; fi
  if [ "$result" = "$2" ]; then
    echo "pass: $1"
  else
    echo "FAIL: $1 (expected $2, got $result)"
    echo "$out" | tail -3
    failures=$((failures + 1))
  fi
}

LOGIN="export BAO_TOKEN=\$(bao write -field=token auth/approle/login role_id=$ROLE secret_id=$SECRET)"
INPUT=$(printf 'x%.0s' $(seq 32) | base64)

check "$ROLE logs in over TLS" ok "$LOGIN"
for key in "$@"; do
  check "$ROLE reads $key" ok "$LOGIN && bao read transit/keys/$key"
  check "$ROLE signs with $key" ok "$LOGIN && bao write transit/sign/$key input=$INPUT"
done
check "$ROLE can't create keys" denied "$LOGIN && bao write -f transit/keys/check-new type=ed25519"
check "$ROLE can't rotate" denied "$LOGIN && bao write -f transit/keys/$FIRST/rotate"
check "$ROLE can't change key config" denied "$LOGIN && bao write transit/keys/$FIRST/config exportable=true"
check "$ROLE can't export" denied "$LOGIN && bao read transit/export/signing-key/$FIRST"
check "$ROLE can't back up keys" denied "$LOGIN && bao read transit/backup/$FIRST"
check "$ROLE can't import" denied "$LOGIN && bao read transit/wrapping_key"
check "$ROLE can't delete keys" denied "$LOGIN && bao delete transit/keys/$FIRST"
check "$ROLE can't list keys" denied "$LOGIN && bao list transit/keys"
check "$ROLE can't read policies" denied "$LOGIN && bao policy read $ROLE"
check "$ROLE can't take snapshots" denied "$LOGIN && bao operator raft snapshot save /tmp/s.snap"
ALL_PATHS=$(docker exec "$CONTAINER" put-secrets.sh --paths)
for p in $ALL_PATHS; do
  case " $KV_PATHS " in
    *" $p "*) check "$ROLE reads secret $p" ok "$LOGIN && bao read -format=json secret/data/$p >/dev/null" ;;
    *) check "$ROLE can't read secret $p" denied "$LOGIN && bao read secret/data/$p >/dev/null" ;;
  esac
done
check "$ROLE can't write secrets" denied "$LOGIN && bao write -f secret/data/check-write"
check "$ROLE can't list secrets" denied "$LOGIN && bao list secret/metadata"
if docker exec "$CONTAINER" test -s /run/secrets/openbao_operator_secret_id; then
  OP_LOGIN='export BAO_ADDR=https://127.0.0.1:8200 BAO_CACERT=/openbao/tls/ca.crt && export BAO_TOKEN=$(bao write -field=token auth/approle/login role_id=microvault-operator secret_id=@/run/secrets/openbao_operator_secret_id)'
  if ! docker exec "$CONTAINER" sh -c "$OP_LOGIN && bao token lookup" >/dev/null 2>&1; then
    echo "FAIL: operator can't log in inside the container"
    failures=$((failures + 1))
  elif docker exec "$CONTAINER" sh -c "$OP_LOGIN && bao read secret/data/platform" >/dev/null 2>&1; then
    echo "FAIL: operator can read secret values"
    failures=$((failures + 1))
  else
    echo "pass: operator can't read secret values"
  fi
fi
check "operator refused from the network" denied "bao write auth/approle/login role_id=microvault-operator secret_id=anything"
check "root token is gone" denied "BAO_TOKEN=root bao token lookup"

echo "$failures failure(s)"
[ "$failures" -eq 0 ]
