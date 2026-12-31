# Requests for the instance's one initialize block, which runs once, on the
# first start against empty storage, with a root token that is revoked
# afterwards. The image joins init/*.hcl in name order into one block, so
# requests run in that order. If one fails the instance is initialised but
# unusable: stop it, empty the raft volume and start again.

request "transit" {
  operation = "update"
  path      = "sys/mounts/transit"
  data = {
    type = "transit"
  }
}

request "kv" {
  operation = "update"
  path      = "sys/mounts/secret"
  data = {
    type = "kv"
    options = {
      version = "2"
    }
  }
}

request "approle" {
  operation = "update"
  path      = "sys/auth/approle"
  data = {
    type = "approle"
  }
}

request "snapshot-policy" {
  operation = "update"
  path      = "sys/policies/acl/snapshot"
  data = {
    policy = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/openbao/policies/snapshot.hcl"
    }
  }
}
request "snapshot-role" {
  operation = "update"
  path      = "auth/approle/role/snapshot"
  data = {
    token_policies = "snapshot"
    token_ttl      = "10m"
    token_max_ttl  = "10m"
    secret_id_ttl  = "0"
  }
}
request "snapshot-role-id" {
  operation = "update"
  path      = "auth/approle/role/snapshot/role-id"
  data = {
    role_id = "microvault-snapshot"
  }
}
request "snapshot-secret-id" {
  operation = "update"
  path      = "auth/approle/role/snapshot/custom-secret-id"
  data = {
    secret_id = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/run/secrets/openbao_snapshot_secret_id"
    }
  }
}

# Day-to-day operator: imports keys and writes secrets, only from inside the
# container, with a secret ID kept offline after the first start.
request "operator-policy" {
  operation = "update"
  path      = "sys/policies/acl/operator"
  data = {
    policy = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/openbao/policies/operator.hcl"
    }
  }
}
request "operator-role" {
  operation = "update"
  path      = "auth/approle/role/operator"
  data = {
    token_policies        = "operator"
    token_ttl             = "15m"
    token_max_ttl         = "1h"
    secret_id_ttl         = "0"
    secret_id_bound_cidrs = "127.0.0.1/32"
    token_bound_cidrs     = "127.0.0.1/32"
  }
}
request "operator-role-id" {
  operation = "update"
  path      = "auth/approle/role/operator/role-id"
  data = {
    role_id = "microvault-operator"
  }
}
request "operator-secret-id" {
  operation = "update"
  path      = "auth/approle/role/operator/custom-secret-id"
  data = {
    secret_id = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/run/secrets/openbao_operator_secret_id"
    }
  }
}

# Break-glass config: policies, roles and secret IDs. Root-equivalent, only
# from inside the container, with a secret ID kept offline.
request "config-policy" {
  operation = "update"
  path      = "sys/policies/acl/config"
  data = {
    policy = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/openbao/policies/config.hcl"
    }
  }
}
request "config-role" {
  operation = "update"
  path      = "auth/approle/role/config"
  data = {
    token_policies        = "config"
    token_ttl             = "15m"
    token_max_ttl         = "1h"
    secret_id_ttl         = "0"
    secret_id_bound_cidrs = "127.0.0.1/32"
    token_bound_cidrs     = "127.0.0.1/32"
  }
}
request "config-role-id" {
  operation = "update"
  path      = "auth/approle/role/config/role-id"
  data = {
    role_id = "microvault-config"
  }
}
request "config-secret-id" {
  operation = "update"
  path      = "auth/approle/role/config/custom-secret-id"
  data = {
    secret_id = {
      eval_type   = "string"
      eval_source = "file"
      path        = "/run/secrets/openbao_config_secret_id"
    }
  }
}
