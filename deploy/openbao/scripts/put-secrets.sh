#!/bin/sh
# Writes application secrets to KV, one hidden prompt per field. Run inside
# the openbao container, where the operator role is allowed:
#   docker exec -it <container> put-secrets.sh <path> [FIELD ...]
#   docker exec -it <container> put-secrets.sh --paths
#   docker exec -it <container> put-secrets.sh --fields <path>
# With no fields, prompts for every field of the path; an empty answer leaves
# that field unchanged. Values are never echoed or put on a command line. The
# operator can write secrets but not read them back.
set -eu

# One file per KV path, listing the fields it may hold, one per line.
REGISTRY=/openbao/secrets.d
fields() {
  case $1 in
    "" | */* | .*) return 1 ;;
  esac
  [ -f "$REGISTRY/$1" ] || return 1
  tr '\n' ' ' < "$REGISTRY/$1"
}
PATHS=$(ls "$REGISTRY" | tr '\n' ' ')

if [ "${1:-}" = "--paths" ]; then
  echo "$PATHS"
  exit 0
fi
if [ "${1:-}" = "--fields" ]; then
  fields "${2:-}" || { echo "unknown path; paths: $PATHS" >&2; exit 2; }
  exit 0
fi
if [ $# -lt 1 ] || ! known=$(fields "$1"); then
  echo "usage: put-secrets.sh <path> [FIELD ...]; paths: $PATHS" >&2
  exit 2
fi
path=$1
shift
[ $# -gt 0 ] || set -- $known
for f in "$@"; do
  case " $known " in
    *" $f "*) ;;
    *) echo "$f is not a field of $path; fields: $known" >&2; exit 2 ;;
  esac
done

export BAO_ADDR=https://127.0.0.1:8200
export BAO_CACERT=/openbao/tls/ca.crt
MOUNT=${OPENBAO_KV_MOUNT:-secret}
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

for f in "$@"; do
  printf '%s %s: ' "$path" "$f" >&2
  stty -echo 2>/dev/null || true; IFS= read -r value; stty echo 2>/dev/null || true; echo >&2
  if [ -z "$value" ]; then
    echo "  unchanged" >&2
    continue
  fi
  if bao kv metadata get -mount="$MOUNT" "$path" >/dev/null 2>&1; then
    printf %s "$value" | bao kv patch -mount="$MOUNT" "$path" "$f=-" >/dev/null
  else
    printf %s "$value" | bao kv put -mount="$MOUNT" "$path" "$f=-" >/dev/null
  fi
  value=
  version=$(bao read -field=current_version "$MOUNT/metadata/$path")
  echo "  written, $path is at version $version" >&2
done
