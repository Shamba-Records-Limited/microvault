package keys_test

import (
	"context"
	"errors"
	"testing"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

func testTx(t *testing.T, source string) *txnbuild.Transaction {
	t.Helper()
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: source, Sequence: 1},
		IncrementSequenceNum: true,
		BaseFee:              txnbuild.MinBaseFee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
		Operations:           []txnbuild.Operation{&txnbuild.BumpSequence{BumpTo: 2}},
	})
	require.NoError(t, err)
	return tx
}

func TestSignTx_MatchesInMemorySigning(t *testing.T) {
	kp := keypair.MustRandom()
	signer, err := keys.NewLocalSigner(kp.Seed(), network.TestNetworkPassphrase)
	require.NoError(t, err)
	tx := testTx(t, kp.Address())

	got, err := keys.SignTx(context.Background(), tx, network.TestNetworkPassphrase, signer)
	require.NoError(t, err)
	want, err := tx.Sign(network.TestNetworkPassphrase, kp)
	require.NoError(t, err)

	gotB64, err := got.Base64()
	require.NoError(t, err)
	wantB64, err := want.Base64()
	require.NoError(t, err)
	assert.Equal(t, wantB64, gotB64)
	assert.Empty(t, tx.Signatures(), "the input transaction is not modified")
}

type badSigner struct{ address string }

func (b badSigner) Address() string { return b.address }
func (b badSigner) Sign(context.Context, []byte) ([]byte, error) {
	return make([]byte, 64), nil
}

func TestSignTx_RefusesSignatureThatDoesNotVerify(t *testing.T) {
	kp := keypair.MustRandom()
	tx := testTx(t, kp.Address())

	_, err := keys.SignTx(context.Background(), tx, network.TestNetworkPassphrase, badSigner{kp.Address()})

	var oe oops.OopsError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, pkgErrors.CodeBadSignature, oe.Code())
	assert.Empty(t, tx.Signatures())
}

type failingSigner struct{ address string }

func (f failingSigner) Address() string { return f.address }
func (f failingSigner) Sign(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("unreachable")
}

func TestSignTx_PassesSignerFailureThrough(t *testing.T) {
	kp := keypair.MustRandom()
	_, err := keys.SignTx(context.Background(), testTx(t, kp.Address()), network.TestNetworkPassphrase, failingSigner{kp.Address()})
	require.EqualError(t, err, "unreachable")
}

func TestNewLocalSigner_RefusesPublicNetwork(t *testing.T) {
	_, err := keys.NewLocalSigner(keypair.MustRandom().Seed(), network.PublicNetworkPassphrase)
	require.Error(t, err)
}

func TestNewLocalSigner_RefusesAddress(t *testing.T) {
	_, err := keys.NewLocalSigner(keypair.MustRandom().Address(), network.TestNetworkPassphrase)
	require.Error(t, err)
}

func TestAddressOnly_NeverSigns(t *testing.T) {
	addr := keypair.MustRandom().Address()
	a := keys.AddressOnly(addr)
	assert.Equal(t, addr, a.Address())

	_, err := a.Sign(context.Background(), []byte("x"))
	var oe oops.OopsError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, pkgErrors.CodeSigningNotAllowed, oe.Code())
}
