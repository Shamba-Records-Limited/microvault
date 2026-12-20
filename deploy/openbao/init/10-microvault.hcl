# The API server: role ID microvault, secret ID from OPENBAO_MICROVAULT_SECRET_ID.
request "microvault-policy" {
  operation = "update"
  path      = "sys/policies/acl/microvault"
  data = {
    policy = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/openbao/policies/microvault.hcl"
    }
  }
}
request "microvault-role" {
  operation = "update"
  path      = "auth/approle/role/microvault"
  data = {
    token_policies = "microvault"
    token_ttl      = "1h"
    token_max_ttl  = "1h"
    secret_id_ttl  = "0"
  }
}
request "microvault-role-id" {
  operation = "update"
  path      = "auth/approle/role/microvault/role-id"
  data = {
    role_id = "microvault"
  }
}
request "microvault-secret-id" {
  operation = "update"
  path      = "auth/approle/role/microvault/custom-secret-id"
  data = {
    secret_id = {
      eval_type   = "string"
      eval_source = "env"
      env_var     = "OPENBAO_MICROVAULT_SECRET_ID"
    }
  }
}
