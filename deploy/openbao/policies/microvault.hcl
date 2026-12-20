# Read and sign with the treasury and server keys. Names are exact: a glob
# would also match transit/keys/<name>/config and the like.
path "transit/keys/treasury" {
  capabilities = ["read"]
}
path "transit/sign/treasury" {
  capabilities = ["update"]
}
path "transit/keys/server" {
  capabilities = ["read"]
}
path "transit/sign/server" {
  capabilities = ["update"]
}
