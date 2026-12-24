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

# Application secrets this service reads at boot.
path "secret/data/platform" {
  capabilities = ["read"]
}
path "secret/data/database" {
  capabilities = ["read"]
}
path "secret/data/yellowcard" {
  capabilities = ["read"]
}
path "secret/data/africastalking" {
  capabilities = ["read"]
}
path "secret/data/mobilesasa" {
  capabilities = ["read"]
}
path "secret/data/mpesa" {
  capabilities = ["read"]
}
path "secret/data/airtel" {
  capabilities = ["read"]
}
