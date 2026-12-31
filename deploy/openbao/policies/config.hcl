# Break-glass config: policies, AppRoles and their secret IDs, the KV mount,
# snapshot restore. Root-equivalent: whoever holds this secret ID can grant
# itself signing and secret reads. Keep the secret ID offline.
path "sys/policies/acl/*" {
  capabilities = ["read", "list", "update"]
}
path "auth/approle/role/+" {
  capabilities = ["read", "create", "update"]
}
path "auth/approle/role/+/role-id" {
  capabilities = ["read", "update"]
}
path "auth/approle/role/+/secret-id" {
  capabilities = ["update", "list"]
}
path "auth/approle/role/+/custom-secret-id" {
  capabilities = ["update"]
}
path "auth/approle/role/+/secret-id-accessor/destroy" {
  capabilities = ["update"]
}
path "sys/mounts/secret" {
  capabilities = ["read", "create", "update"]
}
path "sys/storage/raft/snapshot-force" {
  capabilities = ["update"]
}
path "sys/audit" {
  capabilities = ["read", "sudo"]
}
