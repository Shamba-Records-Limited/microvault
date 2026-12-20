# Import keys, manage policies and app secret IDs, take and restore
# snapshots. Never sign, export or delete keys.
path "transit/wrapping_key" {
  capabilities = ["read"]
}
path "transit/keys/+/import" {
  capabilities = ["update"]
}
path "transit/keys/+" {
  capabilities = ["read"]
}
path "transit/keys" {
  capabilities = ["list"]
}
path "sys/policies/acl/*" {
  capabilities = ["read", "list", "update"]
}
path "auth/approle/role/+/secret-id" {
  capabilities = ["update"]
}
path "auth/approle/role/+/custom-secret-id" {
  capabilities = ["update"]
}
path "auth/approle/role/+/secret-id-accessor/destroy" {
  capabilities = ["update"]
}
path "sys/storage/raft/snapshot" {
  capabilities = ["read"]
}
path "sys/storage/raft/snapshot-force" {
  capabilities = ["update"]
}
path "sys/audit" {
  capabilities = ["read", "sudo"]
}
