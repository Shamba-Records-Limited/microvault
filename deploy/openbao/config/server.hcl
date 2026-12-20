# OpenBao for the platform's Stellar keys. The image adds initialize.hcl,
# built from init/*.hcl.

ui            = false
disable_mlock = true
log_level     = "info"
api_addr      = "https://openbao:8200"
cluster_addr  = "https://openbao:8201"

listener "tcp" {
  address         = "0.0.0.0:8200"
  tls_cert_file   = "/openbao/tls/server.crt"
  tls_key_file    = "/openbao/tls/server.key"
  tls_min_version = "tls13"
}

storage "raft" {
  path    = "/openbao/file"
  node_id = "keys-1"
}

# Unseals on start with a 32-byte AES key from the host. Without it the Raft
# data and every snapshot are unreadable.
seal "static" {
  current_key_id = "keys-1"
  current_key    = "file:///run/secrets/openbao_seal_key"
}

# Every request and response, secrets HMAC'd, as JSON lines on stdout, so the
# log shipper takes them off the host. OpenBao refuses audit changes over the
# API, so this is the only place to set it.
audit "file" "main" {
  options {
    file_path = "stdout"
  }
}
