# Day-to-day operator: imports keys, writes application secrets, takes
# snapshots. Never signs, exports, rotates or deletes keys, reads secret
# values back, or changes policies, roles or secret IDs; that is the config
# role's.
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
path "secret/data/*" {
  capabilities = ["create", "update", "patch"]
}
path "secret/metadata/*" {
  capabilities = ["read", "list"]
}
path "sys/storage/raft/snapshot" {
  capabilities = ["read"]
}
