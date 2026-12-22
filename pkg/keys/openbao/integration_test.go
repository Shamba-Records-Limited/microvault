package openbao

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

// Runs against a dev server:
//
//	docker run --rm -p 127.0.0.1:18200:8200 -e BAO_DEV_ROOT_TOKEN_ID=dev-root \
//	  openbao/openbao:2.7.4 server -dev -dev-listen-address=0.0.0.0:8200
//	OPENBAO_TEST_ADDR=http://127.0.0.1:18200 OPENBAO_TEST_ROOT_TOKEN=dev-root go test ./pkg/keys/openbao
func TestIntegration_SignsTransactionsWithTransitKey(t *testing.T) {
	addr, root := os.Getenv("OPENBAO_TEST_ADDR"), os.Getenv("OPENBAO_TEST_ROOT_TOKEN")
	if addr == "" || root == "" {
		t.Skip("OPENBAO_TEST_ADDR and OPENBAO_TEST_ROOT_TOKEN not set")
	}
	suffix := fmt.Sprint(time.Now().UnixNano())
	mount, role, keyName := "transit-"+suffix, "it-"+suffix, "treasury"

	admin := func(method, path string, body any) int {
		t.Helper()
		b, err := json.Marshal(body)
		require.NoError(t, err)
		req, err := http.NewRequest(method, addr+"/v1/"+path, bytes.NewReader(b))
		require.NoError(t, err)
		req.Header.Set("X-Vault-Token", root)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	must := func(method, path string, body any) {
		t.Helper()
		require.Less(t, admin(method, path, body), 300, "%s %s", method, path)
	}
	must(http.MethodPost, "sys/mounts/"+mount, map[string]any{"type": "transit"})
	t.Cleanup(func() { admin(http.MethodDelete, "sys/mounts/"+mount, nil) })
	admin(http.MethodPost, "sys/auth/approle", map[string]any{"type": "approle"})
	must(http.MethodPost, "sys/policies/acl/"+role, map[string]any{"policy": fmt.Sprintf(
		`path "%[1]s/keys/+" { capabilities = ["read"] }
path "%[1]s/sign/+" { capabilities = ["update"] }`, mount)})
	t.Cleanup(func() { admin(http.MethodDelete, "sys/policies/acl/"+role, nil) })
	must(http.MethodPost, "auth/approle/role/"+role, map[string]any{"token_policies": role, "token_ttl": "5m"})
	t.Cleanup(func() { admin(http.MethodDelete, "auth/approle/role/"+role, nil) })
	must(http.MethodPost, "auth/approle/role/"+role+"/role-id", map[string]any{"role_id": role})
	must(http.MethodPost, "auth/approle/role/"+role+"/custom-secret-id", map[string]any{"secret_id": "secret-" + suffix})
	must(http.MethodPost, mount+"/keys/"+keyName, map[string]any{"type": "ed25519"})

	c, err := New(Config{Address: addr, RoleID: role, SecretID: "secret-" + suffix, Mount: mount})
	require.NoError(t, err)

	ctx := context.Background()
	key, found, err := c.LatestKey(ctx, keyName)
	require.NoError(t, err)
	require.True(t, found)

	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: key.Address, Sequence: 1},
		IncrementSequenceNum: true,
		BaseFee:              txnbuild.MinBaseFee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
		Operations:           []txnbuild.Operation{&txnbuild.BumpSequence{BumpTo: 2}},
	})
	require.NoError(t, err)

	signed, err := keys.SignTx(ctx, tx, network.TestNetworkPassphrase, NewSigner(c, key))
	require.NoError(t, err)
	require.Len(t, signed.Signatures(), 1)

	hash, err := tx.Hash(network.TestNetworkPassphrase)
	require.NoError(t, err)
	assert.NoError(t, keypair.MustParseAddress(key.Address).Verify(hash[:], signed.Signatures()[0].Signature))

	_, err = c.Sign(ctx, "missing", 1, hash[:])
	assert.Error(t, err)

	kvMount := "kv-" + suffix
	must(http.MethodPost, "sys/mounts/"+kvMount, map[string]any{"type": "kv", "options": map[string]any{"version": "2"}})
	t.Cleanup(func() { admin(http.MethodDelete, "sys/mounts/"+kvMount, nil) })
	must(http.MethodPost, kvMount+"/data/chipper", map[string]any{"data": map[string]any{"CHIPPER_API_KEY": "v1"}})
	must(http.MethodPost, kvMount+"/data/chipper", map[string]any{"data": map[string]any{"CHIPPER_API_KEY": "v2"}})
	must(http.MethodPost, kvMount+"/data/fonbnk", map[string]any{"data": map[string]any{"FONBNK_CLIENT_SECRET": "f"}})
	must(http.MethodPost, "sys/policies/acl/"+role, map[string]any{"policy": fmt.Sprintf(
		`path "%[1]s/keys/+" { capabilities = ["read"] }
path "%[1]s/sign/+" { capabilities = ["update"] }
path "%[2]s/data/chipper" { capabilities = ["read"] }
path "%[2]s/data/missing" { capabilities = ["read"] }`, mount, kvMount)})

	secret, found, err := c.ReadKV(ctx, kvMount, "chipper")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, Secret{Path: "chipper", Version: 2, Fields: map[string]string{"CHIPPER_API_KEY": "v2"}}, secret)

	_, found, err = c.ReadKV(ctx, kvMount, "missing")
	require.NoError(t, err)
	assert.False(t, found)

	_, _, err = c.ReadKV(ctx, kvMount, "fonbnk")
	assert.Error(t, err, "a path outside the policy is refused")

	must(http.MethodPost, "sys/policies/acl/"+role, map[string]any{"policy": fmt.Sprintf(
		`path "%[1]s/metadata/fonbnk" { capabilities = ["read"] }
path "%[1]s/metadata/missing" { capabilities = ["read"] }`, kvMount)})
	exists, err := c.KVExists(ctx, kvMount, "fonbnk")
	require.NoError(t, err)
	assert.True(t, exists)
	exists, err = c.KVExists(ctx, kvMount, "missing")
	require.NoError(t, err)
	assert.False(t, exists)
	_, _, err = c.ReadKV(ctx, kvMount, "fonbnk")
	assert.Error(t, err, "metadata access does not reveal values")
}
