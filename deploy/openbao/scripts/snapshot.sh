#!/bin/sh
# Saves a Raft snapshot every SNAPSHOT_INTERVAL seconds into /backups,
# keeping SNAPSHOT_KEEP_DAYS days. Snapshots are encrypted by the seal key
# and useless without it.
set -u

INTERVAL=${SNAPSHOT_INTERVAL:-21600}
KEEP_DAYS=${SNAPSHOT_KEEP_DAYS:-14}

snapshot() {
  token=$(bao write -field=token auth/approle/login \
    role_id=microvault-snapshot \
    secret_id=@/run/secrets/openbao_snapshot_secret_id) || return 1
  name="/backups/keys-$(date -u +%Y%m%dT%H%M%SZ).snap"
  BAO_TOKEN=$token bao operator raft snapshot save "$name.part" &&
    mv "$name.part" "$name" && echo "saved $name"
  status=$?
  BAO_TOKEN=$token bao token revoke -self >/dev/null 2>&1
  return $status
}

while :; do
  if snapshot; then
    find /backups -name 'keys-*.snap' -mtime +"$KEEP_DAYS" -delete
    sleep "$INTERVAL"
  else
    rm -f /backups/*.part
    echo "snapshot failed; retrying in 5 minutes" >&2
    sleep 300
  fi
done
