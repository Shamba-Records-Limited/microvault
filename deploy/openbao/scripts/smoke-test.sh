#!/bin/sh
# Starts IMAGE against throwaway host files, imports a random seed for every
# key named, writes random values to every KV path, then runs
# check-deployment.sh for each role:
#   smoke-test.sh <image> <role>:<secret-env>:<key>[,<key>...][:<kv-path>[,<kv-path>...]] ...
# e.g. smoke-test.sh microvault-openbao microvault:OPENBAO_MICROVAULT_SECRET_ID:treasury,server:platform,yellowcard
# Needs docker and go.
set -eu

IMAGE=$1
shift
HERE=$(cd "$(dirname "$0")" && pwd)
CORE=$(cd "$HERE/../../.." && pwd)
ID=openbao-smoke-$$
WORK=$(mktemp -d)

cleanup() {
  docker rm -f "$ID" >/dev/null 2>&1 || true
  docker network rm "$ID" >/dev/null 2>&1 || true
  docker rmi "$ID" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

randhex() { head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'; }

mkdir "$WORK/ctx"
cp "$HERE/setup-host.sh" "$WORK/ctx/"
cat > "$WORK/ctx/Dockerfile" <<DOCKERFILE
FROM $IMAGE
USER root
COPY setup-host.sh /tmp/setup-host.sh
RUN apk add --no-cache openssl >/dev/null \
 && sh /tmp/setup-host.sh /etc/microvault/openbao /backups \
 && mkdir -p /run/secrets /openbao/tls \
 && cp -p /etc/microvault/openbao/seal.key /run/secrets/openbao_seal_key \
 && cp -p /etc/microvault/openbao/snapshot-secret-id /run/secrets/openbao_snapshot_secret_id \
 && cp -p /etc/microvault/openbao/operator-secret-id /run/secrets/openbao_operator_secret_id \
 && cp -p /etc/microvault/openbao/tls/* /openbao/tls/
DOCKERFILE
tar -C "$WORK/ctx" -c . | docker build -q -t "$ID" - >/dev/null

envs=""
keys=""
for spec in "$@"; do
  role=${spec%%:*}
  rest=${spec#*:}
  var=${rest%%:*}
  rest=${rest#*:}
  roleKeys=${rest%%:*}
  rolePaths=""
  case $rest in *:*) rolePaths=${rest#*:} ;; esac
  secret=$(randhex)
  envs="$envs -e $var=$secret"
  echo "$role $secret $roleKeys $rolePaths" >> "$WORK/roles"
  for k in $(echo "$roleKeys" | tr ',' ' '); do
    case " $keys " in *" $k "*) ;; *) keys="$keys $k" ;; esac
  done
done

docker network create "$ID" >/dev/null
# shellcheck disable=SC2086
docker run -d --name "$ID" --network "$ID" --network-alias openbao $envs "$ID" server >/dev/null
i=0
until docker exec "$ID" bao status -address=https://127.0.0.1:8200 -ca-cert=/openbao/tls/ca.crt >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -ge 60 ]; then
    docker logs "$ID" 2>&1 | tail -20
    exit 1
  fi
  sleep 1
done
if docker logs "$ID" 2>&1 | grep -q 'failed to initialize'; then
  docker logs "$ID" 2>&1 | grep -A6 'failed to initialize'
  exit 1
fi

cat > "$WORK/seeds.go" <<'GO'
package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/stellar/go-stellar-sdk/keypair"
)

func main() {
	n, _ := strconv.Atoi(os.Args[1])
	for range n {
		fmt.Println(keypair.MustRandom().Seed())
	}
}
GO
# shellcheck disable=SC2086
set -- $keys
(cd "$CORE" && GOWORK=off go run "$WORK/seeds.go" $#) | docker exec -i "$ID" import-keys.sh "$@" 2>/dev/null

for p in $(docker exec "$ID" put-secrets.sh --paths); do
  for _ in $(docker exec "$ID" put-secrets.sh --fields "$p"); do randhex; echo; done |
    docker exec -i "$ID" put-secrets.sh "$p" >/dev/null 2>&1
done

failed=0
while read -r role secret roleKeys rolePaths; do
  # shellcheck disable=SC2046
  sh "$HERE/check-deployment.sh" "$ID" "$ID" "$role" "$secret" $(echo "$roleKeys" | tr ',' ' ') \
    -- $(echo "$rolePaths" | tr ',' ' ') || failed=1
done < "$WORK/roles"
exit $failed
